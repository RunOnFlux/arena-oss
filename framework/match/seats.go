// Package match has small parts for the rules around a game's play (docs/framework.md, Parts for a match): places that
// people and AI players hold in turn, a countdown to the start, a vote, and checks on what clients say. A game takes
// those it wants, each a plain value kept in its match, with its own messages and rules around them.
//
// None sends anything, starts anything or reads a clock: times are arguments, in milliseconds, as in netcode. None is made
// for concurrent use: guard them with the match's own lock.
package match

import "slices"

// Seats are a match's places, each held by a person, an AI player or nobody. What the game keeps of a place (its
// position, its score) stays when the holder changes: who comes late plays on where the AI player was. Make it with
// NewSeats.
type Seats[T any] struct {
	list  []*Seat[T]
	leave int // counts those who left, to know who did first
}

// Seat is one place.
type Seat[T any] struct {
	// N is the place's number, from 0. It never changes.
	N int
	// State is the game's own.
	State T

	player string // who plays it, or whom an AI player keeps it for
	ai     bool
	left   int // Seats.leave when its player left
}

// Player is the person who plays the place now, or "".
func (s *Seat[T]) Player() string {
	if s.ai {
		return ""
	}
	return s.player
}

// AI reports whether an AI player has the place. One nobody has is neither an AI player's nor a person's.
func (s *Seat[T]) AI() bool { return s.ai }

// KeptFor is the person who left the place to an AI player and gets it back on Enter, or "".
func (s *Seat[T]) KeptFor() string {
	if s.ai {
		return s.player
	}
	return ""
}

// Entry is how a person got a place.
type Entry int

// The answers of Enter.
const (
	// Full: they got none, people have them all.
	Full Entry = iota
	// New: a place nobody had, with an empty State for the game to set.
	New
	// TookOver: an AI player's, with its State.
	TookOver
	// Back: their own, with its State. It may still be theirs, when a new connection comes before the old one is gone.
	Back
)

// NewSeats makes n places that nobody has.
func NewSeats[T any](n int) *Seats[T] {
	s := &Seats[T]{list: make([]*Seat[T], n)}
	for i := range s.list {
		s.list[i] = &Seat[T]{N: i}
	}
	return s
}

// All are the places, by number.
func (s *Seats[T]) All() []*Seat[T] { return slices.Clone(s.list) }

// People is how many places people play. At 0 end the match, or AI players hold the server for nobody.
func (s *Seats[T]) People() int {
	n := 0
	for _, x := range s.list {
		if x.Player() != "" {
			n++
		}
	}
	return n
}

// Of is the place a person plays; nil when they are away or never came.
func (s *Seats[T]) Of(player string) *Seat[T] {
	if x := s.known(player); x != nil && !x.ai {
		return x
	}
	return nil
}

// known is the place that is a person's, there or away.
func (s *Seats[T]) known(player string) *Seat[T] {
	if player == "" {
		return nil
	}
	for _, x := range s.list {
		if x.player == player {
			return x
		}
	}
	return nil
}

// Enter gives a person a place: their own, else one nobody has, else an AI player's. Those kept for others go last, the
// longest kept first: a person never waits outside while an AI player plays. The place is nil when it answers Full, and
// for a player without an ID.
func (s *Seats[T]) Enter(player string) (*Seat[T], Entry) {
	if player == "" {
		return nil, Full
	}
	if x := s.known(player); x != nil {
		x.ai = false
		return x, Back
	}
	var best *Seat[T]
	for _, x := range s.list {
		switch {
		case x.Player() != "":
		case !x.ai:
			x.player = player
			return x, New
		case best == nil, best.player != "" && (x.player == "" || x.left < best.left):
			best = x
		}
	}
	if best == nil {
		return nil, Full
	}
	best.player, best.ai = player, false
	return best, TookOver
}

// Leave gives a person's place to an AI player and keeps it for them, until Release or until people have all the others. It
// answers the place, or nil when they play none.
func (s *Seats[T]) Leave(player string) *Seat[T] {
	x := s.Of(player)
	if x != nil {
		s.leave++
		x.ai, x.left = true, s.leave
	}
	return x
}

// Release keeps a place no longer for a person who is away: the AI player has it as any other. Call it once the player can't
// come back, such as after your queue's rejoin window.
func (s *Seats[T]) Release(player string) {
	if x := s.known(player); x != nil && x.ai {
		x.player = ""
	}
}

// Remove empties a person's place, there or away, and its State: for one who leaves before the start, or a game without AI
// players.
func (s *Seats[T]) Remove(player string) {
	if x := s.known(player); x != nil {
		*x = Seat[T]{N: x.N}
	}
}

// Fill gives every place nobody has to an AI player, and answers those: set their State.
func (s *Seats[T]) Fill() []*Seat[T] {
	var filled []*Seat[T]
	for _, x := range s.list {
		if x.player == "" && !x.ai {
			x.ai = true
			filled = append(filled, x)
		}
	}
	return filled
}
