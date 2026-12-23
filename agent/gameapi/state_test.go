package gameapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// agentRig is a slot's game side that can crash and start again on the same volumes and the same URL, as the agent's
// container does when FluxOS restarts it. While it is down, every call to it is cut off.
type agentRig struct {
	t                   *testing.T
	dir, state, url     string
	port                int
	ports               []int // more match ports than the one (limit_test.go)
	now                 func() time.Time
	events              chan *natsapi.MatchEvent
	mu                  sync.Mutex
	s                   *Slot
	gen                 int
	down                bool
	stop                context.CancelFunc
	watchdog, beatEvery time.Duration
}

func newAgentRig(t *testing.T) *agentRig {
	t.Helper()
	r := &agentRig{t: t, dir: t.TempDir(), state: t.TempDir(), port: testkit.FreePort(t), now: time.Now,
		events: make(chan *natsapi.MatchEvent, 64), watchdog: 800 * time.Millisecond, beatEvery: 100 * time.Millisecond}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		s, down := r.s, r.down
		r.mu.Unlock()
		if down || s == nil {
			panic(http.ErrAbortHandler) // the connection is cut, as by a container that stopped
		}
		s.Handler().ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	t.Cleanup(r.crash)
	return r
}

// start starts the slot's game side from what its volumes hold, without the slot config yet.
func (r *agentRig) start() *Slot {
	r.t.Helper()
	r.mu.Lock()
	r.gen++
	gen := r.gen
	r.mu.Unlock()
	ports := []Port{{r.port, r.port}}
	if r.ports != nil {
		ports = nil
		for _, p := range r.ports {
			ports = append(ports, Port{p, p})
		}
	}
	s, err := New(Config{SlotID: "s1", DataDir: r.dir, StateDir: r.state, GameHost: "127.0.0.1", Ports: ports,
		HeartbeatEvery: r.beatEvery, Watchdog: r.watchdog, ConfirmWithin: 2 * time.Second, HelloWithin: 500 * time.Millisecond,
		ProbeEvery: 50 * time.Millisecond, MaxWait: time.Second, Now: func() time.Time { return r.now() },
		Events: func(e *natsapi.MatchEvent) {
			r.mu.Lock()
			current := gen == r.gen
			r.mu.Unlock()
			if current { // a crashed agent reports nothing more
				r.events <- e
			}
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = s.Run(ctx) }()
	r.mu.Lock()
	r.s, r.stop, r.down = s, cancel, false
	r.mu.Unlock()
	return s
}

// apply sends the slot config, as fleet does once the agent is connected.
func (r *agentRig) apply() {
	r.t.Helper()
	if err := r.slot().Apply(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET,
		GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_PROBE}); err != nil { //nolint:gosec // uid and gid
		r.t.Fatal(err)
	}
}

func (r *agentRig) slot() *Slot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s
}

// crash stops the game side at once: its calls are cut off, its timers and its loop stop, and it saves nothing more.
func (r *agentRig) crash() {
	r.mu.Lock()
	s, stop := r.s, r.stop
	r.down, r.gen = true, r.gen+1
	r.mu.Unlock()
	if s == nil {
		return
	}
	stop()
	s.mu.Lock()
	for _, m := range s.matches {
		if m.timer != nil {
			m.timer.Stop()
		}
	}
	s.cfg.StateDir = "" // a dead process writes nothing
	s.mu.Unlock()
	_ = s.Close()
}

func (r *agentRig) match(id string, maxS uint32, at time.Time) *natsapi.Match {
	return &natsapi.Match{MatchId: id, MatchToken: "mt", Port: uint32(r.port), ContainerPort: uint32(r.port), //nolint:gosec // a port
		MaxDurationS: maxS, AllocatedAt: timestamppb.New(at), Players: []*natsapi.Player{{PlayerId: "p1", Seat: "seat"}}}
}

func (r *agentRig) until(what string, cond func(*natsapi.Game) bool) {
	r.t.Helper()
	deadline := time.Now().Add(wait)
	for !cond(r.slot().State()) {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s: never (state %v)", what, r.slot().State())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// event waits for the next event of matchID.
func (r *agentRig) event(matchID string) *natsapi.MatchEvent {
	r.t.Helper()
	for {
		select {
		case e := <-r.events:
			if e.GetMatchId() == matchID {
				return e
			}
		case <-time.After(wait):
			r.t.Fatalf("no event for %s", matchID)
			return nil
		}
	}
}

// quiet fails if matchID has an event within d.
func (r *agentRig) quiet(matchID string, d time.Duration) {
	r.t.Helper()
	deadline := time.After(d)
	for {
		select {
		case e := <-r.events:
			if e.GetMatchId() == matchID {
				r.t.Fatalf("unexpected event %v", e)
			}
		case <-deadline:
			return
		}
	}
}

// fakeGame drives the agent API by hand, call by call, as a level 1 game does.
type fakeGame struct {
	t *testing.T
	c *agentapi.ClientWithResponses
}

func (r *agentRig) fakeGame() *fakeGame {
	c, err := agentapi.NewClientWithResponses(r.url + "/v1")
	if err != nil {
		r.t.Fatal(err)
	}
	return &fakeGame{t: r.t, c: c}
}

func (g *fakeGame) hello() {
	g.t.Helper()
	if r, err := g.c.HelloWithResponse(context.Background(), agentapi.Hello{Contract: testkit.Contract, Level: 1}); err != nil || r.JSON200 == nil {
		g.t.Fatalf("hello: %v %v", r, err)
	}
}

func (g *fakeGame) ready(matchID string) {
	g.t.Helper()
	body := agentapi.Ready{}
	if matchID != "" {
		body.MatchId = &matchID
	}
	if r, err := g.c.ReadyWithResponse(context.Background(), body); err != nil || r.StatusCode() != http.StatusNoContent {
		g.t.Fatalf("ready %q: %v %v", matchID, r, err)
	}
}

func (g *fakeGame) take() agentapi.MatchContext {
	g.t.Helper()
	w := 1
	r, err := g.c.GetAllocationWithResponse(context.Background(), &agentapi.GetAllocationParams{Wait: &w})
	if err != nil || r.JSON200 == nil {
		g.t.Fatalf("allocation: %v %v", r, err)
	}
	return *r.JSON200
}

func (g *fakeGame) beat(matchIDs ...string) agentapi.HeartbeatReply {
	g.t.Helper()
	var loads []agentapi.MatchLoad
	for _, id := range matchIDs {
		loads = append(loads, agentapi.MatchLoad{MatchId: id, Players: 1})
	}
	r, err := g.c.HeartbeatWithResponse(context.Background(), testkit.Beat(loads...))
	if err != nil || r.JSON200 == nil {
		g.t.Fatalf("heartbeat: %v %v", r, err)
	}
	return *r.JSON200
}

func (g *fakeGame) ended(matchID string) agentapi.MatchEndedReplyNext {
	g.t.Helper()
	d := 3
	res := map[string]any{"winner": "p1"}
	r, err := g.c.MatchEndedWithResponse(context.Background(), agentapi.MatchEnded{MatchId: matchID, Reason: "completed", DurationS: &d, Results: &res})
	if err != nil || r.JSON200 == nil {
		g.t.Fatalf("match/ended: %v %v", r, err)
	}
	return r.JSON200.Next
}

// running starts the rig and a fake game holding matchID, confirmed; allocatedAt is the match's start.
func running(t *testing.T, matchID string, allocatedAt time.Time) (*agentRig, *fakeGame, agentapi.MatchContext) {
	t.Helper()
	r := newAgentRig(t)
	r.start()
	r.apply()
	g := r.fakeGame()
	g.hello()
	g.ready("")
	if _, reason := r.slot().Allocate(r.match(matchID, 600, allocatedAt)); reason != "" {
		t.Fatalf("allocate: %s", reason)
	}
	c := g.take()
	g.beat(matchID) // before the confirmation: the watchdog counts from allocatedAt
	g.ready(matchID)
	if e := r.event(matchID); e.GetConfirmed() == nil {
		t.Fatalf("%v, want confirmed", e)
	}
	g.beat(matchID)
	return r, g, c
}

// beating sends a heartbeat listing matchIDs every beatEvery until the returned stop is called.
func (r *agentRig) beating(g *fakeGame, matchIDs ...string) (stop func()) {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(r.beatEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				var loads []agentapi.MatchLoad
				for _, id := range matchIDs {
					loads = append(loads, agentapi.MatchLoad{MatchId: id, Players: 1})
				}
				_, _ = g.c.HeartbeatWithResponse(context.Background(), testkit.Beat(loads...))
			}
		}
	}()
	return func() { close(done); <-finished }
}

func held(g *natsapi.Game, matchID string) bool {
	for _, m := range g.GetMatches() {
		if m.GetMatchId() == matchID {
			return m.GetConfirmed()
		}
	}
	return false
}

// TestReadoptMatches (arena plan P2.3 T30, D29; contract 1.1): an agent that restarts during a match holds it again
// from its first state, before any call from the game and before fleet's config, and keeps it when the game's first
// heartbeat lists it; a match the game dropped meanwhile is reported ended; a game that restarted too, or went
// silent, ends its matches as without a restart; and the state file survives a torn write, an older or newer format,
// clock jumps and an unwritable volume.
func TestReadoptMatches(t *testing.T) {
	t.Run("held", func(t *testing.T) {
		r, g, c := running(t, "m1", time.Now())
		r.crash()
		s := r.start()
		st := s.State()
		if !held(st, "m1") || st.GetReady() || st.GetConfigVersion() != "" || st.GetLevel() != 1 {
			t.Fatalf("state after the restart %v: want m1 held, confirmed, not Ready before fleet's config", st)
		}
		g.beat("m1")
		r.apply()
		stop := r.beating(g, "m1")
		r.quiet("m1", 3*r.watchdog/2) // no end, no watchdog
		stop()
		if !held(s.State(), "m1") {
			t.Fatalf("m1 dropped although the game lists it: %v", s.State())
		}
		if next := g.ended("m1"); next != agentapi.Reset {
			t.Errorf("next %s", next)
		}
		e := r.event("m1")
		if e.GetEnded().GetReason() != "completed" || len(e.GetEnded().GetResultsJson()) == 0 {
			t.Fatalf("%v, want the game's own end with its results", e)
		}
		if _, reason := s.Allocate(r.match("m2", 600, time.Now())); reason != "" {
			t.Fatalf("m2: %s", reason)
		}
		if c2 := g.take(); c2.Seq <= c.Seq {
			t.Errorf("seq %d after the restart, want more than %d", c2.Seq, c.Seq)
		}
	})
	t.Run("dropped", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		r.crash()
		s := r.start()
		g.beat() // the game no longer holds it
		e := r.event("m1")
		if e.GetEnded().GetReason() != AgentRestarted {
			t.Fatalf("%v, want ended %s", e, AgentRestarted)
		}
		if len(s.State().GetMatches()) != 0 {
			t.Errorf("matches %v", s.State().GetMatches())
		}
	})
	t.Run("ended-while-down", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		r.crash()
		r.start()
		g.ended("m1") // the game's retried match/ended reaches the agent before its next heartbeat
		e := r.event("m1")
		if e.GetEnded().GetReason() != "completed" {
			t.Fatalf("%v, want the game's end", e)
		}
		g.beat()
		r.quiet("m1", 200*time.Millisecond)
	})
	t.Run("game-restarted", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		r.crash()
		r.start()
		g.hello() // a new game process
		if e := r.event("m1"); e.GetEnded().GetReason() != "game_restarted" {
			t.Fatalf("%v, want ended game_restarted", e)
		}
	})
	t.Run("silent", func(t *testing.T) {
		r, _, _ := running(t, "m1", time.Now().Add(-time.Hour)) // started long before: the watchdog counts from the restart
		r.crash()
		r.start()
		r.quiet("m1", r.watchdog/2)
		if e := r.event("m1"); e.GetWatchdog() == nil {
			t.Fatalf("%v, want the watchdog", e)
		}
		if e := r.event("m1"); e.GetEnded().GetReason() != "watchdog" {
			t.Fatalf("%v, want ended by the watchdog", e)
		}
	})
	t.Run("clock-jump", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		r.crash()
		r.now = func() time.Time { return time.Now().Add(3 * time.Hour) }
		s := r.start()
		g.beat("m1")
		r.quiet("m1", r.watchdog/2)
		g.beat("m1")
		if !held(s.State(), "m1") {
			t.Fatalf("m1 dropped after a clock jump: %v", s.State())
		}
		r.crash()
		r.now = func() time.Time { return time.Now().Add(-3 * time.Hour) } // the saved times are now in the future
		s = r.start()
		g.beat("m1")
		if !held(s.State(), "m1") {
			t.Fatalf("m1 dropped after a clock jump back: %v", s.State())
		}
	})
	t.Run("pending", func(t *testing.T) {
		r := newAgentRig(t)
		r.start()
		r.apply()
		g := r.fakeGame()
		g.hello()
		g.ready("")
		c, reason := r.slot().Allocate(r.match("m1", 600, time.Now()))
		if reason != "" {
			t.Fatal(reason)
		}
		r.crash() // before the game took it
		r.start()
		g.beat() // it cannot list a match it never got
		if got := g.take(); got.MatchId != "m1" || got.Seq != c.Seq {
			t.Fatalf("long-poll after the restart: %+v, want m1 with seq %d", got, c.Seq)
		}
		g.ready("m1")
		if e := r.event("m1"); e.GetConfirmed() == nil {
			t.Fatalf("%v, want confirmed", e)
		}
	})
	// A drain is fleet's to say again after a restart (arena plan P2.2 Q17, the owner's answer, 2026-12-20): the
	// agent keeps the match, takes no new one until fleet's config arrives, and drains only when fleet says so. A file
	// an older agent wrote with the drain in it is read, and its drain ignored.
	t.Run("drain-not-restored", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		if err := r.slot().SetDrain(true); err != nil {
			t.Fatal(err)
		}
		r.crash()
		path := filepath.Join(r.state, stateFile)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		raw["game"].(map[string]any)["drain"] = true // as an older agent wrote it
		if b, err = json.Marshal(raw); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		s := r.start()
		if reply := g.beat("m1"); reply.Drain {
			t.Error("the drain was restored: fleet's word decides after a restart")
		}
		if _, err := os.Stat(filepath.Join(r.dir, ".arena", drainFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the old drain flag is still in the game's volume: %v", err)
		}
		st := s.State()
		if st.GetReady() || st.GetDraining() || len(st.GetMatches()) != 1 {
			t.Errorf("state %v before fleet's config, want m1 held, not ready, not draining", st)
		}
		if _, reason := s.Allocate(r.match("m2", 600, time.Now())); reason != NoConfig {
			t.Errorf("a match before fleet's config: %q, want %s", reason, NoConfig)
		}
		r.apply()
		if err := s.SetDrain(true); err != nil { // fleet drains it again
			t.Fatal(err)
		}
		if reply := g.beat("m1"); !reply.Drain || !s.State().GetDraining() {
			t.Errorf("fleet's drain after the restart not in force: %v", s.State())
		}
	})
	t.Run("level0", func(t *testing.T) {
		r := newAgentRig(t)
		r.start()
		r.apply()
		gameCtx, stopGame := context.WithCancel(context.Background())
		defer stopGame()
		game, err := mockgame.New(mockgame.Config{Level: 0, Ports: []int{r.port}, Host: "127.0.0.1", DataDir: r.dir,
			AgentURL: r.url, MatchDuration: time.Hour, Poll: 50 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = game.Run(gameCtx) }()
		r.until("level 0 ready", func(g *natsapi.Game) bool { return g.GetReady() })
		if _, reason := r.slot().Allocate(r.match("m1", 600, time.Now())); reason != "" {
			t.Fatal(reason)
		}
		if e := r.event("m1"); e.GetConfirmed() == nil {
			t.Fatalf("%v, want confirmed", e)
		}
		if err := r.slot().SetDrain(true); err != nil { // fleet drains it; its drain is not kept (P2.2 Q17)
			t.Fatal(err)
		}
		r.crash()
		s := r.start()
		if !held(s.State(), "m1") {
			t.Fatalf("state %v, want m1 held", s.State())
		}
		r.apply() // fleet's config, without a drain until fleet says so again
		if st := s.State(); st.GetReady() || st.GetDraining() {
			t.Errorf("state %v, want not ready while its level 0 match is held, and not draining", st)
		}
		if _, reason := s.Allocate(r.match("m2", 600, time.Now())); reason == "" {
			t.Error("a level 0 game holding a match took another")
		}
		r.quiet("m1", 300*time.Millisecond) // no heartbeat needed at level 0
		if err := os.WriteFile(filepath.Join(r.dir, ".arena", "ended"), []byte(`{"winner":"p1"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if e := r.event("m1"); e.GetEnded().GetReason() != "ended_file" {
			t.Fatalf("%v, want ended by its file", e)
		}
	})
	t.Run("torn-write", func(t *testing.T) {
		r, _, _ := running(t, "m1", time.Now())
		r.crash()
		path := filepath.Join(r.state, stateFile)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// A crash during a write leaves the .tmp half written: the file itself is whole.
		if err := os.WriteFile(path+".tmp", b[:len(b)/2], 0o600); err != nil {
			t.Fatal(err)
		}
		if s := r.start(); !held(s.State(), "m1") {
			t.Fatalf("state %v, want m1 held", s.State())
		}
		if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
			t.Errorf("the half-written file stays: %v", err)
		}
		r.crash()
		// A file torn some other way is ignored: the agent starts as without one.
		if err := os.WriteFile(path, b[:len(b)/2], 0o600); err != nil {
			t.Fatal(err)
		}
		if s := r.start(); len(s.State().GetMatches()) != 0 {
			t.Fatalf("matches %v from a torn file", s.State().GetMatches())
		}
	})
	t.Run("formats", func(t *testing.T) {
		r, _, _ := running(t, "m1", time.Now())
		r.crash()
		path := filepath.Join(r.state, stateFile)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var st map[string]any
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(map[string]any){
			"newer format": func(m map[string]any) { m["format"] = stateFormat + 1 },
			"no format":    func(m map[string]any) { delete(m, "format") },
			"other slot":   func(m map[string]any) { m["slotId"] = "s2" },
		} {
			c := map[string]any{}
			for k, v := range st {
				c[k] = v
			}
			change(c)
			b, _ := json.Marshal(c)
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			if s := r.start(); len(s.State().GetMatches()) != 0 {
				t.Errorf("%s: matches %v", name, s.State().GetMatches())
			}
			r.crash()
		}
		// No file at all, as an agent before 1.1 leaves: nothing to take back.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if s := r.start(); len(s.State().GetMatches()) != 0 {
			t.Errorf("matches %v without a file", s.State().GetMatches())
		}
	})
	t.Run("unwritable", func(t *testing.T) {
		r, g, _ := running(t, "m1", time.Now())
		// The volume stops taking writes: the next save fails, and the stale file goes rather than stay behind.
		tmp := filepath.Join(r.state, stateFile+".tmp")
		if err := os.MkdirAll(filepath.Join(tmp, "x"), 0o700); err != nil { // a folder in the way, which stays
			t.Fatal(err)
		}
		g.ended("m1")
		r.event("m1")
		if _, reason := r.slot().Allocate(r.match("m2", 600, time.Now())); reason != "" {
			t.Fatalf("a match refused for the volume: %s", reason)
		}
		if _, err := os.Stat(filepath.Join(r.state, stateFile)); !os.IsNotExist(err) {
			t.Fatalf("the stale state file stays: %v", err)
		}
		r.crash()
		if err := os.RemoveAll(tmp); err != nil {
			t.Fatal(err)
		}
		if s := r.start(); len(s.State().GetMatches()) != 0 {
			t.Errorf("matches %v from a stale state", s.State().GetMatches())
		}
		// No state folder at all: the agent runs on, keeping nothing.
		r.crash()
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r.state = filepath.Join(file, "state")
		r.start()
		r.apply()
		g.hello()
		g.ready("")
		if _, reason := r.slot().Allocate(r.match("m3", 600, time.Now())); reason != "" {
			t.Fatalf("a match refused without a state folder: %s", reason)
		}
	})
}
