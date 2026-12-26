package match

import (
	"slices"
	"testing"
)

func TestCountdown(t *testing.T) {
	type tick struct {
		at            float64
		people, ready int
		phase         Phase
		left          int
	}
	for name, ticks := range map[string][]tick{
		"waits for enough, then counts": {{0, 1, 0, Waiting, 0}, {1000, 2, 0, Counting, 10}, {1001, 2, 0, Counting, 10}, {2000, 2, 0, Counting, 9},
			{10_999, 3, 0, Counting, 1}, {11_000, 3, 0, Started, 0}, {11_050, 0, 0, Started, 0}},
		"shorter once all are there":    {{0, 2, 0, Counting, 10}, {1000, 4, 0, Counting, 2}, {2000, 4, 0, Counting, 1}, {3000, 4, 0, Started, 0}},
		"shorter once all are ready":    {{0, 2, 1, Counting, 10}, {1000, 2, 2, Counting, 2}, {3000, 2, 2, Started, 0}},
		"never longer":                  {{0, 2, 0, Counting, 10}, {9500, 4, 0, Counting, 1}, {10_000, 4, 0, Started, 0}},
		"not longer when one more came": {{0, 2, 2, Counting, 2}, {1000, 3, 2, Counting, 1}, {2000, 3, 2, Started, 0}},
		"stops, and begins again": {{0, 2, 0, Counting, 10}, {5000, 1, 0, Stopped, 0}, {5050, 1, 0, Waiting, 0}, {6000, 2, 0, Counting, 10},
			{15_999, 2, 0, Counting, 1}, {16_000, 2, 0, Started, 0}},
		"stops at its last moment": {{0, 2, 0, Counting, 10}, {10_000, 1, 0, Stopped, 0}},
		"a late tick":              {{0, 2, 0, Counting, 10}, {60_000, 2, 0, Started, 0}},
	} {
		c := Countdown{Need: 2, All: 4, WaitMs: 10_000, ShortMs: 2000}
		for _, x := range ticks {
			if phase, left := c.Tick(x.at, x.people, x.ready); phase != x.phase || left != x.left {
				t.Errorf("%s: at %v with %d people, %d ready: %v, %d s; want %v, %d s", name, x.at, x.people, x.ready, phase, left, x.phase, x.left)
			}
		}
	}

	var c Countdown // the defaults: nobody starts nothing, one person does
	for _, x := range []tick{{0, 0, 0, Waiting, 0}, {0, 1, 0, Counting, 15}, {0, 1, 1, Counting, 3}, {3000, 1, 1, Started, 0}} {
		if phase, left := c.Tick(x.at, x.people, x.ready); phase != x.phase || left != x.left {
			t.Errorf("defaults: %+v answered %v, %d", x, phase, left)
		}
	}
	c.Reset()
	if phase, left := c.Tick(4000, 1, 0); phase != Counting || left != 15 {
		t.Errorf("after Reset: %v, %d", phase, left)
	}
}

func TestVote(t *testing.T) {
	vote := func(dice func(int) int) *Vote[string] {
		return &Vote[string]{Choices: []string{"sea", "hills", "city"}, EndMs: 1000, Dice: dice}
	}
	open := func(v *Vote[string], at float64, people int) {
		t.Helper()
		if won, over := v.Tick(at, people); over {
			t.Errorf("at %v with %v of %d people's votes it was over: %s", at, v.Count(), people, won)
		}
	}
	closed := func(v *Vote[string], at float64, people int, want string) {
		t.Helper()
		if won, over := v.Tick(at, people); !over || won != want {
			t.Errorf("at %v with %v of %d people's votes: %q, over %v; want %q", at, v.Count(), people, won, over, want)
		}
	}

	// A vote may change until the vote is over, and only a choice counts.
	v := vote(nil)
	if !v.Cast("ann", "sea") || !v.Cast("ann", "hills") || v.Cast("bob", "moon") || v.Cast("", "sea") {
		t.Error("a vote was wrongly taken or refused")
	}
	if got := v.Count(); !slices.Equal(got, []int{0, 1, 0}) {
		t.Errorf("votes %v", got)
	}
	open(v, 999, 5)
	closed(v, 1000, 5, "hills")
	if v.Cast("bob", "sea") {
		t.Error("a vote after the end was taken")
	}
	v.Leave("ann")
	closed(v, 2000, 1, "hills")

	// It ends early only once the rest can't change it: not even to a tie.
	v = vote(nil)
	v.Cast("ann", "city")
	v.Cast("bob", "city")
	open(v, 0, 4)
	v.Cast("cat", "city")
	closed(v, 0, 4, "city")

	// One who leaves takes their vote along, and is not waited for.
	v = vote(nil)
	v.Cast("ann", "city")
	v.Cast("bob", "sea")
	open(v, 0, 3)
	v.Leave("ann")
	open(v, 0, 2)
	closed(v, 0, 1, "sea")

	// A tie: the dice are asked about the tied ones alone; without dice the first listed wins.
	tie := func(dice func(int) int) *Vote[string] {
		v := vote(dice)
		v.Cast("ann", "city")
		v.Cast("bob", "hills")
		return v
	}
	asked := 0
	v = tie(func(n int) int { asked = n; return 1 })
	closed(v, 0, 2, "city")
	closed(v, 5, 2, "city")
	if asked != 2 {
		t.Errorf("the dice were asked for one of %d", asked)
	}
	closed(tie(nil), 0, 2, "hills")

	// Nobody voted: open until its time, then all are tied.
	v = vote(func(n int) int { return n - 1 })
	open(v, 0, 0)
	open(v, 999, 3)
	closed(v, 1000, 3, "city")
}
