package gameapi

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// emptyAfter is the slot config's empty_ends_after in these tests.
const emptyAfter = 300 * time.Millisecond

// host is a level 1 game that goes on by itself: hello once, then heartbeats with what players says of its matches.
type host struct {
	r  *rig
	mu sync.Mutex
	// players is what its heartbeats list.
	players map[string]int
}

func (r *rig) post(path string, body any) (int, []byte) {
	r.t.Helper()
	b, _ := json.Marshal(body)
	res, err := http.Post(r.url+path, "application/json", bytes.NewReader(b)) //nolint:noctx // a test
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

func newHost(t *testing.T, after time.Duration) *host {
	t.Helper()
	r := newRig(t, false)
	if err := r.s.Apply(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, GameUid: uint32(os.Getuid()), //nolint:gosec // a uid
		GameGid: uint32(os.Getgid()), EmptyEndsAfter: durationpb.New(after)}); err != nil { //nolint:gosec // a gid
		t.Fatal(err)
	}
	h := &host{r: r, players: map[string]int{}}
	r.post("/v1/hello", map[string]any{"contract": "1.4", "level": 1})
	r.post("/v1/ready", map[string]any{})
	done, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			h.beat()
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return h
}

func (h *host) beat() {
	h.mu.Lock()
	ps := maps.Clone(h.players)
	h.mu.Unlock()
	ms := []map[string]any{}
	total := 0
	for id, n := range ps {
		ms = append(ms, map[string]any{"matchId": id, "players": n})
		total += n
	}
	b, _ := json.Marshal(map[string]any{"players": total, "maxPlayers": 10, "matches": ms})
	if res, err := http.Post(h.r.url+"/v1/heartbeat", "application/json", bytes.NewReader(b)); err == nil { //nolint:noctx // a test
		_ = res.Body.Close()
	}
}

func (h *host) lists(id string, players int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if players < 0 {
		delete(h.players, id)
		return
	}
	h.players[id] = players
}

// plays has the game hold a confirmed match with so many players counted.
func (h *host) plays(id string, players int) {
	h.r.t.Helper()
	h.r.allocate(h.r.match(id, 60))
	h.lists(id, players)
	h.r.post("/v1/ready", map[string]any{"matchId": id})
	if e := h.r.event(id); e.GetConfirmed() == nil {
		h.r.t.Fatalf("%v, want confirmed", e)
	}
	for end := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) { // until a heartbeat has said so
		if ms := h.r.s.State().GetMatches(); len(ms) == 1 && int(ms[0].GetPlayers()) == players {
			return
		}
		if time.Now().After(end) {
			h.r.t.Fatalf("%s never announced with %d players", id, players)
		}
	}
}

// quiet fails when the match gets an event within twice the time that would end it.
func (h *host) quiet(id, why string) {
	h.r.t.Helper()
	h.r.quiet2(id, 3*emptyAfter, why)
}

func (r *rig) quiet2(id string, d time.Duration, why string) {
	r.t.Helper()
	select {
	case e := <-r.events:
		r.t.Fatalf("%s: %v", why, e)
	case <-time.After(d):
	}
	if ms := r.s.State().GetMatches(); len(ms) != 1 || ms[0].GetMatchId() != id {
		r.t.Fatalf("%s: holds %v", why, ms)
	}
}

func (h *host) emptied(id string) {
	h.r.t.Helper()
	if e := h.r.event(id); e.GetEnded().GetReason() != Empty || e.GetEnded().GetNext() != string(agentapi.Reset) {
		h.r.t.Fatalf("%v, want ended as empty", e)
	}
}

// TestEmptyMatch (arena plan P2.8 container lending T35, D19, D20): a match nobody is in is ended after the slot config's
// time, and only then: never with a player, never one whose game has not shown that it can tell, never at 0.
func TestEmptyMatch(t *testing.T) {
	t.Run("ended-after-the-time", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, emptyAfter)
		h.plays("m1", 1)
		h.quiet("m1", "with a player in it")
		h.lists("m1", 0)
		start := time.Now()
		h.emptied("m1")
		if d := time.Since(start); d < emptyAfter {
			t.Errorf("ended after %s", d)
		}
		// Its port is its own until the game lets go of it; the game hears of the end from the match's seats.
		if res, err := http.Get(h.r.url + "/v1/match/seats?matchId=m1"); err != nil || res.StatusCode != http.StatusNotFound { //nolint:noctx,bodyclose // a test
			t.Errorf("the ended match's seats: %v %v", res, err)
		}
		if _, reason := h.r.s.Allocate(h.r.match("m2", 60)); reason != PortBusy && reason != NotReady {
			t.Errorf("a match on the port of one the game still plays: %q", reason)
		}
		h.lists("m1", -1)
		h.plays("m2", 0) // the game has counted players before: an empty next match is judged
		h.emptied("m2")
	})
	t.Run("a-checked-seat", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, emptyAfter)
		h.plays("m1", 0)
		if code, b := h.r.post("/v1/players/joined", map[string]any{"matchId": "m1", "playerId": "p1", "seat": h.r.seat("m1", "p1")}); code != http.StatusOK || !bytes.Contains(b, []byte("true")) {
			t.Fatalf("the seat: %d %s", code, b)
		}
		h.quiet("m1", "with a player whose seat was checked, in a game that counts none")
		if n := h.r.s.State().GetMatches()[0].GetSeated(); n != 1 {
			t.Errorf("announces %d seated, want 1", n)
		}
		h.r.post("/v1/players/left", map[string]any{"matchId": "m1", "playerId": "p1"})
		if e := h.r.event("m1"); e.GetLeft().GetPlayerId() != "p1" {
			t.Fatalf("%v, want p1 left", e)
		}
		h.emptied("m1")
	})
	t.Run("never-counted", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, emptyAfter)
		h.plays("m1", 0)
		h.quiet("m1", "in a game that has counted nobody and checked no seat")
	})
	t.Run("off", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, 0)
		h.plays("m1", 1)
		h.lists("m1", 0)
		h.quiet("m1", "with no time set")
	})
	t.Run("goes-on", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, emptyAfter)
		h.plays("m1", 1)
		h.lists("m1", 0)
		h.emptied("m1")
		for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(h.r.dir, ".arena", "restart")); err == nil && string(b) == "now" {
				break
			}
			if time.Now().After(end) {
				t.Fatal("a game that goes on with a match that is over was not asked to restart")
			}
		}
	})
}
