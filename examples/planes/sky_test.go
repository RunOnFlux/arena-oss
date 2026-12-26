package main

import (
	"math"
	"testing"

	"github.com/runonflux/arena-oss/framework/match"
)

// flown runs a battle's ticks from a time until stop says so, and answers the time.
func flown(t *testing.T, k *sky, now float64, stop func() bool) float64 {
	t.Helper()
	for end := now + 10*60_000; now < end; now += tickMs {
		if k.step(now) {
			t.Fatalf("over at %v s", now/1000)
		}
		if stop() {
			return now
		}
	}
	t.Fatalf("nothing in ten minutes; phase %s", k.phase)
	return 0
}

// TestSky plays battles without a connection: AI players fill the sky and finish a round, a person takes a plane over and
// gets it back, and the vote starts another round or ends the match.
func TestSky(t *testing.T) {
	k := newSky(theRules)
	ann, how := k.enter(0, "ann", nil)
	if how != match.New {
		t.Fatalf("ann got %v", how)
	}
	now := flown(t, k, 0, func() bool { return k.phase == flying })
	if now != 15_000 || k.seats.People() != 1 || !k.seats.All()[Planes-1].AI() {
		t.Errorf("flying after %v ms with %d people", now, k.seats.People())
	}

	// bob comes late, to a plane that has scored.
	now = flown(t, k, now, func() bool { return k.seats.All()[1].State.score > 0 })
	was := k.seats.All()[1].State
	bob, how := k.enter(now, "bob", nil)
	if how != match.TookOver || bob.N != 1 || bob.State.score != was.score || bob.State.x != was.x || name(bob) != "bob" {
		t.Errorf("bob got plane %d, %v: %+v, which was %+v", bob.N, how, bob.State, was)
	}
	k.leave("bob")
	if !bob.AI() || name(bob) != "AI 2" {
		t.Errorf("bob left %s", name(bob))
	}
	now = flown(t, k, now, func() bool { return bob.State.x != was.x })
	if s, how := k.enter(now, "bob", nil); s != bob || how != match.Back || s.State.score < was.score {
		t.Errorf("bob came back to plane %d, %v", s.N, how)
	}

	now = flown(t, k, now, func() bool { return k.phase == voting })
	t.Logf("the round took %.0f s", now/1000-15)
	k.leave("bob")
	k.vote.Cast("ann", again)
	if k.step(now) || k.phase != lobby || bob.KeptFor() != "" {
		t.Errorf("after a vote to go on: %s, and bob's plane is kept for %q", k.phase, bob.KeptFor())
	}
	ann.State.ready = true
	if now = flown(t, k, now, func() bool { return k.phase == flying }); ann.State.score != 0 || k.round != 2 {
		t.Errorf("round %d began with a score of %d", k.round, ann.State.score)
	}
	now = flown(t, k, now, func() bool { return k.phase == voting })
	k.vote.Cast("ann", stop)
	if !k.step(now) {
		t.Error("a vote to stop did not end the match")
	}
}

// TestSkyFull: people have every plane, and one more gets none.
func TestSkyFull(t *testing.T) {
	k := newSky(theRules)
	k.enter(0, "ann", nil)
	k.begin(0)
	for i := range Planes - 1 {
		if s, how := k.enter(0, string(rune('b'+i)), nil); how != match.TookOver || s.N != i+1 {
			t.Errorf("person %d got %v", i+2, how)
		}
	}
	if s, how := k.enter(0, "z", nil); s != nil || how != match.Full {
		t.Errorf("one too many got %v", how)
	}
}

// TestSkyCheats: a client that says too much gets no farther, and shoots no faster, than an honest one.
func TestSkyCheats(t *testing.T) {
	k := newSky(theRules)
	s, _ := k.enter(0, "ann", nil)
	k.begin(0)
	k.place(0, s, 0, 50)
	for now := 50.0; now <= 2000; now += tickMs {
		k.fly(now, s, message{N: s.State.placed, X: Size, Y: 50})
		k.shoot(now, s)
	}
	if far := s.State.x; far < 2*speed || far > 2.4*speed {
		t.Errorf("a client that says it is there already came %v in 2 s", far)
	}
	if n := len(k.shots); n < 8 || n > 11 {
		t.Errorf("%d shots in 2 s", n)
	}

	// Shot down, it is elsewhere, and what it still says of the old place does not count.
	s.State.placed++
	x := s.State.x
	if k.fly(3000, s, message{N: s.State.placed - 1, X: 0, Y: 50}); s.State.x != x {
		t.Error("a place from before the last placed was taken")
	}
	if k.fly(3000, s, message{N: s.State.placed, X: -5, Y: math.MaxFloat64}); s.State.y > Size || s.State.x < 0 {
		t.Errorf("out of the field, at %v, %v", s.State.x, s.State.y)
	}
}
