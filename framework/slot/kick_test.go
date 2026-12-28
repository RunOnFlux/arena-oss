package slot_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
)

// kicking is a match's value that removes kicked players.
type kicking struct {
	*room
	mu    sync.Mutex
	kicks []string
}

func (k *kicking) PlayerKicked(id, reason string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kicks = append(k.kicks, id+": "+reason)
}

func (k *kicking) all() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.kicks)
}

// TestKicked (arena plan P2.6 T17): a kicked player is taken from their match's value, reported as left and let in no
// more; one kicked is no late joiner. A game that does not remove kicked players says so in its hello.
func TestKicked(t *testing.T) {
	t.Parallel()
	rig := func(t *testing.T, kicks bool) (*rig, func(*slot.Match) *kicking) {
		r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Kicks = kicks }, func(o slot.Options, g *game) *slot.Slot {
			return slot.NewPerMatch(o, func(m *slot.Match) slot.MatchHandler {
				g.MatchStarted(m)
				return &kicking{room: &room{g: g, m: m}}
			})
		})
		r.up()
		return r, func(m *slot.Match) *kicking { return m.Handler().(*kicking) }
	}

	t.Run("removed", func(t *testing.T) {
		t.Parallel()
		r, of := rig(t, true)
		m, other := r.match("m1", time.Minute), r.match("m2", time.Minute)
		for _, id := range []string{"m1", "m2"} {
			for _, p := range []string{"a", "b"} {
				if err := r.join(id, p); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := r.agent.Kick("m1", "a", "spam"); err != nil {
			t.Fatal(err)
		}
		r.wait("a left as kicked", func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Lefts, func(x mockagent.Timed[agentapi.PlayerLeft]) bool {
				return x.Body.MatchId == "m1" && x.Body.PlayerId == "a" && x.Body.Reason != nil && *x.Body.Reason == slot.Kicked
			})
		})
		if k := of(m); !slices.Equal(k.all(), []string{"a: spam"}) || len(k.seats) != 0 {
			t.Errorf("m1 was told of kicks %q and seats %q", k.all(), k.seats)
		}
		if k := of(other).all(); len(k) != 0 || other.Kicked("a") {
			t.Errorf("m2 was told of kicks %q", k)
		}
		if got := refused(r.join("m1", "a")); got != slot.Kicked || !m.Kicked("a") {
			t.Errorf("a joins again: %q", got)
		}
		if err := r.join("m1", "b"); err != nil {
			t.Errorf("b joins again: %v", err)
		}
		if c := r.agent.Observed().Hellos[0].Body.Contract; c != "1.6" {
			t.Errorf("the hello says contract %s", c)
		}
	})

	t.Run("not declared", func(t *testing.T) {
		t.Parallel()
		r, _ := rig(t, false)
		r.match("m1", time.Minute)
		if c := r.agent.Observed().Hellos[0].Body.Contract; c != "1.5" {
			t.Errorf("a game that keeps kicked players says contract %s", c)
		}
	})
}
