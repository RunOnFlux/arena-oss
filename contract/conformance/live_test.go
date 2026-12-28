package conformance

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// The live harness's tests (arena plan P2.2 T04): the same suite, in-process, as an agent on a test node runs it. The
// mock game runs in this process the way FluxOS runs a slot's game component, started again at once after a clean
// exit and only after a backoff after a crash (P2.2 F7); the mock agent stands in for the agent's game side; the
// harness reaches the game at its own address, as the agent's container reaches fluxgame_<app>.

// liveGameHost is the game's address as the harness reaches it: another loopback address than 127.0.0.1, so a game
// bound to 127.0.0.1 alone (ListenLoopback) does not answer there, as it does not answer the agent's container.
const liveGameHost = "127.0.0.2"

// The stand-in for FluxOS: a clean exit is started again after restartAfter (a container's start), a crash only after
// crashBackoff, longer than any run here.
const (
	restartAfter = time.Second
	crashBackoff = 10 * time.Minute
)

// liveCannotSee are the misbehaviours the live harness cannot show, and why; the test checks the item is not run
// rather than failed.
var liveCannotSee = map[string]struct {
	item int
	why  string
}{
	"IgnoreJoinVerdict/client": {4, "players join only through the test client, which the live harness does not run (P2.2 Q1, Q13)"},
	"ExitOnAgentError":         {10, "it shows only when the agent restarts, and the live harness runs inside the agent"},
}

// runLive runs the suite with the live harness against the mock game at level with misbehave, its players joining
// through clients of transport when one is named.
func runLive(t *testing.T, level int, misbehave, transport string, edit ...func(*Options, *mockgame.Config)) *Report {
	t.Helper()
	mis, err := mockgame.ParseMisbehaviour(misbehave)
	if err != nil {
		t.Fatal(err)
	}
	o := fast(level, misbehave)
	o.Image, o.AgentImage, o.Env = "mockgame (in-process)", "", nil
	dir := t.TempDir()
	agent, err := mockagent.New(mockagent.Config{SlotID: "slot-live", DataDir: dir, HeartbeatMs: int(o.Heartbeat / time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(agent.Handler())
	t.Cleanup(srv.Close)
	cfg := mockgame.Config{Level: level, DataDir: dir, AgentURL: srv.URL, ControlPort: testkit.FreePort(t), Misbehave: mis}
	if transport == "" {
		cfg.Ports = []int{testkit.FreePort(t), testkit.FreePort(t)}
		o.Ports = []Port{{Number: cfg.Ports[0], Protocol: Both}, {Number: cfg.Ports[1], Protocol: Both}}
	} else {
		cfg.Ports = []int{testkit.FreePort(t)}
		cfg.Transports, cfg.Joins = map[int]string{cfg.Ports[0]: transport}, mockgame.JoinsClients
		o.Ports = []Port{{Number: cfg.Ports[0], Protocol: mockwire.Protocol(transport)}}
		o.MatchLength = overClients(o, transport).MatchLength
	}
	for _, f := range edit {
		f(&o, &cfg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	started := time.Now()
	game := make(chan struct{})
	go func() { defer close(game); superviseGame(ctx, t, cfg) }()
	t.Cleanup(func() { cancel(); <-game })

	r, err := RunWith(ctx, &Live{Agent: agent, GameHost: liveGameHost, AgentURL: srv.URL, Started: started}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + r.String())
	return r
}

// superviseGame runs the mock game as FluxOS runs a slot's game component, until ctx ends: started again
// restartAfter after a clean exit, crashBackoff after a crash. Between runs it does what the agent does once a level
// 0 game has exited (agent/gameapi): the match file, the ended file and the restart request are gone.
func superviseGame(ctx context.Context, t *testing.T, cfg mockgame.Config) {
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
		if err != nil {
			t.Logf("the game: %v", err)
		}
		for _, f := range []string{"match.json", "ended", "restart"} {
			if err := os.Remove(filepath.Join(cfg.DataDir, ".arena", f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
		wait := restartAfter
		if code != 0 {
			wait = crashBackoff
		}
		if sleep(ctx, wait) != nil {
			return
		}
	}
}

// wantObserved: every check says how it was observed, and the harness-specific ones as the live harness does.
func wantObserved(t *testing.T, r *Report, how Observing) {
	t.Helper()
	if r.Harness != how.Harness {
		t.Errorf("harness %q, want %q", r.Harness, how.Harness)
	}
	byName := map[string]string{"1 ports": how.Ports, "9 ports": how.Reach, "1 control port": how.ControlPort, "9 exit": how.Exit}
	for _, c := range r.Checks {
		want, ok := byName[strconv.Itoa(c.Item)+" "+c.Name]
		if c.Observed == "" || (ok && c.Observed != want) {
			t.Errorf("item %d %s observed %q, want %q", c.Item, c.Name, c.Observed, want)
		}
	}
}

func TestLiveHarness(t *testing.T) {
	live := (&Live{}).Observing()
	t.Run("levels", func(t *testing.T) {
		for _, c := range []struct {
			level, want int
		}{{0, 0}, {1, 1}, {2, 1}} {
			t.Run(strconv.Itoa(c.level), func(t *testing.T) {
				t.Parallel()
				r := runLive(t, c.level, "", "")
				wantPass(t, r, c.want)
				wantObserved(t, r, live)
				if c.level == 0 && !slices.ContainsFunc(r.Checks, func(ch Check) bool { return ch.Name == "exit" && ch.Status == Pass }) {
					t.Error("no passed exit check at level 0")
				}
			})
		}
	})
	t.Run("misbehaviours", func(t *testing.T) {
		for name, c := range misbehaviours {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := runLive(t, c.level, c.misbehave, c.client)
				wantObserved(t, r, live)
				if blind, ok := liveCannotSee[name]; ok {
					t.Logf("the live harness cannot see this misbehaviour: %s", blind.why)
					notRun := slices.ContainsFunc(r.Checks, func(ch Check) bool { return ch.Item == blind.item && ch.Status == NotRun })
					want := -1 // a required item not run names no level; advice (item 10) keeps it
					if len(c.items) == 0 {
						want = c.level
					}
					if failed := failedItems(r); len(failed) > 0 || !notRun || r.Level != want {
						t.Errorf("failed items %v, level %d, item %d not run %v; want no failure, item %d not run and level %d",
							failed, r.Level, blind.item, notRun, blind.item, want)
					}
					return
				}
				want := -1 // a game that fails only advice keeps its level
				if len(c.items) == 0 {
					want = c.level
				}
				if failed := failedItems(r); !slices.Equal(failed, c.items) || r.Level != want {
					t.Errorf("failed items %v, level %d; want items %v and level %d", failed, r.Level, c.items, want)
				}
				if c.advice != nil {
					if got := failedAdvice(r); !slices.Equal(got, c.advice) {
						t.Errorf("failed advice %v, want %v", got, c.advice)
					}
				}
			})
		}
	})
}

// TestQuick (arena plan P2.8 quick start D1): the quick check passes a good game well before one match would end, still
// fails a game that cannot be reached, played on or trusted, and says nothing of what only a match played out shows.
func TestQuick(t *testing.T) {
	long := func(o *Options, _ *mockgame.Config) { o.Quick, o.MatchLength, o.Matches = true, time.Hour, 5 }
	for _, c := range []struct {
		level, want int
	}{{0, 0}, {1, 1}, {2, 1}} {
		t.Run("level-"+strconv.Itoa(c.level), func(t *testing.T) {
			t.Parallel()
			r := runLive(t, c.level, "", "", long) // an hour's match: waiting for its end would run into the test's limit
			if !r.Passed() || r.Level != c.want {
				t.Errorf("level %d, passed %v, want level %d", r.Level, r.Passed(), c.want)
			}
		})
	}
	needPlay := []string{"SkipHeartbeats", "HeartbeatEvery", "IgnoreJoinVerdict", "IgnoreJoinVerdict/client", "NoReset", "IgnoreMaxDuration",
		"NonZeroExit", "ExitOnAgentError", "IgnoreSeats", "IgnoreKicks"}
	for name, c := range misbehaviours {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runLive(t, c.level, c.misbehave, c.client, long)
			want, level := c.items, -1
			if slices.Contains(needPlay, name) {
				want, level = nil, min(c.level, MaxLevel)
			}
			if failed := failedItems(r); !slices.Equal(failed, want) || r.Level != level {
				t.Errorf("failed items %v, level %d; want items %v and level %d", failed, r.Level, want, level)
			}
		})
	}
}

// helloAgent is an agent's game side that has seen n hellos; nothing else of it is used.
type helloAgent struct {
	mockagent.Driven
	n atomic.Int32
}

func (h *helloAgent) Observed() mockagent.Observations {
	return mockagent.Observations{Hellos: make([]mockagent.Timed[agentapi.Hello], h.n.Load())}
}

// TestLiveExitByHello (arena plan P2.2 Q14, the owner's answer A): a game started again quicker than the probes see
// its port quiet still shows its exit, by a new hello; with neither, WaitExit sees no exit by the deadline.
func TestLiveExitByHello(t *testing.T) {
	l, err := net.Listen("tcp", net.JoinHostPort(liveGameHost, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	agent := &helloAgent{}
	agent.n.Store(1)
	live := &Live{Agent: agent, GameHost: liveGameHost, o: Options{Ports: []Port{{Number: port, Protocol: TCP}}, ExitWithin: time.Second}}
	ctx := context.Background()
	ex, err := live.WaitExit(ctx, time.Now().Add(500*time.Millisecond))
	if err != nil || ex.Exited {
		t.Fatalf("no new hello: %+v %v", ex, err)
	}
	time.AfterFunc(300*time.Millisecond, func() { agent.n.Store(2) })
	ex, err = live.WaitExit(ctx, time.Now().Add(5*time.Second))
	if err != nil || !ex.Exited || !ex.Clean {
		t.Fatalf("after a new hello: %+v %v", ex, err)
	}
}
