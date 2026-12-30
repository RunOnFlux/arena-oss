package gameapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// endRig is a game held by hand on a slot of five matches, whose heartbeats list what it plays.
type endRig struct {
	*agentRig
	g    *fakeGame
	port int // its control API's
	mu   sync.Mutex
	// plays are the matches its heartbeats list.
	plays []string
	// restarts are the times the launcher was asked to start the game again since.
	restarts []time.Time
}

// newEndRig starts a slot whose game has so long to end a match, and says hello at level with caps.
func newEndRig(t *testing.T, within time.Duration, level, controlPort int, caps ...string) *endRig {
	t.Helper()
	r := &endRig{agentRig: newAgentRig(t), port: controlPort}
	r.fivePorts()
	r.begin(within)
	r.g = r.fakeGame()
	r.hello(level, caps...)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			r.mu.Lock()
			loads := []agentapi.MatchLoad{}
			for _, id := range r.plays {
				loads = append(loads, agentapi.MatchLoad{MatchId: id, Players: 1})
			}
			r.mu.Unlock()
			_, _ = r.g.c.HeartbeatWithResponse(context.Background(), testkit.Beat(loads...))
			select {
			case <-stop:
				return
			case <-time.After(r.beatEvery / 2):
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return r
}

// begin starts the agent, as after a crash, with its config.
func (r *endRig) begin(within time.Duration) {
	r.t.Helper()
	s := r.start()
	s.mu.Lock()
	s.cfg.Restart = func(since time.Time) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.restarts = append(r.restarts, since)
	}
	s.mu.Unlock()
	if err := s.Apply(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, MatchesPerServer: 5,
		Settings: &natsapi.AgentSettings{EndWithin: durationpb.New(within)},
		GameUid:  uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_FILE}); err != nil { //nolint:gosec // uid and gid
		r.t.Fatal(err)
	}
	if err := s.WriteSecrets("5ec4e7", nil, nil); err != nil {
		r.t.Fatal(err)
	}
}

func (r *endRig) hello(level int, caps ...string) {
	r.t.Helper()
	h := agentapi.Hello{Contract: testkit.Contract, Level: level, Capabilities: &caps}
	if r.port != 0 {
		h.ControlPort = &r.port
	}
	if a, err := r.g.c.HelloWithResponse(context.Background(), h); err != nil || a.JSON200 == nil {
		r.t.Fatalf("hello: %v %v", a, err)
	}
	r.g.ready("")
}

// holds has the game play the matches, one a port.
func (r *endRig) holds(ids ...string) {
	r.t.Helper()
	for i, id := range ids {
		if why := r.on(id, i); why != "" {
			r.t.Fatalf("%s refused: %s", id, why)
		}
		r.g.take()
		r.lists(append(r.listed(), id)...)
		r.g.ready(id)
		if e := r.event(id); e.GetConfirmed() == nil {
			r.t.Fatalf("%v, want confirmed", e)
		}
	}
}

func (r *endRig) lists(ids ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.plays = ids
}

func (r *endRig) listed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.plays)
}

func (r *endRig) launched() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.restarts)
}

// asked ends a match from outside, and wants the answer why.
func (r *endRig) asked(id, why string) {
	r.t.Helper()
	if got := r.slot().EndMatch(id); got != why {
		r.t.Fatalf("the end of %s: %q, want %q", id, got, why)
	}
}

func (r *endRig) over(id string) {
	r.t.Helper()
	if e := r.event(id); e.GetEnded().GetReason() != EndedByRequest {
		r.t.Fatalf("%v, want %s ended on request", e, id)
	}
}

func (r *endRig) seats(id string, after int) (int, *agentapi.MatchSeats) {
	r.t.Helper()
	a, err := r.g.c.GetSeatsWithResponse(r.t.Context(), &agentapi.GetSeatsParams{MatchId: id, After: &after})
	if err != nil {
		r.t.Fatal(err)
	}
	return a.StatusCode(), a.JSON200
}

func (r *endRig) announces(want natsapi.Game_Ends) {
	r.t.Helper()
	if got := r.slot().State().GetEnds(); got != want {
		r.t.Errorf("announces %v, want %v", got, want)
	}
}

func (r *endRig) restartFile() bool {
	b, err := os.ReadFile(filepath.Join(r.dir, ".arena", "restart"))
	return err == nil && string(b) == "now"
}

// rooms is a control API with one room a match, which ends them when asked and calls ended with each.
func rooms(t *testing.T, ended func(room, reason string) int, matches ...string) (port int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer 5ec4e7" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Method == http.MethodGet && req.URL.Path == "/v1/rooms" {
			out := []map[string]any{}
			for _, m := range matches {
				out = append(out, map[string]any{"roomId": "room-" + m, "matchId": m, "state": "running"})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		w.WriteHeader(ended(strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/v1/rooms/"), "/end"), body.Reason))
	}))
	t.Cleanup(srv.Close)
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ = strconv.Atoi(p)
	return port
}

// TestEndMatch (arena plan P2.3 T07, D8, D58; contract 1.7): one match of a game ends from outside, as its game can, and the
// others play on.
func TestEndMatch(t *testing.T) {
	const quick, long = 300 * time.Millisecond, time.Minute // long: the agent never ends the match itself

	t.Run("notice", func(t *testing.T) {
		t.Parallel()
		r := newEndRig(t, long, 1, 0, testkit.MatchEnd)
		r.announces(natsapi.Game_ENDS_ONE)
		r.holds("m1", "m2")
		seat := func(p string) []*natsapi.Player { return []*natsapi.Player{{PlayerId: p, Seat: "seat"}} }
		if why := r.slot().AddSeats("m1", seat("p3"), false); why != "" {
			t.Fatal(why)
		}
		r.asked("m9", NoMatch)
		r.asked("", BadRequest)
		r.asked("m1", "")
		_, first := r.seats("m1", 0)
		r.asked("m1", "") // the same request again
		code, got := r.seats("m1", 0)
		if code != http.StatusOK || got.Next != 2 || len(got.Seats) != 1 || got.End == nil || got.End.Reason != EndedByRequest || !got.End.At.Equal(first.End.At) {
			t.Fatalf("m1's seats: %d %+v, want p3's and the end", code, got)
		}
		if code, got := r.seats("m1", 1); code != http.StatusOK || got.Next != 2 || len(got.Seats) != 0 || got.End == nil {
			t.Errorf("after the seat: %d %+v", code, got)
		}
		if code, _ := r.seats("m1", 2); code != http.StatusNoContent {
			t.Errorf("after the end: %d", code)
		}
		r.slot().Kick("m1", "p1", "") // a notice after the end
		if _, got := r.seats("m1", 1); got == nil || got.Next != 3 || len(got.Seats) != 1 || got.End == nil {
			t.Errorf("the end and a kick after it: %+v", got)
		}
		if _, got := r.seats("m1", 2); got == nil || got.Next != 3 || len(got.Seats) != 1 || got.Seats[0].Kicked == nil || got.End != nil {
			t.Errorf("after the end, a kick alone: %+v", got)
		}
		if code, _ := r.seats("m2", 0); code != http.StatusNoContent {
			t.Errorf("m2's seats: %d, want nothing new", code)
		}
		if why := r.slot().AddSeats("m1", seat("p4"), false); why != NoMatch {
			t.Errorf("a seat in a match that ends: %q", why)
		}
		r.lists("m2")
		r.g.ended("m1") // with a reason of its own, which stays
		if e := r.event("m1"); e.GetEnded().GetReason() != "completed" || len(e.GetEnded().GetResultsJson()) == 0 {
			t.Errorf("%v, want the game's own end", e)
		}
		r.asked("m1", NoMatch) // it was over first
		if g := r.slot().State(); !held(g, "m2") || !g.GetReady() || r.restartFile() {
			t.Errorf("m2's server after m1's end: %v", g)
		}
	})

	t.Run("mock-game", func(t *testing.T) { // the whole way, through the test kit's game
		t.Parallel()
		r := newRig(t, true)
		r.gameFor(1, mockgame.Misbehaviour{}, wait)
		r.allocate(r.match("m1", 60))
		r.event("m1") // confirmed
		if why := r.s.EndMatch("m1"); why != "" {
			t.Fatal(why)
		}
		if e := r.event("m1"); e.GetEnded().GetReason() != EndedByRequest || len(e.GetEnded().GetResultsJson()) == 0 {
			t.Errorf("%v, want ended on request with results", e)
		}
		r.allocate(r.match("m2", 60)) // the same process takes the next
	})

	t.Run("rooms", func(t *testing.T) {
		t.Parallel()
		type call struct{ room, reason string }
		calls := make(chan call, 9)
		var tries int
		port := rooms(t, func(room, reason string) int {
			calls <- call{room, reason}
			if tries++; tries == 1 { // the agent asks again
				return http.StatusServiceUnavailable
			}
			return http.StatusAccepted
		}, "m1", "m2")
		r := newEndRig(t, long, 2, port, testkit.Capabilities(2)...)
		r.announces(natsapi.Game_ENDS_ONE)
		r.holds("m1", "m2")
		r.asked("m1", "")
		r.asked("m1", "")
		for range 2 {
			if c := <-calls; c != (call{"room-m1", EndedByRequest}) {
				t.Fatalf("the control API was called for %+v", c)
			}
		}
		if code, _ := r.seats("m1", 0); code != http.StatusNoContent {
			t.Errorf("a game without match.end finds its end among the seats: %d", code)
		}
		select {
		case c := <-calls:
			t.Errorf("called again after it accepted: %+v", c)
		case <-time.After(quick):
		}
		r.lists("m2")
		r.g.ended("m1")
		r.event("m1")
		if g := r.slot().State(); !held(g, "m2") {
			t.Errorf("m2 after m1's end: %v", g)
		}
	})

	t.Run("level-1-alone", func(t *testing.T) { // an image: asked to restart, its next process ends the match
		t.Parallel()
		r := newEndRig(t, long, 1, 0)
		r.announces(natsapi.Game_ENDS_RESTART)
		r.holds("m1")
		r.asked("m1", "")
		if why := r.on("m2", 1); why != NotReady {
			t.Errorf("a match on a game about to restart: %q", why)
		}
		if !r.restartFile() || !r.g.beat("m1").Restart {
			t.Error("the game was not asked to restart")
		}
		if code, _ := r.seats("m1", 0); code != http.StatusNoContent {
			t.Errorf("a game without match.end finds its end among the seats: %d", code)
		}
		r.lists()
		r.hello(1)
		r.over("m1")
		if why := r.on("m2", 1); why != "" {
			t.Errorf("the next match: %q", why)
		}
	})

	t.Run("level-1-not-alone", func(t *testing.T) {
		t.Parallel()
		r := newEndRig(t, quick, 1, 0)
		r.holds("m1", "m2")
		r.asked("m1", NotAlone)
		time.Sleep(2 * quick)
		if g := r.slot().State(); !held(g, "m1") || !held(g, "m2") || !g.GetReady() || r.restartFile() {
			t.Errorf("after a refused end: %v", g)
		}
	})

	t.Run("runtime", func(t *testing.T) { // the launcher stops the process, whose exit ends the match
		t.Parallel()
		r := newEndRig(t, long, 1, 0)
		r.slot().mu.Lock()
		r.slot().tenancy = true
		r.slot().mu.Unlock()
		r.holds("m1")
		before := time.Now()
		r.asked("m1", "")
		if at := r.launched(); len(at) == 0 || at[0].Before(before) {
			t.Fatalf("the launcher was asked %v", at)
		}
		r.slot().ProcessExited(before) // an exit of before the request is not the one
		r.quiet("m1", quick)
		r.lists()
		r.slot().ProcessExited(time.Now())
		r.over("m1")
		if g := r.slot().State(); g.GetReady() {
			t.Errorf("Ready before its next process: %v", g)
		}
	})

	t.Run("level-0", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, true)
		exit := r.gameFor(0, mockgame.Misbehaviour{}, wait)
		r.allocate(r.match("m1", 60))
		r.event("m1") // confirmed
		if got := r.s.State().GetEnds(); got != natsapi.Game_ENDS_RESTART {
			t.Errorf("announces %v", got)
		}
		if why := r.s.EndMatch("m1"); why != "" {
			t.Fatal(why)
		}
		if e := r.event("m1"); e.GetEnded().GetReason() != EndedByRequest {
			t.Errorf("%v, want ended on request", e)
		}
		select {
		case <-exit:
		case <-time.After(wait):
			t.Fatal("the level 0 game did not exit")
		}
	})

	t.Run("not-started", func(t *testing.T) {
		t.Parallel()
		r := newEndRig(t, long, 1, 0, testkit.MatchEnd)
		if why := r.on("m1", 0); why != "" {
			t.Fatal(why)
		}
		r.asked("m1", NotStarted)
	})

	t.Run("plays-on", func(t *testing.T) { // the game took the request and does not end the match: the agent does
		t.Parallel()
		r := newEndRig(t, quick, 1, 0, testkit.MatchEnd)
		r.holds("m1", "m2")
		began := time.Now()
		r.asked("m1", "")
		r.over("m1")
		if d := time.Since(began); d < quick {
			t.Errorf("ended after %s, before its time", d)
		}
		if g := r.slot().State(); !held(g, "m2") || g.GetReady() || r.restartFile() {
			t.Errorf("m2 plays on, and no other comes while the game plays m1: %v", g)
		}
		if why := r.on("m3", 2); why != NotReady {
			t.Errorf("a match on a game that plays one that is over: %q", why)
		}
		r.lists("m2")
		r.until("Ready once the game lets go of m1", func(g *natsapi.Game) bool { return g.GetReady() })
		if why := r.on("m3", 2); why != "" {
			t.Errorf("the next match: %q", why)
		}
	})

	t.Run("never-stops", func(t *testing.T) { // a game that goes on with it is started again once it holds no other
		t.Parallel()
		r := newEndRig(t, quick, 1, 0, testkit.MatchEnd)
		r.holds("m1", "m2")
		r.asked("m1", "")
		r.over("m1")
		time.Sleep(r.watchdog + quick)
		if r.restartFile() {
			t.Fatal("asked to restart while m2 plays")
		}
		r.g.ended("m2")
		for end := time.Now().Add(wait); !r.restartFile(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("a game that goes on with a match that is over was not asked to restart")
			}
		}
	})

	t.Run("agent-restart", func(t *testing.T) { // the request is kept, and its time starts again
		t.Parallel()
		r := newEndRig(t, long, 1, 0, testkit.MatchEnd)
		r.holds("m1", "m2")
		r.asked("m1", "")
		_, first := r.seats("m1", 0)
		r.crash()
		r.begin(2 * quick)
		if _, got := r.seats("m1", 0); got == nil || got.End == nil || !got.End.At.Equal(first.End.At) {
			t.Errorf("m1's seats after the restart: %+v", got)
		}
		r.announces(natsapi.Game_ENDS_ONE)
		r.over("m1")
		if g := r.slot().State(); !held(g, "m2") {
			t.Errorf("m2 after the restart: %v", g)
		}
	})
}
