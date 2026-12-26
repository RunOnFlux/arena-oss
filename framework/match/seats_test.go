package match

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestSeats(t *testing.T) {
	s := NewSeats[string](3)
	ann, how := s.Enter("ann")
	if how != New || ann.N != 0 || ann.State != "" {
		t.Fatalf("the first person: %+v, %v", ann, how)
	}
	ann.State = "ann's"
	for _, x := range s.Fill() {
		x.State = fmt.Sprint("ai ", x.N)
	}
	if s.People() != 1 || len(s.Fill()) != 0 {
		t.Errorf("%d people after Fill, and more to fill", s.People())
	}
	bob, how := s.Enter("bob")
	if how != TookOver || bob.State != "ai 1" || bob.Player() != "bob" || bob.AI() {
		t.Errorf("bob got %+v, %v", bob, how)
	}

	// Who leaves gets the same place back, and another AI player's place goes first meanwhile.
	if x := s.Leave("ann"); x != ann || !ann.AI() || ann.Player() != "" || ann.KeptFor() != "ann" || s.Of("ann") != nil {
		t.Errorf("ann left %+v", x)
	}
	ann.State = "ann's, flown by an AI player"
	if x, how := s.Enter("cat"); how != TookOver || x.N != 2 {
		t.Errorf("cat got %+v, %v", x, how)
	}
	if x, how := s.Enter("ann"); how != Back || x != ann || x.State != "ann's, flown by an AI player" {
		t.Errorf("ann came back to %+v, %v", x, how)
	}
	if x, how := s.Enter("ann"); how != Back || x != ann || s.People() != 3 {
		t.Errorf("a second connection got %+v, %v", x, how)
	}
	if x, how := s.Enter("dan"); how != Full || x != nil {
		t.Errorf("a fourth person got %+v, %v", x, how)
	}

	// A person takes even a place kept for another, the longest kept first, and that one gets another AI player's.
	s.Leave("bob")
	s.Leave("ann")
	if x, _ := s.Enter("dan"); x != bob {
		t.Errorf("dan got %+v, not the place kept longest", x)
	}
	if x, how := s.Enter("bob"); how != TookOver || x != ann {
		t.Errorf("bob came back to %+v, %v", x, how)
	}

	// Released, a place is nobody's to come back to; removed, it is empty.
	s.Leave("dan")
	s.Release("dan")
	s.Release("cat") // plays: nothing to release
	if x, how := s.Enter("dan"); how != TookOver || x != bob || s.Of("cat") == nil {
		t.Errorf("dan got %+v, %v", x, how)
	}
	s.Remove("dan")
	if x, how := s.Enter("eve"); how != New || x.State != "" || x.N != 1 {
		t.Errorf("eve got %+v, %v", x, how)
	}
	if x, how := s.Enter(""); x != nil || how != Full || s.Of("") != nil || s.Leave("") != nil {
		t.Errorf("a player without an ID got %+v", x)
	}
}

// TestSeatsRandom joins, leaves, returns and fills at random. A place's State is given once and must stay; a person has
// one place; and nobody is refused while an AI player, or nobody, has one.
func TestSeatsRandom(t *testing.T) {
	const places, people, steps = 6, 10, 20_000
	for seed := range uint64(5) {
		dice := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test's dice
		s := NewSeats[int](places)
		states := make([]int, places) // what each place's State must be: 0 is empty
		in := map[string]bool{}
		given := 0
		give := func(x *Seat[int]) {
			if x.State != 0 {
				t.Fatalf("seed %d: place %d is new and has %d", seed, x.N, x.State)
			}
			given++
			x.State, states[x.N] = given, given
		}
		for step := range steps {
			who := fmt.Sprint("p", dice.IntN(people))
			var did string
			switch dice.IntN(8) {
			case 0, 1, 2:
				kept := slices.IndexFunc(s.All(), func(x *Seat[int]) bool { return x.KeptFor() == who || x.Player() == who })
				x, how := s.Enter(who)
				did = fmt.Sprint("Enter ", who, " ", how)
				if (how == Full) != (len(in) == places && !in[who]) {
					t.Fatalf("seed %d, step %d: %s, with %d in", seed, step, did, len(in))
				}
				if (how == Back) != (kept >= 0) || how == Back && x.N != kept {
					t.Fatalf("seed %d, step %d: %s, and place %d was theirs", seed, step, did, kept)
				}
				if how == New {
					give(x)
				}
				if how != Full {
					in[who] = true
				}
			case 3, 4:
				did = "Leave " + who
				if x := s.Leave(who); (x != nil) != in[who] {
					t.Fatalf("seed %d, step %d: %s answered %+v", seed, step, did, x)
				}
				delete(in, who)
			case 5:
				did = "Release " + who
				s.Release(who)
			case 6:
				did = "Fill"
				for _, x := range s.Fill() {
					give(x)
				}
			case 7:
				if dice.IntN(10) > 0 {
					continue
				}
				did = "Remove " + who
				if i := slices.IndexFunc(s.All(), func(x *Seat[int]) bool { return x.KeptFor() == who || x.Player() == who }); i >= 0 {
					states[i] = 0
				}
				s.Remove(who)
				delete(in, who)
			}
			names := map[string]int{}
			for i, x := range s.All() {
				if x.N != i || x.State != states[i] {
					t.Fatalf("seed %d, step %d, %s: place %d has State %d, not %d", seed, step, did, i, x.State, states[i])
				}
				for _, name := range []string{x.Player(), x.KeptFor()} {
					if name != "" {
						names[name]++
					}
				}
			}
			for name, n := range names {
				if n != 1 || in[name] != (s.Of(name) != nil) {
					t.Fatalf("seed %d, step %d, %s: %s has %d places", seed, step, did, name, n)
				}
			}
			if s.People() != len(in) {
				t.Fatalf("seed %d, step %d, %s: %d people, not %d", seed, step, did, s.People(), len(in))
			}
		}
	}
}
