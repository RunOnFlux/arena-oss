package conformance

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// severalMisbehaviours are the mock game's that show only with several matches: TestSeveralMatches has them.
var severalMisbehaviours = []string{"EndTogether", "MixMatches", "TakeOne", "ListenFirstPort"}

// TestSeveralMatches (arena plan P2.11 T07): item 12, in-process with the live harness. A game that keeps its matches
// apart passes; one that mixes their IDs, ends them all together, takes one of five or listens on one port fails.
func TestSeveralMatches(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		build, holds int
		ports        int // as many as build, unless said
		misbehave    string
		ends         time.Duration // the game's own length of a match
		items        []int
		says         string
	}{
		"five":           {build: 5, holds: 5, ends: time.Minute},
		"two-ports-each": {build: 2, ports: 4, holds: 5, ends: time.Minute, says: "2 matches at once on 4 ports"},
		"early-together": {build: 5, holds: 5, ends: 2500 * time.Millisecond}, // a game may give up on all its empty matches at once
		"holds-one":      {build: 5, holds: 1, ends: time.Minute, says: "the game holds 1"},
		"mixed":          {build: 5, holds: 5, misbehave: "MixMatches", ends: time.Minute, items: []int{12}, says: "'s time was up"},
		"end-together":   {build: 5, holds: 5, misbehave: "EndTogether", ends: time.Minute, items: []int{12}, says: "'s time was up"},
		"takes-one":      {build: 5, holds: 5, misbehave: "TakeOne", ends: time.Minute, items: []int{12}, says: "1 of 5 matches given at once were confirmed"},
		"one-port":       {build: 5, holds: 5, misbehave: "ListenFirstPort", ends: time.Minute, items: []int{1, 9, 12}, says: "no longer answers"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runLive(t, 1, c.misbehave, "", func(o *Options, g *mockgame.Config) {
				o.Matches, g.Matches, g.MatchDuration = c.build, c.holds, c.ends
				o.Ports, g.Ports = nil, nil
				if c.ports > 0 {
					o.PortsPerMatch = c.ports / c.build
				}
				for range max(c.ports, c.build) {
					p := testkit.FreePort(t)
					o.Ports, g.Ports = append(o.Ports, Port{Number: p, Protocol: Both}), append(g.Ports, p)
				}
			})
			want := -1
			if len(c.items) == 0 {
				want = 1
			}
			if failed := failedItems(r); !slices.Equal(failed, c.items) || r.Level != want {
				t.Errorf("failed items %v, level %d; want items %v and level %d", failed, r.Level, c.items, want)
			}
			i := slices.IndexFunc(r.Checks, func(ch Check) bool { return ch.Item == 12 })
			if i < 0 || !strings.Contains(r.Checks[i].Detail, c.says) {
				t.Errorf("item 12: %+v; want it to say %q", r.Checks, c.says)
			}
		})
	}
}

// slowPorts are a harness's whose ports answer from the nth look on.
type slowPorts struct {
	Harness
	looks, from int
}

func (h *slowPorts) Listening(context.Context) ([]Port, string, error) {
	if h.looks++; h.looks < h.from {
		return []Port{{Number: 1}}, "silent", nil
	}
	return nil, "answers", nil
}

// A port that does not answer at the first look has a while to; one that never does is missing.
func TestStillListening(t *testing.T) {
	for from, want := range map[int]int{1: 0, 3: 0, 1 << 30: 1} {
		s := &session{h: &slowPorts{from: from}, o: Options{ConfirmWithin: time.Second}}
		if missing, detail, err := s.stillListening(t.Context()); err != nil || len(missing) != want {
			t.Errorf("answers from look %d: missing %v (%s), %v", from, missing, detail, err)
		}
	}
}
