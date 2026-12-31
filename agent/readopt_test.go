package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// TestReadoptMatches (arena plan P2.3 T30, D29; contract 1.1) over NATS: an agent restarted during a match announces
// the match from its first announce, with no gap for allocator's held keys (D28), and reports the game's own end of
// it afterwards; a match the game no longer holds after the restart is reported ended with reason agent_restarted.
// The game side's edge cases are gameapi's TestReadoptMatches.
func TestReadoptMatches(t *testing.T) {
	for _, tc := range []struct {
		name        string
		restartGame bool
		duration    time.Duration
		endReason   string
	}{
		// The game keeps its match through the restart and ends it itself afterwards, with its results.
		{"announced-again", false, 2 * time.Second, "completed"},
		// The game restarted too while the agent was down: its new process says hello, and the match is over.
		{"game-restarted", true, time.Minute, "game_restarted"},
	} {
		t.Run(tc.name, func(t *testing.T) { readopt(t, tc.restartGame, tc.duration, tc.endReason) })
	}
}

func readopt(t *testing.T, restartGame bool, duration time.Duration, endReason string) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	respond := func(subject string, reply func(*nats.Msg) []byte) {
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) { _ = m.Respond(reply(m)) }); err != nil {
			t.Fatal(err)
		}
	}
	respond("slot.s1.jwks", func(*nats.Msg) []byte { return []byte(`{"keys":[]}`) })
	respond("slot.s1.config", func(*nats.Msg) []byte {
		b, _ := proto.Marshal(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET,
			GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid())}) //nolint:gosec // uid and gid
		return b
	})
	events, _ := nc.SubscribeSync("slot.s1.match")
	_ = nc.Flush()

	cfg := testConfig(t, url)
	cfg.Game.HeartbeatEvery, cfg.Game.Watchdog = 100*time.Millisecond, 2*time.Second
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(t))))
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	cfg.APIListener = l
	cfg.GamePorts[0] = testkit.FreePort(t) // 7001 may be another package's, whose tests run beside these
	stop := start(t, cfg)

	game := func() (stop func()) {
		g, err := mockgame.New(mockgame.Config{Level: 1, Ports: []int{cfg.GamePorts[0]}, Host: "127.0.0.1", DataDir: cfg.GameDir,
			AgentURL: "http://" + addr, MatchDuration: duration, AllocationWait: 1, Poll: 50 * time.Millisecond,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { play(ctx, t, g); close(done) }()
		stop = func() { cancel(); <-done }
		t.Cleanup(stop)
		return stop
	}
	stopGame := game()

	announces, _ := nc.SubscribeSync("slot.s1.announce")
	for deadline := time.Now().Add(10 * time.Second); ; {
		if a := nextAnnounce(t, announces); a.GetGame().GetReady() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
	}
	b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: "m1", Port: 23411, ContainerPort: uint32(cfg.GamePorts[0]),
		MaxDurationS: 600, AllocatedAt: timestamppb.Now(), Players: []*natsapi.Player{}}})
	m, err := nc.Request("slot.s1.allocate", b, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var rep natsapi.AllocateReply
	if err := proto.Unmarshal(m.Data, &rep); err != nil || !rep.GetAccepted() {
		t.Fatalf("allocate: %v %v", &rep, err)
	}
	if e := nextEvent(t, events); e.GetConfirmed() == nil {
		t.Fatalf("%v, want confirmed", e)
	}

	stop() // the agent's container stops
	if restartGame {
		stopGame() // and the game's process too; its successor starts below, once the agent is back
	}
	_ = announces.Unsubscribe()
	announces, _ = nc.SubscribeSync("slot.s1.announce")
	_ = nc.Flush()
	l, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg.APIListener = l
	start(t, cfg) // and starts again

	first := nextAnnounce(t, announces)
	if ms := first.GetGame().GetMatches(); len(ms) != 1 || ms[0].GetMatchId() != "m1" || !ms[0].GetConfirmed() {
		t.Fatalf("first announce after the restart holds %v, want m1 confirmed", ms)
	}
	if restartGame {
		game()
	}
	e := nextEvent(t, events)
	if e.GetEnded().GetReason() != endReason {
		t.Fatalf("%v, want ended %s", e, endReason)
	}
	if endReason == "completed" && len(e.GetEnded().GetResultsJson()) == 0 {
		t.Errorf("the game's results were lost: %v", e)
	}
}

// start runs an agent until the returned stop, or the test's end.
func start(t *testing.T, cfg Config) (stop func()) {
	t.Helper()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func nextAnnounce(t *testing.T, sub *nats.Subscription) *natsapi.Announce {
	t.Helper()
	m, err := sub.NextMsg(10 * time.Second)
	if err != nil {
		t.Fatal("no announce:", err)
	}
	var a natsapi.Announce
	if err := proto.Unmarshal(m.Data, &a); err != nil {
		t.Fatal(err)
	}
	return &a
}

func nextEvent(t *testing.T, sub *nats.Subscription) *natsapi.MatchEvent {
	t.Helper()
	m, err := sub.NextMsg(10 * time.Second)
	if err != nil {
		t.Fatal("no match event:", err)
	}
	var e natsapi.MatchEvent
	if err := proto.Unmarshal(m.Data, &e); err != nil {
		t.Fatal(err)
	}
	return &e
}
