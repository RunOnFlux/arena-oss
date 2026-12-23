package slot_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
)

// room is one match of the per-match game.
type room struct {
	g *game
	m *slot.Match

	mu    sync.Mutex
	seats []string
}

func (r *room) Ended(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.g.MatchEnded(r.m, reason)
}

func (r *room) SeatGiven(p agentapi.Player, _ bool) {
	if p.PlayerId == "bomb" {
		panic("a seat it can't take")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seats = append(r.seats, p.PlayerId)
}

func (r *room) Ending(time.Duration) { r.g.MatchEnding(r.m, 0) }

// lines is a log read while it is written.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *lines) has(all ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(strings.Split(l.b.String(), "\n"), func(line string) bool {
		return !slices.ContainsFunc(all, func(s string) bool { return !strings.Contains(line, s) })
	})
}

func newPerMatchRig(t *testing.T, edit func(*slot.Options), start func(*room)) (*rig, *lines) {
	log := &lines{}
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) {
		o.Log = slog.New(slog.NewTextHandler(log, nil))
		if edit != nil {
			edit(o)
		}
	}, func(o slot.Options, g *game) *slot.Slot {
		return slot.NewPerMatch(o, func(m *slot.Match) slot.MatchHandler {
			g.MatchStarted(m)
			x := &room{g: g, m: m}
			if start != nil {
				start(x)
			}
			return x
		})
	})
	r.up()
	return r, log
}

// TestPerMatch (arena plan P2.11 T05, D6, Q6): a game made with NewPerMatch holds five matches at once, each its own
// value; one that ends or panics leaves the others playing.
func TestPerMatch(t *testing.T) {
	t.Parallel()
	t.Run("five", func(t *testing.T) {
		t.Parallel()
		r, log := newPerMatchRig(t, nil, nil)
		var ms []*slot.Match
		for i := range 5 {
			id := fmt.Sprintf("m%d", i)
			ms = append(ms, r.match(id, time.Minute))
			if err := r.join(id, "p"+id); err != nil {
				t.Fatal(err)
			}
		}
		if h := r.agent.Observed().Hellos[0].Body; h.Matches == nil || *h.Matches != 5 {
			t.Errorf("hello said %v matches", h.Matches)
		}
		for i, m := range ms {
			if h := m.Handler().(*room); h.m != m {
				t.Errorf("m%d has another match's value", i)
			}
		}
		if err := r.agent.AddSeats("m2", []agentapi.Player{{PlayerId: "late"}}, false); err != nil {
			t.Fatal(err)
		}
		seats := func(i int) []string {
			h := ms[i].Handler().(*room)
			h.mu.Lock()
			defer h.mu.Unlock()
			return slices.Clone(h.seats)
		}
		for end := time.Now().Add(within); len(seats(2)) == 0 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		if !slices.Equal(seats(2), []string{"late"}) || len(seats(1))+len(seats(3)) != 0 {
			t.Errorf("the late seat of m2: %v, %v, %v", seats(1), seats(2), seats(3))
		}

		ms[0].End("won", map[string]any{"winner": "pm0"})
		r.ended("m0", "won")
		func() { // one panics as it plays, holding its lock properly
			h := ms[1].Handler().(*room)
			ms[1].Do(func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				panic("a bug")
			})
		}()
		r.ended("m1", slot.Crashed)
		if err := r.agent.AddSeats("m2", []agentapi.Player{{PlayerId: "bomb"}}, false); err != nil {
			t.Fatal(err)
		}
		r.ended("m2", slot.Crashed)
		for _, id := range []string{"m3", "m4"} {
			r.wait(id+" plays on", func(o mockagent.Observations) bool { return players(o, id, 1) })
		}
		if !log.has("a bug", "match=m1") {
			t.Error("the panic's line does not name its match")
		}
		ms[3].Log().Info("a line of the game's")
		if !log.has("a line of the game's", "match=m3") {
			t.Error("Match.Log does not name the match")
		}
		r.match("m5", time.Minute) // the places are free again
	})

	t.Run("start-panics", func(t *testing.T) {
		t.Parallel()
		r, _ := newPerMatchRig(t, nil, func(x *room) {
			if x.m.MatchId == "bad" {
				panic("no such map")
			}
		})
		r.match("good", time.Minute)
		if _, err := r.agent.Allocate(agentapi.MatchContext{MatchId: "bad", MaxDurationS: 60}); err != nil {
			t.Fatal(err)
		}
		r.wait("bad ended", func(o mockagent.Observations) bool {
			return len(o.Ended) == 1 && o.Ended[0].Body.MatchId == "bad" && o.Ended[0].Body.Reason == slot.Crashed
		})
		r.match("next", time.Minute)
	})

	// A panic with a lock held: Ended can't return, and the match is reported all the same.
	t.Run("lock-kept", func(t *testing.T) {
		t.Parallel()
		r, _ := newPerMatchRig(t, func(o *slot.Options) { o.ShutdownWait = 50 * time.Millisecond }, nil)
		m := r.match("m1", time.Minute)
		m.Do(func() {
			m.Handler().(*room).mu.Lock()
			panic("a bug")
		})
		r.wait("m1 ended", func(o mockagent.Observations) bool {
			return len(o.Ended) == 1 && o.Ended[0].Body.Reason == slot.Crashed
		})
		r.match("m2", time.Minute)
	})

	t.Run("one-by-default", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, mockagent.Config{}, nil)
		r.up()
		r.match("m1", time.Minute)
		if h := r.agent.Observed().Hellos[0].Body; h.Matches == nil || *h.Matches != 1 {
			t.Errorf("a game made with New said %v matches", h.Matches)
		}
	})
}
