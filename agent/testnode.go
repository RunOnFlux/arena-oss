package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/conformance"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// The agent's test-node mode (arena plan P2.2 D3, D5, T05). When fleet's slot config carries a check (a build's
// test node), the agent holds the slot from announcing Ready, runs the conformance suite against the game beside it
// with the live harness (contract/conformance, Live), keeps the outcome in its own volume, sends the report on
// slot.<id>.check until buildcheck acknowledges it, and asks the game to restart so it starts clean. Only a pass
// lets the slot announce itself Ready; a failed check holds it for good. One check ID runs once, across the agent's
// own restarts. A draining slot starts no check: while a slot boots into a new build, its old build's agent may be
// served the new build's check (arena plan P2.2 D18). The level the check certified, SlotConfig.max_level, caps the
// game's hello (gameapi). The suite runs no test client yet (P2.2 Q13): a game that admits players only as they
// connect reports item 4 as not run.

const (
	checkSubject = "slot.%s.check"
	// checksFile keeps the checks this agent ran, in its state directory.
	checksFile = "checks.json"
	// checkKidPrefix names the key the suite's seats are signed with, the agent's own for the check.
	checkKidPrefix = "check-"
)

// checkRun is a check's outcome as kept in checksFile.
type checkRun struct {
	Passed bool `json:"passed"`
	// Report is the report, protobuf, until buildcheck acknowledged it; Acked once it did.
	Report []byte `json:"report,omitempty"`
	Acked  bool   `json:"acked"`
}

// testNode is the agent's test-node state.
type testNode struct {
	mu sync.Mutex
	// keys are the public keys the suites' seats are signed with, by kid: one a check since the agent started.
	keys map[string]json.RawMessage
	file sync.Mutex // orders the changes of checksFile: two containers may each have a check
}

// loadChecks reads the checks this agent ran.
func (a *Agent) loadChecks() map[string]checkRun {
	out := map[string]checkRun{}
	if a.cfg.StateDir == "" {
		return out
	}
	b, err := os.ReadFile(filepath.Join(a.cfg.StateDir, checksFile))
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// saveCheck records one check's outcome.
func (a *Agent) saveCheck(id string, r checkRun) error {
	if a.cfg.StateDir == "" {
		return nil
	}
	a.test.file.Lock()
	defer a.test.file.Unlock()
	all := a.loadChecks()
	all[id] = r
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	tmp := filepath.Join(a.cfg.StateDir, checksFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil { //nolint:mnd // owner-only
		return err
	}
	return os.Rename(tmp, filepath.Join(a.cfg.StateDir, checksFile))
}

// holdForCheck says, before a config is applied, whether its group is held from Ready for its check: one not passed yet,
// unless the group drains.
func (a *Agent) holdForCheck(g group, sc *natsapi.SlotConfig) bool {
	return !g.draining() && a.checkDue(sc)
}

// checkDue says whether sc carries a check that has not passed and been acknowledged.
func (a *Agent) checkDue(sc *natsapi.SlotConfig) bool {
	c := sc.GetCheck()
	if c == nil {
		return false
	}
	r, ran := a.loadChecks()[c.GetCheckId()]
	return !ran || !r.Passed || !r.Acked
}

// maybeCheck starts the check of a group's applied config, unless it ran or runs, or the group drains. A check that ran
// and whose report was not acknowledged is reported again. A container with a config of its own is checked alone, while its
// neighbour plays (arena plan P2.8 container lending T33).
func (a *Agent) maybeCheck(ctx context.Context, nc *nats.Conn, g group, sc *natsapi.SlotConfig) {
	c := sc.GetCheck()
	a.test.mu.Lock()
	g[0].asked = c.GetCheckId()
	a.test.mu.Unlock()
	if c == nil {
		a.stopRecording(g)
		g.testing(false)
		return
	}
	if g.draining() {
		a.stopRecording(g)
		a.logOf(g[0]).Info("slot draining: its check is not run", "check", c.GetCheckId())
		return
	}
	id := c.GetCheckId()
	a.test.mu.Lock()
	if g[0].running == id {
		a.test.mu.Unlock()
		return
	}
	r, ran := a.loadChecks()[id]
	if ran && r.Acked {
		a.test.mu.Unlock()
		a.stopRecording(g)
		g.testing(!r.Passed)
		return
	}
	suite, stop := context.WithCancel(ctx)
	g[0].running, g[0].stopCheck = id, stop
	a.test.mu.Unlock()
	g.testing(true)
	asked := func() bool {
		a.test.mu.Lock()
		defer a.test.mu.Unlock()
		return g[0].asked == id
	}
	go func() {
		defer func() {
			stop()
			a.test.mu.Lock()
			if g[0].running == id {
				g[0].running, g[0].stopCheck = "", nil
			}
			a.test.mu.Unlock()
		}()
		if !ran {
			report, err := a.runSuite(suite, g, sc)
			if suite.Err() != nil {
				return // the agent stops, and the check runs again when it is back; or the container is another game's (dropCheck)
			}
			if g.draining() {
				// fleet drained the slot while its check ran: the old build's agent was served the new build's
				// check (D18), whose suite then met a draining slot. Its outcome says nothing of the build; the
				// redeployed agent runs it.
				a.logOf(g[0]).Info("slot drained during its check; the check is left to the next agent", "check", id)
				return
			}
			if !asked() {
				// The slot's config no longer asks for it: the slot may have matches since, which its outcome and the
				// restart after it must not touch.
				a.logOf(g[0]).Info("the build's check is no longer asked for; its outcome is dropped", "check", id)
				return
			}
			if err != nil {
				// The suite could not run (the slot's spec, the agent): a failed check that says why, rather than
				// buildcheck waiting for its deadline.
				a.logOf(g[0]).Error("the build's check did not run", "check", id, "err", err)
				report = &natsapi.CheckReport{CheckId: id, SlotId: a.cfg.SlotID, AgentVersion: a.cfg.Version, At: timestamppb.Now(),
					Containers: uint32(len(g)), PortsPerMatch: max(sc.GetPortsPerMatch(), 1), //nolint:gosec // a few; as the suite's own report
					Items: []*natsapi.CheckReport_CheckItem{{Name: "suite", Status: natsapi.CheckReport_CheckItem_STATUS_NOT_RUN,
						Detail: "the suite did not run: " + err.Error()}}}
			}
			b, err := proto.Marshal(report)
			if err != nil {
				return
			}
			r = checkRun{Passed: report.Level != nil, Report: b}
			if err := a.saveCheck(id, r); err != nil {
				a.logOf(g[0]).Warn("check outcome not kept", "check", id, "err", err)
			}
			// The game starts clean before it takes a match (the contract's restart).
			if err := g.restart(true); err != nil {
				a.logOf(g[0]).Warn("the game was not asked to restart after its check", "err", err)
			}
		}
		var report natsapi.CheckReport
		if err := proto.Unmarshal(r.Report, &report); err != nil {
			return
		}
		if !a.sendReport(ctx, nc, &report) {
			return
		}
		r.Acked, r.Report = true, nil
		if err := a.saveCheck(id, r); err != nil {
			a.logOf(g[0]).Warn("check outcome not kept", "check", id, "err", err)
		}
		a.logOf(g[0]).Info("the build's check reported", "check", id, "passed", r.Passed)
		if asked() { // else another config has said since whether it is held
			g.testing(!r.Passed)
		}
	}()
}

// dropCheck ends the suite that runs in g for another game than c's, before g is cleaned for it: its matches and its
// restart are not for the next game.
func (a *Agent) dropCheck(g group, c *natsapi.SlotConfig) {
	leaves := slices.ContainsFunc(g, func(u *unit) bool { return !u.code.Vacated(c.GetCode()) })
	a.test.mu.Lock()
	defer a.test.mu.Unlock()
	if g[0].running != "" && g[0].running != c.GetCheck().GetCheckId() && leaves {
		g[0].asked = c.GetCheck().GetCheckId()
		g[0].stopCheck()
	}
}

// sendReport sends report on slot.<id>.check until buildcheck answers, or ctx ends.
func (a *Agent) sendReport(ctx context.Context, nc *nats.Conn, report *natsapi.CheckReport) bool {
	b, err := proto.Marshal(report)
	if err != nil {
		return false
	}
	for {
		rctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
		msg, err := nc.RequestWithContext(rctx, fmt.Sprintf(checkSubject, a.cfg.SlotID), b)
		cancel()
		if err == nil {
			var ack natsapi.CheckAck
			if err = proto.Unmarshal(msg.Data, &ack); err == nil {
				if ack.GetError() != "" {
					a.cfg.Log.Warn("buildcheck refused the check's report", "check", report.GetCheckId(), "error", ack.GetError())
				}
				return true
			}
		}
		a.cfg.Log.Warn("check report not answered; sending it again", "check", report.GetCheckId(), "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(a.cfg.RetryWait):
		}
	}
}

// runSuite runs the conformance suite against the game in every unit of g at the same time, with the live harness, and turns
// the reports into one CheckReport: its level is what every unit passed (arena plan P2.11 D33).
func (a *Agent) runSuite(ctx context.Context, g group, sc *natsapi.SlotConfig) (*natsapi.CheckReport, error) {
	c := sc.GetCheck()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kid := checkKidPrefix + c.GetCheckId()
	jwk, err := jointoken.PublicJWK(&key.PublicKey, kid)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(jwk)
	if err != nil {
		return nil, err
	}
	a.test.mu.Lock()
	if a.test.keys == nil {
		a.test.keys = map[string]json.RawMessage{}
	}
	a.test.keys[kid] = raw
	a.test.mu.Unlock()
	defer a.stopRecording(g)
	a.logOf(g[0]).Info("running the build's check", "check", c.GetCheckId())
	reports, errs := make([]*natsapi.CheckReport, len(g)), make([]error, len(g))
	var wg sync.WaitGroup
	for i, u := range g {
		wg.Go(func() {
			reports[i], errs[i] = u.runSuite(ctx, sc, key, kid)
			errs[i] = u.err(errs[i])
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	out := reports[0]
	for _, r := range reports[1:] {
		out.Items = append(out.Items, r.GetItems()...)
		switch {
		case out.Level == nil || r.Level == nil:
			out.Level = nil
		case r.GetLevel() < out.GetLevel():
			out.Level = r.Level
		}
		out.DeclaredLevel = min(out.GetDeclaredLevel(), r.GetDeclaredLevel())
		out.DeclaredMatches = min(out.GetDeclaredMatches(), r.GetDeclaredMatches())
	}
	out.Containers = uint32(len(g)) //nolint:gosec // a few containers
	return out, nil
}

// runSuite runs the suite against the unit's game; its seats are signed with key.
func (u *unit) runSuite(ctx context.Context, sc *natsapi.SlotConfig, key *ecdsa.PrivateKey, kid string) (*natsapi.CheckReport, error) {
	a, c := u.a, sc.GetCheck()
	a.test.mu.Lock()
	rec := u.rec // recording since the agent started
	if rec == nil {
		rec = &mockagent.Recorder{}
	}
	u.rec = rec
	a.test.mu.Unlock()
	started := u.slot.Started()
	if u.slot.Helloed() && !rec.Helloed() { // in this order, and not Observed: a hello is recorded only after its answer
		// The game said hello before the agent's own restart, which the suite did not see: it starts again, so the
		// suite sees it from its start.
		started = time.Now()
		if err := u.slot.RequestRestart(true); err != nil {
			return nil, err
		}
	}
	o := conformance.Options{Ports: checkPorts(sc), Matches: int(sc.GetMatchesPerServer()), PortsPerMatch: int(sc.GetPortsPerMatch()), PortsWithin: dur(c.GetPortsWithin()), HelloWithin: dur(c.GetHelloWithin()),
		Heartbeat: dur(c.GetHeartbeat()), HeartbeatSlack: dur(c.GetHeartbeatSlack()), ConfirmWithin: dur(c.GetConfirmWithin()),
		ControlWithin: dur(c.GetControlWithin()), MatchLength: dur(c.GetMatchLength()), ExitWithin: dur(c.GetExitWithin()), Quick: c.GetQuick()}
	if c.MinHeartbeats != nil {
		o.MinHeartbeats = int(c.GetMinHeartbeats())
	}
	d := &checkDriven{ctx: ctx, u: u, rec: rec, key: key, kid: kid}
	live := &conformance.Live{Agent: d, GameHost: u.GameHost, AgentURL: u.APIAddr, Started: started}
	rep, err := conformance.RunWith(ctx, live, o)
	if err != nil {
		return nil, err
	}
	out := &natsapi.CheckReport{CheckId: c.GetCheckId(), SlotId: a.cfg.SlotID, DeclaredLevel: uint32(max(rep.Declared, 0)), //nolint:gosec // a contract level
		AgentVersion: a.cfg.Version, At: timestamppb.Now(), Capabilities: d.capabilities(),
		DeclaredMatches: uint32(max(rep.Matches, 0)), PortsPerMatch: max(sc.GetPortsPerMatch(), 1)} //nolint:gosec // as many as the game says
	if rep.Level >= 0 {
		l := uint32(rep.Level) //nolint:gosec // 0 or 1
		out.Level = &l
	}
	for _, ch := range rep.Checks {
		out.Items = append(out.Items, &natsapi.CheckReport_CheckItem{Item: uint32(max(ch.Item, 0)), Name: ch.Name, //nolint:gosec // 1-12
			Level: itemLevel(ch.Item), Status: itemStatus(ch.Status), Detail: ch.Detail, Observed: ch.Observed, Unit: uint32(slices.Index(a.groupOf(u), u))}) //nolint:gosec // the build's container, not the server's
	}
	return out, nil
}

// itemLevel is the lowest level an item counts for: ports, deadlines and the exit at level 0, the rest at level 1
// (Architecture › Conformance and certification).
func itemLevel(item int) uint32 {
	switch item {
	case 1, 8, 9: //nolint:mnd // the items of level 0
		return 0
	}
	return 1
}

func itemStatus(s conformance.Status) natsapi.CheckReport_CheckItem_Status {
	switch s {
	case conformance.Pass:
		return natsapi.CheckReport_CheckItem_STATUS_PASSED
	case conformance.Fail:
		return natsapi.CheckReport_CheckItem_STATUS_FAILED
	}
	return natsapi.CheckReport_CheckItem_STATUS_NOT_RUN
}

func dur(d interface{ AsDuration() time.Duration }) time.Duration {
	if d == nil {
		return 0
	}
	return d.AsDuration()
}

// checkPorts are the build's ports as the suite takes them; without them in the config, the agent's game ports, UDP.
func checkPorts(sc *natsapi.SlotConfig) []conformance.Port {
	var out []conformance.Port
	for _, p := range sc.GetPorts() {
		proto := "udp"
		switch p.GetProtocol() {
		case natsapi.GamePort_PROTOCOL_TCP, natsapi.GamePort_PROTOCOL_WS:
			proto = "tcp"
		case natsapi.GamePort_PROTOCOL_BOTH:
			proto = "both"
		}
		out = append(out, conformance.Port{Number: int(p.GetNumber()), Protocol: proto, Name: p.GetName()})
	}
	return out
}

// stopRecording stops recording the games' calls. They are recorded from the agent's start until its first slot config says
// whether the slot is a test node: a game's hello may come before it, and the suite judges the game from that hello.
func (a *Agent) stopRecording(g group) {
	a.test.mu.Lock()
	defer a.test.mu.Unlock()
	for _, u := range g {
		u.rec = nil
	}
}

// checkKey is the suite's seat key while a check runs, for Key.
func (a *Agent) checkKey(kid string) (json.RawMessage, bool) {
	a.test.mu.Lock()
	defer a.test.mu.Unlock()
	k, ok := a.test.keys[kid]
	return k, ok
}

// recording wraps the agent API so the suite sees the game's calls while a check runs.
func (u *unit) recording(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.a.test.mu.Lock()
		rec := u.rec
		u.a.test.mu.Unlock()
		if rec == nil {
			h.ServeHTTP(w, r)
			return
		}
		rec.Wrap(h).ServeHTTP(w, r)
	})
}

// checkDriven is a unit's game side as the suite steers it on a test node (mockagent.Driven).
type checkDriven struct {
	ctx context.Context //nolint:containedctx // the suite's own
	u   *unit
	rec *mockagent.Recorder
	key *ecdsa.PrivateKey
	kid string
}

func (d *checkDriven) Observed() mockagent.Observations { return d.rec.Observed() }
func (d *checkDriven) CertSHA256() string {
	d.u.a.test.mu.Lock()
	defer d.u.a.test.mu.Unlock()
	return d.u.certSHA256
}
func (d *checkDriven) Secret() string {
	d.u.a.test.mu.Lock()
	defer d.u.a.test.mu.Unlock()
	return d.u.secret
}
func (d *checkDriven) RequestRestart(now bool) error { return d.u.slot.RequestRestart(now) }

// AddSeats gives seats in a held match as slot.<id>.seats would (contract 1.2).
func (d *checkDriven) AddSeats(matchID string, players []agentapi.Player, rejoin bool) error {
	return addSeats(d.u.slot, matchID, players, rejoin)
}

// Kick takes a player's seat in a held match back as Control.kick would (contract 1.6).
func (d *checkDriven) Kick(matchID, playerID, reason string) error {
	return kick(d.u.slot, matchID, playerID, reason)
}

func (d *checkDriven) Seat(matchID, playerID string) (string, error) {
	now := time.Now()
	return jointoken.Sign(d.key, d.kid, jointoken.Claims{Issuer: jointoken.Issuer, Slot: d.u.a.cfg.SlotID, Player: playerID,
		Match: matchID, IssuedAt: now.Unix(), Expires: now.Add(time.Hour).Unix()})
}

func (d *checkDriven) Allocate(m agentapi.MatchContext) (agentapi.MatchContext, error) {
	if len(d.Observed().Hellos) == 0 {
		d.u.slot.NoHello()
	}
	nm, err := matchOf(m)
	if err != nil {
		return m, err
	}
	// The suite names the game's port; the slot's matches go by the public port FluxOS maps to it.
	for i, c := range d.u.GamePorts {
		public := uint32(d.u.PublicPorts[i]) //nolint:gosec // ports are checked to be 1-65535
		if c == m.ContainerPort {
			nm.Port = public
		}
		for _, p := range nm.GetPorts() {
			if int(p.GetContainerPort()) == c {
				p.Port = public
			}
		}
	}
	deadline := time.Now().Add(allocateRetry)
	for {
		if err := d.ctx.Err(); err != nil {
			return m, err
		}
		allocatedNow(nm, m)
		out, reason := d.u.slot.Allocate(nm)
		switch {
		case reason == "":
			return out, nil
		case reason != gameapi.NotReady || time.Now().After(deadline):
			return out, errors.New("the agent refused the match: " + reason)
		}
		time.Sleep(time.Second / 5) //nolint:mnd // between attempts
	}
}

// capabilities are those the game's last hello declared.
func (d *checkDriven) capabilities() []string {
	o := d.rec.Observed()
	if len(o.Hellos) == 0 {
		return nil
	}
	h := o.Hellos[len(o.Hellos)-1].Body
	if h.Capabilities == nil {
		return nil
	}
	return append([]string(nil), strings.Fields(strings.Join(*h.Capabilities, " "))...)
}
