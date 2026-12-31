package slot_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
)

const within = 10 * time.Second

// game records what the slot tells it.
type game struct {
	mu      sync.Mutex
	started []*slot.Match
	ended   map[string]string
	seats   []string
	warned  int
}

func (g *game) MatchStarted(m *slot.Match) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.started = append(g.started, m)
}

func (g *game) MatchEnded(m *slot.Match, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ended[m.MatchId] = reason
}

func (g *game) SeatGiven(_ *slot.Match, p agentapi.Player, rejoin bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seats = append(g.seats, p.PlayerId)
	if rejoin {
		g.seats = append(g.seats, "again")
	}
}

func (g *game) MatchEnding(*slot.Match, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.warned++
}

// rig is a slot running against the in-process mock agent.
type rig struct {
	t     *testing.T
	g     *game
	agent *mockagent.Agent
	addr  string
	srv   *http.Server
	s     *slot.Slot
	stop  context.CancelFunc
	done  chan error
}

func newRig(t *testing.T, cfg mockagent.Config, edit func(*slot.Options), made ...func(slot.Options, *game) *slot.Slot) *rig {
	t.Helper()
	if cfg.HeartbeatMs == 0 {
		cfg.HeartbeatMs = 20
	}
	a, err := mockagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, g: &game{ended: map[string]string{}}, agent: a, addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(t))), done: make(chan error, 1)} // the agent listens when the test says so
	o := slot.Options{AgentURL: "http://" + r.addr, RetryEvery: 5 * time.Millisecond, PollWait: time.Second, JoinWait: time.Second,
		EarlyJoinWait: 200 * time.Millisecond, Log: slog.New(slog.DiscardHandler)}
	if edit != nil {
		edit(&o)
	}
	r.s = slot.New(o, r.g)
	for _, f := range made {
		r.s = f(o, r.g)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	go func() { r.done <- r.s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		r.up() // so what is left to report is
		r.down()
	})
	return r
}

func (r *rig) up() {
	r.t.Helper()
	if r.srv != nil {
		return
	}
	l, err := net.Listen("tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	r.srv = &http.Server{Handler: r.agent.Handler(), ReadHeaderTimeout: within}
	go func(s *http.Server) { _ = s.Serve(l) }(r.srv)
}

func (r *rig) down() {
	if r.srv != nil {
		_ = r.srv.Close()
		r.srv = nil
	}
}

func (r *rig) wait(what string, cond func(mockagent.Observations) bool) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), within)
	defer cancel()
	if err := r.agent.WaitFor(ctx, cond); err != nil {
		r.t.Fatalf("%s: %v", what, err)
	}
}

// match gives the slot a match of longest time d and waits until it is confirmed.
func (r *rig) match(id string, d time.Duration, edit ...func(*agentapi.MatchContext)) *slot.Match {
	r.t.Helper()
	m := agentapi.MatchContext{MatchId: id, MaxDurationS: int(d.Seconds())}
	for _, f := range edit {
		f(&m)
	}
	if _, err := r.agent.Allocate(m); err != nil {
		r.t.Fatal(err)
	}
	r.wait(id+" confirmed", func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Readies, func(x mockagent.Timed[agentapi.Ready]) bool { return x.Body.MatchId != nil && *x.Body.MatchId == id })
	})
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	return r.g.started[slices.IndexFunc(r.g.started, func(m *slot.Match) bool { return m.MatchId == id })]
}

func (r *rig) ended(id, reason string) {
	r.t.Helper()
	r.wait(id+" ended", func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Ended, func(x mockagent.Timed[agentapi.MatchEnded]) bool {
			return x.Body.MatchId == id && x.Body.Reason == reason
		})
	})
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	if r.g.ended[id] != reason {
		r.t.Errorf("the game was told %s ended with %q, not %q", id, r.g.ended[id], reason)
	}
}

func (r *rig) join(id, player string) error {
	_, err := r.s.Join(r.t.Context(), id, player, mockagent.Seat(id, player))
	return err
}

func (r *rig) exits() {
	r.t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Fatalf("Run: %v", err)
		}
	case <-time.After(within):
		r.t.Fatal("Run did not return")
	}
}

func refused(err error) string {
	var r *slot.Refused
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func players(o mockagent.Observations, id string, n int) bool {
	return len(o.Heartbeats) > 0 && slices.Contains(o.Heartbeats[len(o.Heartbeats)-1].Body.Matches, agentapi.MatchLoad{MatchId: id, Players: n})
}

// TestSlotLoop is the contract's level 1, step by step, against the in-process mock agent.
func TestSlotLoop(t *testing.T) {
	t.Run("match", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, nil)
		r.up()
		m := r.match("m1", time.Minute)
		if err := r.join("m1", "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.Join(t.Context(), "m1", "b", "stolen"); refused(err) != "bad_signature" {
			t.Errorf("a bad seat: %v", err)
		}
		if err := r.join("m0", "a"); refused(err) != slot.NoMatch {
			t.Errorf("another match: %v", err)
		}
		r.wait("a is counted", func(o mockagent.Observations) bool { return players(o, "m1", 1) })
		if err := r.agent.AddSeats("m1", []agentapi.Player{{PlayerId: "late"}}, true); err != nil {
			t.Fatal(err)
		}
		r.wait("the seat is read", func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.SeatReads, func(x mockagent.Timed[mockagent.SeatRead]) bool { return x.Body.After == 1 }) || len(r.seats()) == 2
		})
		m.Leave("a", "")
		m.Leave("a", "") // twice is once
		m.End("", map[string]any{"winner": "a"})
		r.ended("m1", slot.Completed)
		o := r.agent.Observed()
		if len(o.Lefts) != 1 || o.Ended[0].At.Before(o.Lefts[0].At) || (*o.Ended[0].Body.Results)["winner"] != "a" {
			t.Errorf("left %v, ended %v", o.Lefts, o.Ended)
		}
		if err := r.join("m1", "a"); refused(err) != slot.NoMatch {
			t.Errorf("a match over: %v", err)
		}
		r.match("m2", time.Minute).End("draw", nil) // the next one, in memory
		r.ended("m2", "draw")
	})

	t.Run("agent-late", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, nil)
		time.Sleep(50 * time.Millisecond)
		r.up()
		r.match("m1", time.Minute)
	})

	t.Run("agent-away", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.JoinWait = 50 * time.Millisecond })
		r.up()
		m := r.match("m1", time.Minute)
		r.down()
		if err := r.join("m1", "a"); refused(err) != slot.AgentUnavailable {
			t.Errorf("unchecked seat: %v", err)
		}
		if len(m.Players()) != 0 {
			t.Error("a player was let in unchecked")
		}
		m.End("", nil)
		time.Sleep(30 * time.Millisecond)
		r.up()
		r.ended("m1", slot.Completed)
	})

	t.Run("two-matches", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Matches = 2 })
		r.up()
		a, b := r.match("m1", time.Minute), r.match("m2", time.Minute)
		if r.join("m1", "a") != nil || r.join("m2", "b") != nil {
			t.Fatal("a join was refused")
		}
		r.wait("both are listed", func(o mockagent.Observations) bool { return players(o, "m1", 1) && players(o, "m2", 1) })
		a.End("", nil)
		r.ended("m1", slot.Completed)
		if !slices.Equal(b.Players(), []string{"b"}) {
			t.Error("one match's end touched the other")
		}
		r.match("m3", time.Minute) // m1's place is free again
	})

	t.Run("early-join", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.EarlyJoinWait = within })
		r.up()
		got := make(chan error, 1)
		go func() { got <- r.join("m1", "a") }()
		time.Sleep(20 * time.Millisecond)
		r.match("m1", time.Minute)
		if err := <-got; err != nil {
			t.Error(err)
		}
	})

	t.Run("max-duration", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.EndWarning = 700 * time.Millisecond })
		r.up()
		r.match("m1", time.Second)
		r.ended("m1", slot.MaxDuration)
		r.g.mu.Lock()
		defer r.g.mu.Unlock()
		if r.g.warned != 1 {
			t.Errorf("warned %d times", r.g.warned)
		}
	})

	t.Run("clock-skew", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, nil)
		r.up()
		m := r.match("m1", time.Minute, func(m *agentapi.MatchContext) { m.AllocatedAt = time.Now().Add(-time.Hour) })
		select {
		case <-m.Done():
			t.Error("a clock an hour off ended the match at once")
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("drain", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.PollWait = time.Second })
		r.up()
		m := r.match("m1", time.Minute)
		if err := r.agent.SetDrain(true); err != nil {
			t.Fatal(err)
		}
		n := len(r.agent.Observed().Heartbeats)
		r.wait("the flag is read", func(o mockagent.Observations) bool { return len(o.Heartbeats) > n+1 })
		m.End("", nil)
		r.ended("m1", slot.Completed)
		if _, err := r.agent.Allocate(agentapi.MatchContext{MatchId: "m2", MaxDurationS: 60}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if o := r.agent.Observed(); len(o.Taken) != 1 {
			t.Errorf("a draining server took %v", o.Taken)
		}
	})

	t.Run("restart", func(t *testing.T) {
		r := newRig(t, mockagent.Config{}, nil)
		r.up()
		m := r.match("m1", time.Minute)
		if err := r.agent.RequestRestart(false); err != nil {
			t.Fatal(err)
		}
		n := len(r.agent.Observed().Heartbeats)
		r.wait("the flag is read", func(o mockagent.Observations) bool { return len(o.Heartbeats) > n+1 })
		select {
		case err := <-r.done:
			t.Fatal("it left its match", err)
		default:
		}
		m.End("", nil)
		r.exits()
	})

	t.Run("exit", func(t *testing.T) {
		r := newRig(t, mockagent.Config{Next: agentapi.Exit}, nil)
		r.up()
		r.match("m1", time.Minute).End("", nil)
		r.exits()
	})

	// A server with room for a second match has asked for one when the first ends and says to exit: it does not wait it out.
	t.Run("exit-while-asking", func(t *testing.T) {
		r := newRig(t, mockagent.Config{Next: agentapi.Exit}, func(o *slot.Options) { o.Matches, o.PollWait = 2, time.Minute })
		r.up()
		m := r.match("m1", time.Minute)
		time.Sleep(50 * time.Millisecond) // it asks for the next
		m.End("", nil)
		r.exits()
	})

	t.Run("no-agent-address", func(t *testing.T) {
		if err := slot.New(slot.Options{}, &game{}).Run(t.Context()); err == nil {
			t.Error("no error")
		}
	})
}

func (r *rig) seats() []string {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	return slices.Clone(r.g.seats)
}

// TestSlotShutdown: a stop ends the matches, tells the game, reports them, and Run returns nil within the wait, with the
// agent there or not.
func TestSlotShutdown(t *testing.T) {
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Matches = 2 })
	r.up()
	r.match("m1", time.Minute)
	r.match("m2", time.Minute)
	r.stop()
	r.exits()
	r.ended("m1", slot.Shutdown)
	r.ended("m2", slot.Shutdown)

	away := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.ShutdownWait = 100 * time.Millisecond })
	away.up()
	away.match("m1", time.Minute)
	away.down()
	begin := time.Now()
	away.stop()
	away.exits()
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("it took %s to stop without its agent", d)
	}
}

// TestPathInAgentURL (arena plan P2.8 container lending D6): on a server shared with another game AGENT_URL ends in a path,
// and every call goes below it.
func TestPathInAgentURL(t *testing.T) {
	const path = "/t/0123456789abcdef"
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.AgentURL += path })
	l, err := net.Listen("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = &http.Server{Handler: http.StripPrefix(path, r.agent.Handler()), ReadHeaderTimeout: within} // 404 to any other path
	go func() { _ = r.srv.Serve(l) }()
	m := r.match("m1", time.Minute)
	if err := r.join("m1", "ada"); err != nil {
		t.Fatal(err)
	}
	r.wait("a heartbeat with ada", func(o mockagent.Observations) bool { return players(o, "m1", 1) })
	m.Leave("ada", "")
	m.End("", nil)
	r.ended("m1", slot.Completed)
}

// TestEmptyEnd (arena plan P2.8 container lending D20): a match that the agent ended, with nobody in it, ends in the game too; one
// with a player in it goes on, as after an agent that lost its matches.
func TestEmptyEnd(t *testing.T) {
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Matches = 2 })
	r.up()
	r.match("m1", time.Minute)
	busy := r.match("m2", time.Minute)
	if err := r.join("m2", "ada"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "m2"} {
		if err := r.agent.Drop(id); err != nil {
			t.Fatal(err)
		}
	}
	r.ended("m1", slot.Empty)
	select {
	case <-busy.Done():
		t.Error("a match with a player in it ended")
	case <-time.After(200 * time.Millisecond):
	}
}
