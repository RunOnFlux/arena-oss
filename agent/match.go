package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The subjects of the agent's game side (arena's api/nats/subjects.yaml; arena plan P1.2 D21, D23).
const (
	allocateSubject = "slot.%s.allocate"
	controlSubject  = "slot.%s.control"
	configSubject   = "slot.%s.config"
	secretsSubject  = "slot.%s.secrets"
	matchSubject    = "slot.%s.match"
	seatsSubject    = "slot.%s.seats"
	commsSubject    = "slot.%s.comms"
)

// otherTenant refuses a match for whom the container no longer works for (agent.v1.AllocateRequest.tenancy).
const otherTenant = "other_tenant"

// poke makes the agent announce now: what it announces changed. The code side looks again too: a match may have
// ended, which a new version waits for.
func (a *Agent) poke() {
	a.announceNow()
	for _, u := range a.units {
		u.code.Poke()
	}
}

// announceNow announces the slot at once. The code side's state changes call it alone: waking the code side on its
// own changes would try a failed version again at once instead of after the slot's retry.
func (a *Agent) announceNow() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

// publishEvent sends a match event on slot.<id>.match.
func (a *Agent) publishEvent(e *natsapi.MatchEvent) {
	a.voice.event(e)
	a.mu.Lock()
	nc := a.nc
	a.mu.Unlock()
	b, err := proto.Marshal(e)
	if err == nil && nc != nil {
		err = nc.Publish(fmt.Sprintf(matchSubject, a.cfg.SlotID), b)
	}
	if err != nil || nc == nil {
		a.cfg.Log.Error("a match event was not sent", "match", e.GetMatchId(), "err", err)
	}
}

// subscribe takes allocations and control commands on the slot's subjects.
func (a *Agent) subscribe(nc *nats.Conn) error {
	if _, err := nc.Subscribe(fmt.Sprintf(allocateSubject, a.cfg.SlotID), a.allocate); err != nil {
		return err
	}
	if _, err := nc.Subscribe(fmt.Sprintf(seatsSubject, a.cfg.SlotID), a.seats); err != nil {
		return err
	}
	if _, err := nc.Subscribe(fmt.Sprintf(commsSubject, a.cfg.SlotID), a.comms); err != nil {
		return err
	}
	_, err := nc.Subscribe(fmt.Sprintf(controlSubject, a.cfg.SlotID), a.control)
	return err
}

// seats answers an AddSeatsRequest at once (contract 1.2; arena plan P2.3 T06, Q16): the game is told of the seats
// given in a match the slot holds, or the reason it is not.
func (a *Agent) seats(msg *nats.Msg) {
	var req natsapi.AddSeatsRequest
	rep := &natsapi.AddSeatsReply{}
	if err := proto.Unmarshal(msg.Data, &req); err != nil {
		rep.Reason = gameapi.BadRequest
	} else if reason := a.addSeats(req.GetMatchId(), req.GetPlayers(), req.GetRejoin()); reason != "" {
		rep.Reason = reason
	} else {
		rep.Accepted = true
	}
	a.logOf(a.holding(req.GetMatchId())).Info("seats", "match", req.GetMatchId(), "players", len(req.GetPlayers()), "rejoin", req.GetRejoin(),
		"accepted", rep.Accepted, "reason", rep.Reason)
	a.respond(msg, rep)
}

// allocate answers an AllocateRequest at once: accepted, or refused with the reason.
func (a *Agent) allocate(msg *nats.Msg) {
	var req natsapi.AllocateRequest
	rep := &natsapi.AllocateReply{}
	u := (*unit)(nil)
	if err := proto.Unmarshal(msg.Data, &req); err != nil || req.GetMatch() == nil {
		rep.Reason = gameapi.BadRequest
	} else if u = a.unitAt(req.GetMatch().GetPort()); u == nil {
		rep.Reason = gameapi.BadRequest
	} else if t := req.GetTenancy(); t != "" && t != u.code.State().GetTenancy() {
		rep.Reason = otherTenant // allocator chose the container while it worked for another game
	} else if u.slot.IsTesting() {
		rep.Reason = gameapi.NotReady // its check runs, or failed (testnode.go)
	} else if _, reason := u.slot.Allocate(req.GetMatch()); reason != "" {
		rep.Reason = reason
	} else {
		rep.Accepted = true
	}
	a.logOf(u).Info("allocation", "match", req.GetMatch().GetMatchId(), "accepted", rep.Accepted, "reason", rep.Reason)
	a.respond(msg, rep)
}

// control applies a control command.
func (a *Agent) control(msg *nats.Msg) {
	var c natsapi.Control
	rep := &natsapi.ControlReply{}
	var err error
	if err = proto.Unmarshal(msg.Data, &c); err == nil {
		if k := c.GetKick(); k != nil {
			go func() { a.respond(msg, &natsapi.ControlReply{Kick: a.kick(k)}) }() // it waits for the game: the next command does not
			return
		}
		switch cmd := c.Command.(type) {
		case *natsapi.Control_Drain:
			err = a.drain(a.groups(), cmd.Drain)
		case *natsapi.Control_DrainUnit_:
			var u *unit
			if u, err = a.numbered(cmd.DrainUnit.GetUnit()); err == nil {
				err = a.drain([]group{{u}}, cmd.DrainUnit.GetDrain())
			}
		case *natsapi.Control_Restart_:
			err = a.units.restart(cmd.Restart.GetNow())
		case *natsapi.Control_RestartUnit_:
			var u *unit
			if u, err = a.numbered(cmd.RestartUnit.GetUnit()); err == nil {
				err = group{u}.restart(cmd.RestartUnit.GetNow())
			}
		case *natsapi.Control_ConfigChanged_:
			a.configureAgain()
		case *natsapi.Control_DebugExit_:
			err = a.debugExit()
		case *natsapi.Control_Inspect_:
			rep.MatchJson, err = a.matchJSON()
		case *natsapi.Control_Lookup_:
			rep.Resolved, err = a.lookup(cmd.Lookup.GetNames())
		case *natsapi.Control_EndMatch_:
			rep.End = a.endMatch(cmd.EndMatch.GetMatchId())
		default:
			err = errors.New("unknown control command")
		}
	}
	if err != nil {
		rep.Error = err.Error()
	}
	a.cfg.Log.Info("control", "command", fmt.Sprintf("%T", c.Command), "err", err)
	a.respond(msg, rep)
}

// kick takes a player's seat in a match back for the rest of it, in the container that holds the match, and has the game
// remove them (arena plan P2.6 D8, T17).
func (a *Agent) kick(k *natsapi.Control_Kick) *natsapi.ControlReply_Kicked {
	id, player := k.GetMatchId(), k.GetPlayerId()
	rep := &natsapi.ControlReply_Kicked{Reason: gameapi.NoMatch}
	var in *unit
	for _, u := range a.units {
		if rep.Reason = u.slot.Kick(id, player, k.GetReason()); rep.Reason != gameapi.NoMatch {
			in = u
			break
		}
	}
	if rep.Reason == "" {
		a.voice.kick(id, player)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rep.Told, rep.Reason = in.slot.TellKick(ctx, id, player, k.GetReason())
	}
	a.logOf(in).Info("a player kicked", "match", id, "player", player, "told", rep.Told, "reason", rep.Reason)
	return rep
}

// endMatch has one match end, in the container that holds it (arena plan P2.3 D8, D58, T07). A container that must start its
// game again for it does so alone: the others of the server, of this game or another, play on.
func (a *Agent) endMatch(id string) *natsapi.ControlReply_Ending {
	rep := &natsapi.ControlReply_Ending{Reason: gameapi.NoMatch}
	in := a.holding(id)
	for _, u := range a.units {
		if rep.Reason = u.slot.EndMatch(id); rep.Reason != gameapi.NoMatch {
			break
		}
	}
	a.logOf(in).Info("a match is to end", "match", id, "refused", rep.Reason)
	return rep
}

func (a *Agent) respond(msg *nats.Msg, m proto.Message) {
	b, err := proto.Marshal(m)
	if err == nil {
		err = msg.Respond(b)
	}
	if err != nil {
		a.cfg.Log.Warn("NATS reply", "subject", msg.Subject, "err", err)
	}
}

// drain starts or stops draining groups.
func (a *Agent) drain(gs []group, on bool) error {
	var errs []error
	again := false
	for _, g := range gs {
		undrain := !on && g.draining()
		if undrain && a.checkDue(g[0].slot.Config()) {
			g.testing(true) // a check it did not run while draining holds it from Ready (testnode.go)
		}
		err := g.drain(on)
		errs = append(errs, err)
		again = again || err == nil && undrain
	}
	if again {
		a.configureAgain() // so a check skipped while draining runs now
	}
	return errors.Join(errs...)
}

// configure asks fleet for the slot config at start and after each config_changed, retrying every RetryWait until
// it has one: the slot takes no match before.
func (a *Agent) configure(ctx context.Context, nc *nats.Conn) {
	version := ""
	for {
		sc, err := a.fetchConfig(ctx, nc, version)
		if err == nil {
			err = a.apply(ctx, nc, sc)
		}
		wait := a.cfg.RetryWait
		if errors.Is(err, errCleaning) {
			a.cfg.Log.Info("slot config waits", "for", err) // every move between games passes here: nothing is wrong
		} else if err != nil {
			a.cfg.Log.Warn("slot config", "err", err)
		} else {
			version = sc.GetVersion()
			a.cfg.Log.Info("slot config applied", "version", version, "recycle", sc.GetRecycle().String())
			wait = -1
		}
		var retry <-chan time.Time
		if wait > 0 {
			retry = time.After(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-a.reconfigure:
		}
	}
}

// apply puts sc in force: for the slot as a whole, or each container its own part. A container that waits for something, its
// last match or its clean-up, keeps nothing from the ones beside it; the config is then asked for again.
func (a *Agent) apply(ctx context.Context, nc *nats.Conn, sc *natsapi.SlotConfig) error {
	cs, err := a.configs(sc)
	if err != nil {
		return err
	}
	apart := len(sc.GetUnits()) > 0
	if err := a.units.each(func(u *unit) error { return u.guard.own(apart) }); err != nil {
		return err // each game's API is closed to the others before any of them is let in
	}
	if a.apart.Swap(apart) != apart {
		for _, u := range a.units {
			u.secretsVersion = "" // each its own now, or all the first one's
		}
	}
	gs := a.groups()
	errs := make([]error, len(gs))
	for i, g := range gs {
		if a.apart.Load() && sc.GetUnits()[i].Drain != nil && g.draining() != sc.GetUnits()[i].GetDrain() {
			errs[i] = g.drain(sc.GetUnits()[i].GetDrain())
		}
		if errs[i] == nil {
			errs[i] = a.applyGroup(g, cs[g[0].n])
		}
	}
	if a.apart.Load() || errs[0] == nil {
		a.applySettings(sc.GetSettings())
		a.voice.at(sc.GetBeaconPort())
	}
	a.syncSecrets(ctx, nc, gs, cs, errs)
	for i, g := range gs {
		if errs[i] != nil {
			continue
		}
		for _, u := range g {
			u.code.Settled()
		}
		a.maybeCheck(ctx, nc, g, cs[g[0].n])
	}
	return firstError(errs)
}

// firstError is one of errs, a fault before a wait.
func firstError(errs []error) (first error) {
	for _, err := range errs {
		if err != nil && (first == nil || errors.Is(first, errCleaning)) {
			first = err
		}
	}
	return first
}

// configs are the config of each container: sc itself for every one, or with units its own part of it as a config of the
// old form, so all that reads one reads this container's. A config whose units are not all there and all told whom they
// work for is refused: nothing of it is guessed.
func (a *Agent) configs(sc *natsapi.SlotConfig) ([]*natsapi.SlotConfig, error) {
	out := make([]*natsapi.SlotConfig, len(a.units))
	us := sc.GetUnits()
	for i := range out {
		if len(us) == 0 {
			out[i] = sc
			continue
		}
		if len(us) != len(a.units) {
			return nil, fmt.Errorf("a config of %d containers for a slot of %d", len(us), len(a.units))
		}
		u := us[i]
		if u.GetCode().GetTenancy() == "" || u.GetSecretsVersion() == "" {
			return nil, fmt.Errorf("the config of %s does not say whom it works for", unitName(i))
		}
		c := proto.Clone(sc).(*natsapi.SlotConfig) //nolint:forcetypeassert,errcheck // a clone
		c.Units, c.GameUid, c.GameGid = nil, 0, 0
		c.Recycle, c.Readiness, c.MaxLevel, c.MaxMatchS, c.Ports = u.GetRecycle(), u.GetReadiness(), u.MaxLevel, u.GetMaxMatchS(), u.GetPorts()
		c.MatchesPerServer, c.PortsPerMatch, c.Code, c.CodeAhead = u.GetMatchesPerServer(), u.GetPortsPerMatch(), u.GetCode(), u.GetCodeAhead()
		c.Check, c.SecretsVersion = u.GetCheck(), u.GetSecretsVersion()
		out[i] = c
	}
	return out, nil
}

// applyGroup gives a group its config; errCleaning when the last game is still in one of its containers.
func (a *Agent) applyGroup(g group, c *natsapi.SlotConfig) error {
	a.dropCheck(g, c)
	if a.holdForCheck(g, c) {
		g.testing(true) // before the config lets the slot announce Ready (testnode.go)
	}
	if err := g.each(func(u *unit) error { return u.slot.Apply(c) }); err != nil {
		return err
	}
	return a.configureCode(g, c)
}

// syncSecrets fetches the slot's secrets from slot.<id>.secrets when a config names a version its container does not hold,
// and writes them to .arena/ (arena plan P1.3 D14): the slot secret as 64 hex characters (P1.2 D9), the certificate and
// key, and the next pair while fleet's rotation has one. A group with an error in errs gets none; one whose secrets fail
// has it there. Only configure calls it.
func (a *Agent) syncSecrets(ctx context.Context, nc *nats.Conn, gs []group, cs []*natsapi.SlotConfig, errs []error) {
	var s *natsapi.SlotSecrets
	for i, g := range gs {
		version := cs[g[0].n].GetSecretsVersion()
		if errs[i] != nil || version == "" || version == g[0].secretsVersion {
			continue
		}
		if s == nil {
			var err error
			if s, err = a.fetchSecrets(ctx, nc, g[0].secretsVersion); err != nil {
				errs[i] = fmt.Errorf("slot secrets: %w", err)
				continue
			}
		}
		if err := g.each(func(u *unit) error { return u.writeSecrets(s, version) }); err != nil {
			errs[i] = fmt.Errorf("slot secrets: %w", err)
		}
	}
}

func (a *Agent) fetchSecrets(ctx context.Context, nc *nats.Conn, have string) (*natsapi.SlotSecrets, error) {
	b, err := proto.Marshal(&natsapi.SlotSecretsRequest{Version: have})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(secretsSubject, a.cfg.SlotID), b)
	if err != nil {
		return nil, err
	}
	var s natsapi.SlotSecrets
	if err := proto.Unmarshal(msg.Data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

var errIncomplete = errors.New("fleet sent an incomplete bundle")

// secretsOf are each container's of a bundle. With one game for all they share the certificate (arena plan P2.11 D37); with
// a game each, each must have one of its own, and no two may hold the same key or secret (arena plan P2.8 container lending
// D5): a neighbour with the key could pose as the other's server to its players.
func (a *Agent) secretsOf(s *natsapi.SlotSecrets) ([]*natsapi.UnitSecrets, error) {
	own := append([]*natsapi.UnitSecrets{{SlotSecret: s.GetSlotSecret(), LauncherKey: s.GetLauncherKey(), CertPem: s.GetCertPem(),
		KeyPem: s.GetKeyPem(), CertSha256: s.GetCertSha256(), NextCertPem: s.GetNextCertPem(), NextKeyPem: s.GetNextKeyPem(),
		NextCertSha256: s.GetNextCertSha256(), Version: s.GetVersion()}}, s.GetMoreUnits()...)
	if len(own) != len(a.units) || s.GetCertPem() == "" || s.GetKeyPem() == "" {
		return nil, errIncomplete
	}
	seen := map[string]bool{}
	for i, o := range own {
		if len(o.GetSlotSecret()) == 0 {
			return nil, errIncomplete
		}
		if !a.apart.Load() {
			if i > 0 {
				own[i] = &natsapi.UnitSecrets{SlotSecret: o.GetSlotSecret(), LauncherKey: o.GetLauncherKey(), CertPem: s.GetCertPem(),
					KeyPem: s.GetKeyPem(), CertSha256: s.GetCertSha256(), NextCertPem: s.GetNextCertPem(), NextKeyPem: s.GetNextKeyPem(),
					NextCertSha256: s.GetNextCertSha256(), Version: s.GetVersion()}
			}
			continue
		}
		if o.GetCertPem() == "" || o.GetKeyPem() == "" || len(o.GetLauncherKey()) == 0 {
			return nil, errIncomplete
		}
		for _, k := range []string{string(o.GetSlotSecret()), string(o.GetLauncherKey()), o.GetKeyPem(), o.GetNextKeyPem()} {
			if k != "" && seen[k] {
				return nil, errors.New("two containers would hold one secret")
			}
			seen[k] = true
		}
	}
	return own, nil
}

// writeSecrets puts the unit's part of s in its volume, for a config that names version. A container with a game of its own
// takes only that version: fleet writes a container's new secrets before it is told of its next tenant, and the game that is
// still there must not read them.
func (u *unit) writeSecrets(s *natsapi.SlotSecrets, version string) error {
	a := u.a
	all, err := a.secretsOf(s)
	if err != nil {
		return err
	}
	own := all[u.n]
	if a.apart.Load() && own.GetVersion() != version {
		return fmt.Errorf("fleet has version %s and the config names %s", own.GetVersion(), version)
	}
	secret := hex.EncodeToString(own.GetSlotSecret())
	if err := u.slot.WriteSecrets(secret, []byte(own.GetCertPem()), []byte(own.GetKeyPem())); err != nil {
		return err
	}
	if err := u.slot.WriteNextTLS([]byte(own.GetNextCertPem()), []byte(own.GetNextKeyPem())); err != nil {
		return err
	}
	u.guard.secret(secret) // before the key: with it a game may be started, and it needs the path
	u.code.SetKey(own.GetLauncherKey())
	if a.apart.Load() {
		u.code.Poke() // a game from before the server had others is started again with the path
	}
	a.test.mu.Lock()
	u.secret, u.certSHA256 = secret, own.GetCertSha256()
	a.test.mu.Unlock()
	u.secretsVersion = own.GetVersion()
	u.log.Info("slot secrets written", "version", own.GetVersion(), "cert", own.GetCertSha256(), "next", own.GetNextCertSha256())
	return nil
}

func (a *Agent) fetchConfig(ctx context.Context, nc *nats.Conn, version string) (*natsapi.SlotConfig, error) {
	b, err := proto.Marshal(&natsapi.SlotConfigRequest{Version: version})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(configSubject, a.cfg.SlotID), b)
	if err != nil {
		return nil, err
	}
	var sc natsapi.SlotConfig
	if err := proto.Unmarshal(msg.Data, &sc); err != nil {
		return nil, err
	}
	return &sc, nil
}
