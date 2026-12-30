package slot_test

import (
	"slices"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
)

// TestEndMatch (arena plan P2.3 T07, D58; contract 1.7): of a process's matches the one ended from outside ends as any other
// does: the game hears of it, its results so far are kept and its players are over. The others play on, and the process
// takes the next match.
func TestEndMatch(t *testing.T) {
	t.Parallel()
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Matches = 2 })
	r.up()
	m, other := r.match("m1", time.Minute), r.match("m2", time.Minute)
	for _, id := range []string{"m1", "m2"} {
		if err := r.join(id, "a"); err != nil {
			t.Fatal(err)
		}
	}
	m.SetResults(map[string]any{"leader": "a"})
	if err := r.agent.EndMatch("m1"); err != nil {
		t.Fatal(err)
	}
	r.wait("m1's end", func(o mockagent.Observations) bool { return len(o.Ended) == 1 })
	e := r.agent.Observed().Ended[0].Body
	if e.MatchId != "m1" || e.Reason != slot.EndedByRequest || e.Results == nil || (*e.Results)["leader"] != "a" {
		t.Errorf("ended %+v, want m1 on request with its results so far", e)
	}
	r.g.mu.Lock()
	if got := r.g.ended; len(got) != 1 || got["m1"] != slot.EndedByRequest {
		t.Errorf("the game was told of %v", got)
	}
	r.g.mu.Unlock()
	select {
	case <-other.Done():
		t.Fatal("m2 ended with m1")
	default:
	}
	if err := r.join("m2", "b"); err != nil {
		t.Errorf("a player joins m2 after m1's end: %v", err)
	}
	r.match("m3", time.Minute) // m1's place is free
	if caps := r.agent.Observed().Hellos[0].Body.Capabilities; caps == nil || !slices.Contains(*caps, testkit.MatchEnd) {
		t.Errorf("the hello declares %v", caps)
	}
}
