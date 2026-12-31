package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// testGameHost is the game's address: not the loopback the agent listens on, as on a node the game has its own
// container (the live harness's tests do the same).
const testGameHost = "127.0.0.2"

// TestAgentTestNode (arena plan P2.2 T05, D3, D5): a slot whose config carries a check runs the conformance suite
// against its game before it ever announces itself Ready, reports on slot.<id>.check until buildcheck answers, and
// announces Ready only after a pass; a check ID runs once, across the agent's restarts; a draining slot runs none,
// and one drained while its check runs reports nothing;
// and the slot config's max_level caps the level the game's hello is accepted at.
func TestAgentTestNode(t *testing.T) {
	t.Run("pass-then-ready", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0)
		r := n.report(t, 3*time.Minute)
		if r.Level == nil || r.GetLevel() != 1 || r.GetCheckId() != "chk_1" || r.GetSlotId() != "s1" || r.GetDeclaredLevel() != 1 {
			t.Fatalf("report %v, want level 1 for chk_1 on s1", prototext.Format(r))
		}
		if n.readyBeforeReport() {
			t.Fatal("the slot announced itself Ready before its check reported")
		}
		n.waitReady(t, true)

		// The agent restarts (its container, FluxOS): the check ran, so it runs no suite and sends nothing again.
		n.stop()
		before := n.reports()
		n.mu.Lock()
		n.ready = false
		n.mu.Unlock()
		n.start(t)
		n.waitReady(t, true) // a suite that ran again would report before the slot is Ready
		if got := n.reports(); got != before {
			t.Fatalf("%d reports after the agent's restart, want %d: a check runs once", got, before)
		}
	})
	// The quick check (arena plan P2.8 quick start D1): its match, an hour long, is dropped with the game's restart, and the
	// slot is Ready without it.
	t.Run("quick", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0, func(n *node) {
			n.sc.Check.Quick, n.sc.Check.MatchLength = true, durationpb.New(time.Hour)
			n.sc.MatchesPerServer, n.matches = 2, 2
		})
		r := n.report(t, time.Minute)
		if r.Level == nil || r.GetLevel() != 1 {
			t.Fatalf("report %v, want level 1", prototext.Format(r))
		}
		n.waitReady(t, true)
		if held := n.a.units[0].slot.State().GetMatches(); len(held) != 0 {
			t.Errorf("the slot still holds %v", held)
		}
	})
	t.Run("fail-never-ready", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{NoConfirm: true}, 0)
		r := n.report(t, 3*time.Minute)
		if r.Level != nil {
			t.Fatalf("report level %d, want none: the game never confirms", r.GetLevel())
		}
		n.waitReady(t, false)
		if n.sawReady() {
			t.Fatal("a slot whose check failed announced itself Ready")
		}
		// fleet's matches are refused even if one arrived.
		b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: "m1", Port: uint32(n.cfg.PublicPorts[0]), //nolint:gosec // a test port
			ContainerPort: uint32(n.cfg.GamePorts[0]), MaxDurationS: 60, AllocatedAt: timestamppb.Now(), Players: []*natsapi.Player{}}}) //nolint:gosec // a test port
		m, err := n.nc.Request("slot.s1.allocate", b, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var rep natsapi.AllocateReply
		if err := proto.Unmarshal(m.Data, &rep); err != nil || rep.GetAccepted() {
			t.Fatalf("allocate: %v %v, want refused", &rep, err)
		}
	})
	t.Run("report-resent", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 2) // buildcheck does not answer the first two
		n.report(t, 3*time.Minute)
		for deadline := time.Now().Add(30 * time.Second); n.reports() < 3; {
			if time.Now().After(deadline) {
				t.Fatalf("%d reports, want 3: the report is sent again until answered", n.reports())
			}
			time.Sleep(50 * time.Millisecond)
		}
		n.waitReady(t, true)
	})
	t.Run("draining-runs-none-until-undrained", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0, withoutCheck)
		n.waitReady(t, true)
		if e := control(t, n.nc, &natsapi.Control{Command: &natsapi.Control_Drain{Drain: true}}); e != "" {
			t.Fatal(e)
		}
		n.withCheck() // the new build's check, served to the old build's draining agent (P2.2 D18)
		if e := control(t, n.nc, &natsapi.Control{Command: &natsapi.Control_ConfigChanged_{ConfigChanged: &natsapi.Control_ConfigChanged{}}}); e != "" {
			t.Fatal(e)
		}
		time.Sleep(5 * time.Second) //nolint:mnd // ports_within is 20 s: a running suite reports only later, so look at the hold
		if n.a.units[0].slot.IsTesting() || n.reports() != 0 {
			t.Fatal("a draining slot started its check")
		}
		// Undrained (the redeployed agent kept its drain, or fleet gave the move up), it is held at once and runs
		// the check it skipped.
		if e := control(t, n.nc, &natsapi.Control{Command: &natsapi.Control_Drain{Drain: false}}); e != "" {
			t.Fatal(e)
		}
		if !n.a.units[0].slot.IsTesting() {
			t.Fatal("undrained with a check due, the slot is not held from Ready")
		}
		if r := n.report(t, 3*time.Minute); r.GetCheckId() != "chk_2" || r.Level == nil || r.GetLevel() != 1 {
			t.Fatalf("report %v, want chk_2 passed at level 1", prototext.Format(r))
		}
	})
	t.Run("drained-mid-check", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0)
		for !n.checkRunning() {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Second) // the suite is under way
		// fleet drains the slot to move it while the old build's agent runs the new build's check (P2.2 D18).
		if e := control(t, n.nc, &natsapi.Control{Command: &natsapi.Control_Drain{Drain: true}}); e != "" {
			t.Fatal(e)
		}
		for deadline := time.Now().Add(2 * time.Minute); n.checkRunning(); {
			if time.Now().After(deadline) {
				t.Fatal("the check never ended")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if n.reports() != 0 {
			t.Fatalf("%d reports from a check its slot drained during", n.reports())
		}
	})
	t.Run("no-longer-asked-for", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{NoConfirm: true}, 0) // its check would fail
		for !n.checkRunning() {
			time.Sleep(10 * time.Millisecond)
		}
		n.mu.Lock()
		n.sc.Version, n.sc.Check = "v2", nil
		n.mu.Unlock()
		if e := control(t, n.nc, &natsapi.Control{Command: &natsapi.Control_ConfigChanged_{ConfigChanged: &natsapi.Control_ConfigChanged{}}}); e != "" {
			t.Fatal(e)
		}
		for deadline := time.Now().Add(2 * time.Minute); n.checkRunning(); {
			if time.Now().After(deadline) {
				t.Fatal("the check never ended")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if n.reports() != 0 || n.a.Slot().IsTesting() {
			t.Fatalf("%d reports, held %v, from a check its slot is no longer asked for", n.reports(), n.a.Slot().IsTesting())
		}
	})
	// A build with several matches per server is checked with that many at once (arena plan P2.11 T07).
	t.Run("several-matches", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0, func(n *node) { n.sc.MatchesPerServer = 2; n.matches = 2 })
		r := n.report(t, 3*time.Minute)
		if !slices.ContainsFunc(r.GetItems(), func(i *natsapi.CheckReport_CheckItem) bool {
			return i.GetItem() == 12 && i.GetStatus() == natsapi.CheckReport_CheckItem_STATUS_PASSED && i.GetLevel() == 1
		}) || r.Level == nil {
			t.Fatalf("report %v, want item 12 passed", prototext.Format(r))
		}
		n.waitReady(t, true)
	})
	capped := func(n *node) { withoutCheck(n); zero := uint32(0); n.sc.MaxLevel = &zero }
	// The game says hello after the slot config came: its hello is answered at the certified level.
	t.Run("level-capped/hello-after-config", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0, capped, func(n *node) { n.gameGate = make(chan struct{}) })
		for n.a.units[0].slot.State().GetConfigVersion() == "" {
			time.Sleep(10 * time.Millisecond)
		}
		close(n.gameGate)
		n.waitReady(t, true)
		if l := n.a.units[0].slot.State().GetLevel(); l != 0 {
			t.Fatalf("level %d, want 0: the build's check certified level 0", l)
		}
	})
	// The game said hello before the slot config came: it runs at the certified level and restarts.
	t.Run("level-capped/hello-before-config", func(t *testing.T) {
		t.Parallel()
		n := newTestNode(t, mockgame.Misbehaviour{}, 0, capped, func(n *node) { n.configGate = make(chan struct{}) })
		for !n.a.units[0].slot.Helloed() {
			time.Sleep(10 * time.Millisecond)
		}
		if l := n.a.units[0].slot.State().GetLevel(); l != 1 {
			t.Fatalf("level %d before the config, want the game's 1", l)
		}
		close(n.configGate)
		n.waitReady(t, true)
		if l := n.a.units[0].slot.State().GetLevel(); l != 0 {
			t.Fatalf("level %d, want 0: the build's check certified level 0", l)
		}
	})
}

// node is an agent on a test node with its game, NATS, and buildcheck's answers on slot.s1.check.
type node struct {
	cfg  Config
	nc   *nats.Conn
	a    *Agent
	stop func()

	mu        sync.Mutex
	sc        *natsapi.SlotConfig
	got       []*natsapi.CheckReport
	drop      int
	readyAt   time.Time // the first Ready announce
	reportAt  time.Time // the first report
	ready     bool      // the last announce's Ready
	gotReport chan struct{}
	// configGate, when set, holds slot.s1.config unanswered until closed; gameGate holds the game's start.
	configGate, gameGate chan struct{}
	apiAddr              string
	matches              int                    // the game's, when several
	second               *mockgame.Misbehaviour // of the game in the slot's second container; nil for one container
}

func withoutCheck(n *node) { n.sc.Check = nil }

// fastCheck is check chk_1 with the conformance suite's fast times (its own tests').
func fastCheck() *natsapi.TestCheck {
	return &natsapi.TestCheck{CheckId: "chk_1", PortsWithin: durationpb.New(20 * time.Second), HelloWithin: durationpb.New(5 * time.Second),
		Heartbeat: durationpb.New(time.Second), HeartbeatSlack: durationpb.New(400 * time.Millisecond),
		ConfirmWithin: durationpb.New(3 * time.Second), ControlWithin: durationpb.New(2 * time.Second),
		MatchLength: durationpb.New(3 * time.Second), ExitWithin: durationpb.New(5 * time.Second)}
}

func newTestNode(t *testing.T, mis mockgame.Misbehaviour, drop int, opts ...func(*node)) *node {
	t.Helper()
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	cfg := testConfig(t, url)
	cfg.GamePorts, cfg.GameHost = []int{testkit.FreePort(t), testkit.FreePort(t)}, testGameHost
	cfg.Game.HeartbeatEvery = time.Second
	if os.Getenv("AGENT_TEST_LOG") != "" {
		cfg.Log = slog.New(slog.NewTextHandler(os.Stderr, nil)).With("test", t.Name())
	}
	n := &node{cfg: cfg, nc: nc, drop: drop, gotReport: make(chan struct{})}
	n.sc = &natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "sec1",
		GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_API, //nolint:gosec // uid and gid
		Ports: []*natsapi.GamePort{{Number: uint32(cfg.GamePorts[0]), Protocol: natsapi.GamePort_PROTOCOL_BOTH}, //nolint:gosec // a test port
			{Number: uint32(cfg.GamePorts[1]), Protocol: natsapi.GamePort_PROTOCOL_BOTH}}, //nolint:gosec // a test port
		Check: fastCheck()}
	for _, o := range opts {
		o(n)
	}
	secrets := &natsapi.SlotSecrets{Version: "sec1", SlotSecret: []byte("0123456789abcdef0123456789abcdef")}
	var second net.Listener
	if n.second != nil {
		if second, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(t)))); err != nil {
			t.Fatal(err)
		}
		n.cfg.More = []UnitConfig{{GameHost: "127.0.0.3", GameDir: t.TempDir(), PublicPorts: []int{23421, 23422}, APIListener: second}}
		secrets.MoreUnits = []*natsapi.UnitSecrets{{SlotSecret: []byte("fedcba9876543210fedcba9876543210")}}
	}
	respond := func(subject string, reply func(*nats.Msg) []byte) {
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) {
			if b := reply(m); b != nil {
				_ = m.Respond(b)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	respond("slot.s1.jwks", func(*nats.Msg) []byte { return []byte(`{"keys":[]}`) })
	respond("slot.s1.config", func(*nats.Msg) []byte {
		if n.configGate != nil {
			select {
			case <-n.configGate:
			default:
				return nil // fleet does not answer yet: the agent asks again
			}
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		b, _ := proto.Marshal(n.sc)
		return b
	})
	cert, key, sum, err := mockwire.SlotCert()
	if err != nil {
		t.Fatal(err)
	}
	respond("slot.s1.secrets", func(*nats.Msg) []byte {
		secrets.CertPem, secrets.KeyPem, secrets.CertSha256 = string(cert), string(key), sum
		b, _ := proto.Marshal(secrets)
		return b
	})
	respond("slot.s1.check", func(m *nats.Msg) []byte {
		var r natsapi.CheckReport
		if err := proto.Unmarshal(m.Data, &r); err != nil {
			t.Error(err)
			return nil
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		n.got = append(n.got, &r)
		if len(n.got) == 1 {
			n.reportAt = time.Now()
			close(n.gotReport)
		}
		if len(n.got) <= n.drop {
			return nil // buildcheck does not answer: the agent sends it again
		}
		b, _ := proto.Marshal(&natsapi.CheckAck{CheckId: r.GetCheckId()})
		return b
	})
	if _, err := nc.Subscribe("slot.s1.announce", func(m *nats.Msg) {
		var a natsapi.Announce
		if proto.Unmarshal(m.Data, &a) != nil {
			return
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		n.ready = a.GetGame().GetReady()
		if n.ready && n.readyAt.IsZero() {
			n.readyAt = time.Now()
		}
	}); err != nil {
		t.Fatal(err)
	}
	_ = nc.Flush()

	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(t)))) // which the agent takes again when it restarts
	if err != nil {
		t.Fatal(err)
	}
	n.cfg.APIListener = l
	addr := l.Addr().String()
	n.start(t)

	// The game sees a restart it is asked for once its wait for a match ends. The contract's 30 s fit in the check's
	// 60 s for hello; they are scaled down with fastCheck's 5 s, or a restarted game is checked at level 0.
	gameCfg := mockgame.Config{Level: 1, AllocationWait: 1, Ports: cfg.GamePorts, DataDir: cfg.GameDir, AgentURL: "http://" + addr,
		ControlPort: testkit.FreePort(t), Misbehave: mis, Matches: n.matches, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	if n.second != nil { // on another address, since both containers listen on the same ports
		gameCfg.Host = testGameHost
		other := gameCfg
		other.Host, other.DataDir, other.AgentURL = n.cfg.More[0].GameHost, n.cfg.More[0].GameDir, "http://"+second.Addr().String()
		other.ControlPort, other.Misbehave = testkit.FreePort(t), *n.second
		var wg sync.WaitGroup
		wg.Go(func() { supervise(ctx, t, other) })
		t.Cleanup(func() { cancel(); wg.Wait() })
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if n.gameGate != nil {
			select {
			case <-ctx.Done():
				return
			case <-n.gameGate:
			}
		}
		supervise(ctx, t, gameCfg)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return n
}

// start starts the agent, again on the same address after stop.
func (n *node) start(t *testing.T) {
	t.Helper()
	if n.cfg.APIListener == nil {
		l, err := net.Listen("tcp", n.addr())
		if err != nil {
			t.Fatal(err)
		}
		n.cfg.APIListener = l
	}
	a, err := New(n.cfg)
	if err != nil {
		t.Fatal(err)
	}
	n.a = a
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	addr := n.cfg.APIListener.Addr().String()
	n.cfg.APIListener = nil
	n.apiAddr = addr
	n.stop = func() { cancel(); <-done }
	t.Cleanup(n.stop)
}

func (n *node) addr() string { return n.apiAddr }

func (n *node) withCheck() {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := proto.Clone(fastCheck()).(*natsapi.TestCheck)
	c.CheckId = "chk_2"
	n.sc.Version, n.sc.Check = "v2", c
}

// report waits for the first report.
func (n *node) report(t *testing.T, within time.Duration) *natsapi.CheckReport {
	t.Helper()
	select {
	case <-n.gotReport:
	case <-time.After(within):
		t.Fatal("no check report")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.got[0]
}

func (n *node) checkRunning() bool {
	n.a.test.mu.Lock()
	defer n.a.test.mu.Unlock()
	return n.a.units[0].running != ""
}

func (n *node) reports() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.got)
}

func (n *node) sawReady() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.readyAt.IsZero()
}

// readyBeforeReport says whether a Ready announce came before the first report.
func (n *node) readyBeforeReport() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.readyAt.IsZero() && (n.reportAt.IsZero() || n.readyAt.Before(n.reportAt))
}

// waitReady waits until the announces say ready, or for some seconds that they stay not ready.
func (n *node) waitReady(t *testing.T, want bool) {
	t.Helper()
	if !want {
		time.Sleep(5 * time.Second) //nolint:mnd // the game restarted after the suite and is back by now
		return
	}
	for deadline := time.Now().Add(time.Minute); ; {
		n.mu.Lock()
		ready := n.ready
		n.mu.Unlock()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			n.mu.Lock()
			defer n.mu.Unlock()
			var reports []string
			for _, r := range n.got {
				reports = append(reports, prototext.Format(r))
			}
			t.Fatalf("the slot never announced itself Ready: held for its check %v, state %v, reports %v",
				n.a.units[0].slot.IsTesting(), n.a.units[0].slot.State(), reports)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// supervise runs the game as FluxOS runs a slot's game component: started again a second after a clean exit, and
// paced after a crash.
func supervise(ctx context.Context, t *testing.T, cfg mockgame.Config) {
	for {
		g, err := mockgame.New(cfg)
		if err != nil {
			t.Error(err)
			return
		}
		code, err := g.Run(ctx)
		if ctx.Err() != nil {
			return
		}
		for _, f := range []string{"match.json", "ended", "restart"} {
			if err := os.Remove(filepath.Join(cfg.DataDir, ".arena", f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
		wait := time.Second
		if code != 0 {
			t.Logf("the game crashed: code %d, %v", code, err)
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
