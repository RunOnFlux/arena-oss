// Package netcode has the small parts most real-time games need between their rules and the network (arena plan P2.5
// T07; docs/framework.md): a fixed-step ticker, the clock offset between a player and the server, input numbers and their
// acknowledgement, a buffer of snapshots to draw smoothly from, and a history to rewind to when judging a shot. Each works on the game's
// own types and none sends anything. The Web SDK has the same parts (sdk/web/src/netcode.ts); both give the same
// answers to testdata/vectors.json.
//
// Times are in milliseconds, as JavaScript's are. Only Ticker.Run is made for concurrent use: guard the rest with the
// game's own lock.
package netcode

import (
	"context"
	"math"
	"slices"
	"time"
)

// Ticker says how many fixed steps are due, so the game moves by the same amount each step however late it is called.
type Ticker struct {
	// StepMs is one step's length.
	StepMs float64
	// MaxCatchUp is how many steps may be due at once (5): a server that fell further behind skips the rest, rather than
	// falling behind for ever.
	MaxCatchUp int

	started bool
	next    float64
}

const defaultCatchUp = 5

// Due answers how many steps to run now, and how many were skipped. The first call starts the clock.
func (t *Ticker) Due(nowMs float64) (steps, skipped int) {
	if !t.started {
		t.started, t.next = true, nowMs+t.StepMs
		return 0, 0
	}
	if nowMs < t.next {
		return 0, 0
	}
	due := int(math.Floor((nowMs-t.next)/t.StepMs)) + 1
	t.next += float64(due) * t.StepMs
	most := t.MaxCatchUp
	if most == 0 {
		most = defaultCatchUp
	}
	steps = min(due, most)
	return steps, due - steps
}

// Run calls step for each step due until ctx ends; skipped is what was given up just before it.
func (t *Ticker) Run(ctx context.Context, step func(skipped int)) {
	start := time.Now()
	now := func() float64 { return float64(time.Since(start)) / float64(time.Millisecond) }
	t.Due(now())
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		timer.Reset(time.Duration((t.next - now()) * float64(time.Millisecond)))
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		steps, skipped := t.Due(now())
		for range steps {
			step(skipped)
			skipped = 0
		}
	}
}

// ClockSync estimates the server's clock from pings: the player sends its time, the server answers with its own. It
// trusts the quickest of the last answers, whose way there and back can differ least.
type ClockSync struct {
	// Keep is how many answers are remembered (10).
	Keep    int
	samples []sample
}

type sample struct{ rtt, offset float64 }

const defaultKeep = 10

// Add takes one answer: when the ping left and its answer came, by the player's clock, and the server's time in it.
func (c *ClockSync) Add(sentMs, receivedMs, serverMs float64) {
	if receivedMs < sentMs {
		return // the player's clock was set back meanwhile
	}
	keep := c.Keep
	if keep == 0 {
		keep = defaultKeep
	}
	c.samples = append(c.samples, sample{receivedMs - sentMs, serverMs - (sentMs+receivedMs)/2}) //nolint:mnd // halfway
	if len(c.samples) > keep {
		c.samples = c.samples[1:]
	}
}

// Best is the round trip and the offset to add to the player's clock to have the server's; false before any answer.
func (c *ClockSync) Best() (rttMs, offsetMs float64, ok bool) {
	if len(c.samples) == 0 {
		return 0, 0, false
	}
	best := slices.MinFunc(c.samples, func(a, b sample) int {
		switch {
		case a.rtt < b.rtt:
			return -1
		case a.rtt > b.rtt:
			return 1
		}
		return 0
	})
	return best.rtt, best.offset, true
}

// Inputs numbers a player's inputs and keeps those the server has not acknowledged: after each state, the client puts
// the player where the server says and applies Pending again.
type Inputs[T any] struct {
	last    int64
	pending []Input[T]
}

// Input is one input and its number, from 1.
type Input[T any] struct {
	Seq   int64
	Value T
}

// Add numbers an input to send.
func (i *Inputs[T]) Add(v T) Input[T] {
	i.last++
	in := Input[T]{i.last, v}
	i.pending = append(i.pending, in)
	return in
}

// Ack forgets every input up to seq, which the server says it has applied.
func (i *Inputs[T]) Ack(seq int64) {
	i.pending = slices.DeleteFunc(i.pending, func(in Input[T]) bool { return in.Seq <= seq })
}

// Pending are the inputs not acknowledged, oldest first.
func (i *Inputs[T]) Pending() []Input[T] { return slices.Clone(i.pending) }

// Applied is the server's side of Inputs: the number of the last input it applied for a player, to send back with each
// state.
type Applied struct{ last int64 }

// Take reports whether an input is new; a repeated or late one is not to be applied.
func (a *Applied) Take(seq int64) bool {
	if seq <= a.last {
		return false
	}
	a.last = seq
	return true
}

// Last is the number to acknowledge.
func (a *Applied) Last() int64 { return a.last }

// Lerp mixes two states: a at 0, b at 1.
type Lerp[T any] func(a, b T, at float64) T

type timed[T any] struct {
	at float64
	v  T
}

// Snapshots are the last states received, to draw the game a little in the past, between two of them, so a late or
// lost one does not show. Add them by the server's time.
type Snapshots[T any] struct {
	// Keep is how many are kept (32).
	Keep int
	list []timed[T]
}

const defaultSnapshots = 32

// Add keeps a state, in its place when it comes out of order; one of a time already held replaces it.
func (s *Snapshots[T]) Add(atMs float64, v T) {
	keep := s.Keep
	if keep == 0 {
		keep = defaultSnapshots
	}
	i, found := search(s.list, atMs)
	if found {
		s.list[i].v = v
		return
	}
	s.list = slices.Insert(s.list, i, timed[T]{atMs, v})
	if len(s.list) > keep {
		s.list = s.list[1:]
	}
}

// At is the state at a time: mixed between its neighbours, or the first or last one outside them. False when empty.
func (s *Snapshots[T]) At(atMs float64, mix Lerp[T]) (T, bool) {
	if len(s.list) == 0 {
		var none T
		return none, false
	}
	return at(s.list, min(max(atMs, s.list[0].at), s.list[len(s.list)-1].at), mix), true
}

// History keeps a server's past states for lag compensation: judge a shot against the world as the player saw it. It
// never guesses: a time older than what it keeps has no state, which bounds how far back a player can reach.
type History[T any] struct {
	// KeepMs is how far back it goes (250).
	KeepMs float64
	list   []timed[T]
}

const defaultHistory = 250

// Add keeps the state of a step; times must rise.
func (h *History[T]) Add(atMs float64, v T) {
	if n := len(h.list); n > 0 && atMs <= h.list[n-1].at {
		return
	}
	keep := h.KeepMs
	if keep == 0 {
		keep = defaultHistory
	}
	h.list = append(h.list, timed[T]{atMs, v})
	h.list = slices.DeleteFunc(h.list, func(t timed[T]) bool { return t.at < atMs-keep })
}

// Rewind is the state at a time; false when it is older or newer than what is kept.
func (h *History[T]) Rewind(atMs float64, mix Lerp[T]) (T, bool) {
	if n := len(h.list); n == 0 || atMs < h.list[0].at || atMs > h.list[n-1].at {
		var none T
		return none, false
	}
	return at(h.list, atMs, mix), true
}

func search[T any](list []timed[T], atMs float64) (int, bool) {
	return slices.BinarySearchFunc(list, atMs, func(t timed[T], at float64) int {
		switch {
		case t.at < at:
			return -1
		case t.at > at:
			return 1
		}
		return 0
	})
}

// at mixes the neighbours of a time within the list.
func at[T any](list []timed[T], atMs float64, mix Lerp[T]) T {
	i, found := search(list, atMs)
	if found {
		return list[i].v
	}
	a, b := list[i-1], list[i]
	return mix(a.v, b.v, (atMs-a.at)/(b.at-a.at))
}
