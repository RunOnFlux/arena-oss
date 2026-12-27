package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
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
	a.cfg.Log.Info("seats", "match", req.GetMatchId(), "players", len(req.GetPlayers()), "rejoin", req.GetRejoin(),
		"accepted", rep.Accepted, "reason", rep.Reason)
	a.respond(msg, rep)
}

// allocate answers an AllocateRequest at once: accepted, or refused with the reason.
func (a *Agent) allocate(msg *nats.Msg) {
	var req natsapi.AllocateRequest
	rep := &natsapi.AllocateReply{}
	if err := proto.Unmarshal(msg.Data, &req); err != nil || req.GetMatch() == nil {
		rep.Reason = gameapi.BadRequest
	} else if u := a.unitAt(req.GetMatch().GetPort()); u == nil {
		rep.Reason = gameapi.BadRequest
	} else if u.slot.IsTesting() {
		rep.Reason = gameapi.NotReady // its check runs, or failed (testnode.go)
	} else if _, reason := u.slot.Allocate(req.GetMatch()); reason != "" {
		rep.Reason = reason
	} else {
		rep.Accepted = true
	}
	a.cfg.Log.Info("allocation", "match", req.GetMatch().GetMatchId(), "accepted", rep.Accepted, "reason", rep.Reason)
	a.respond(msg, rep)
}

// control applies a control command.
func (a *Agent) control(msg *nats.Msg) {
	var c natsapi.Control
	rep := &natsapi.ControlReply{}
	var err error
	if err = proto.Unmarshal(msg.Data, &c); err == nil {
		switch cmd := c.Command.(type) {
		case *natsapi.Control_Drain:
			undrain := !cmd.Drain && a.draining()
			if undrain && a.checkDue(a.units[0].slot.Config()) {
				a.testing(true) // a check it did not run while draining holds it from Ready (testnode.go)
			}
			if err = a.drain(cmd.Drain); err == nil && undrain {
				select { // the config again, so a check skipped while draining runs now
				case a.reconfigure <- struct{}{}:
				default:
				}
			}
		case *natsapi.Control_Restart_:
			err = a.restart(cmd.Restart.GetNow())
		case *natsapi.Control_ConfigChanged_:
			select {
			case a.reconfigure <- struct{}{}:
			default:
			}
		case *natsapi.Control_DebugExit_:
			err = a.debugExit()
		case *natsapi.Control_Inspect_:
			rep.MatchJson, err = a.matchJSON()
		case *natsapi.Control_Lookup_:
			rep.Resolved, err = a.lookup(cmd.Lookup.GetNames())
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

func (a *Agent) respond(msg *nats.Msg, m proto.Message) {
	b, err := proto.Marshal(m)
	if err == nil {
		err = msg.Respond(b)
	}
	if err != nil {
		a.cfg.Log.Warn("NATS reply", "subject", msg.Subject, "err", err)
	}
}

// configure asks fleet for the slot config at start and after each config_changed, retrying every RetryWait until
// it has one: the slot takes no match before.
func (a *Agent) configure(ctx context.Context, nc *nats.Conn) {
	version := ""
	for {
		sc, err := a.fetchConfig(ctx, nc, version)
		if err == nil && a.holdForCheck(sc) {
			a.testing(true) // before the config lets the slot announce Ready (testnode.go)
		}
		if err == nil {
			err = a.each(func(u *unit) error { return u.slot.Apply(sc) })
		}
		if err == nil {
			err = a.configureCode(sc)
		}
		if err == nil {
			a.applySettings(sc.GetSettings())
			a.voice.at(sc.GetBeaconPort())
			if err = a.syncSecrets(ctx, nc, sc.GetSecretsVersion()); err == nil {
				for _, u := range a.units {
					u.code.Settled()
				}
			}
		}
		wait := a.cfg.RetryWait
		if errors.Is(err, errCleaning) {
			a.cfg.Log.Info("slot config waits", "for", err) // every move between games passes here: nothing is wrong
		} else if err != nil {
			a.cfg.Log.Warn("slot config", "err", err)
		} else {
			version = sc.GetVersion()
			a.cfg.Log.Info("slot config applied", "version", version, "recycle", sc.GetRecycle().String())
			a.maybeCheck(ctx, nc, sc)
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

// syncSecrets fetches the slot's secrets from slot.<id>.secrets when the config names a version the agent does not
// hold, and writes them to .arena/ (arena plan P1.3 D14): the slot secret as 64 hex characters (P1.2 D9), the
// certificate and key, and the next pair while fleet's rotation has one. Only configure calls it.
func (a *Agent) syncSecrets(ctx context.Context, nc *nats.Conn, version string) error {
	if version == "" || version == a.secretsVersion {
		return nil
	}
	b, err := proto.Marshal(&natsapi.SlotSecretsRequest{Version: a.secretsVersion})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(secretsSubject, a.cfg.SlotID), b)
	if err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	var s natsapi.SlotSecrets
	if err := proto.Unmarshal(msg.Data, &s); err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	own := append([]*natsapi.UnitSecrets{{SlotSecret: s.GetSlotSecret(), LauncherKey: s.GetLauncherKey()}}, s.GetMoreUnits()...)
	if len(own) != len(a.units) || slices.ContainsFunc(own, func(o *natsapi.UnitSecrets) bool { return len(o.GetSlotSecret()) == 0 }) ||
		s.GetCertPem() == "" || s.GetKeyPem() == "" {
		return errors.New("slot secrets: fleet sent an incomplete bundle")
	}
	if err := a.each(func(u *unit) error {
		secret := hex.EncodeToString(own[u.n].GetSlotSecret())
		if err := u.slot.WriteSecrets(secret, []byte(s.GetCertPem()), []byte(s.GetKeyPem())); err != nil {
			return err
		}
		if err := u.slot.WriteNextTLS([]byte(s.GetNextCertPem()), []byte(s.GetNextKeyPem())); err != nil {
			return err
		}
		u.code.SetKey(own[u.n].GetLauncherKey())
		a.test.mu.Lock()
		u.secret = secret
		a.test.mu.Unlock()
		return nil
	}); err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	a.secretsVersion, a.certSHA256 = s.GetVersion(), s.GetCertSha256()
	a.cfg.Log.Info("slot secrets written", "version", s.GetVersion(), "cert", s.GetCertSha256(), "next", s.GetNextCertSha256())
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
