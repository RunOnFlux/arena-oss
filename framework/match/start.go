package match

import "math"

// Countdown says when to start: it counts once enough people are there, less long once all are or all are ready, and
// stops when too few are left.
type Countdown struct {
	// Need is how many people start it (1), and All how many there can be; 0 when only being ready shortens it.
	Need, All int
	// WaitMs is how long it waits for more people (15 s), and ShortMs how long at most once all are there or ready (3 s).
	WaitMs, ShortMs float64

	phase Phase
	end   float64
}

const (
	defaultWaitMs  = 15_000
	defaultShortMs = 3_000
)

// Phase is where a countdown is.
type Phase int

// The phases.
const (
	// Waiting for enough people.
	Waiting Phase = iota
	// Counting down.
	Counting
	// Stopped, for this one Tick: too few are left. It waits again.
	Stopped
	// Started: it stays so until Reset.
	Started
)

// Tick takes how many people are there and how many of them said they are ready (0 in a game without that). It answers
// the whole seconds left while Counting, rounded up: show them.
func (c *Countdown) Tick(nowMs float64, people, ready int) (Phase, int) {
	if c.phase == Started {
		return Started, 0
	}
	if people < max(c.Need, 1) {
		was := c.phase
		c.phase = Waiting
		if was == Counting {
			return Stopped, 0
		}
		return Waiting, 0
	}
	if c.phase == Waiting {
		c.phase, c.end = Counting, nowMs+or(c.WaitMs, defaultWaitMs)
	}
	if ready >= people || c.All > 0 && people >= c.All {
		c.end = min(c.end, nowMs+or(c.ShortMs, defaultShortMs)) // never longer again: one who joins now does not hold up the rest
	}
	if nowMs >= c.end {
		c.phase = Started
		return Started, 0
	}
	return Counting, int(math.Ceil((c.end - nowMs) / 1000)) //nolint:mnd // ms in a second
}

// Reset waits for people again, for another round.
func (c *Countdown) Reset() { c.phase = Waiting }

// Vote is a question to a match's people: a rematch, the next map. It is over at its time, or once those who have not
// voted can't change the outcome. For the map or mode of a match that has no server yet, use a queue's vote instead.
type Vote[T comparable] struct {
	// Choices are what can be chosen.
	Choices []T
	// EndMs is when it closes.
	EndMs float64
	// Dice settles a tie between n choices with a number below n, such as rand.IntN; no vote at all is a tie of all.
	// Without it the first listed wins: list first what happens when nobody cares.
	Dice func(n int) int

	votes  map[string]T
	over   bool
	winner T
}

// Cast is a person's vote, or their new one. False when it is no choice, or too late. Ask only people: AI players have none.
func (v *Vote[T]) Cast(player string, choice T) bool {
	if v.over || player == "" || !v.has(choice) {
		return false
	}
	if v.votes == nil {
		v.votes = map[string]T{}
	}
	v.votes[player] = choice
	return true
}

func (v *Vote[T]) has(choice T) bool {
	for _, c := range v.Choices {
		if c == choice {
			return true
		}
	}
	return false
}

// Leave takes back the vote of a person who left.
func (v *Vote[T]) Leave(player string) {
	if !v.over {
		delete(v.votes, player)
	}
}

// Count is the votes for each of Choices, in their order.
func (v *Vote[T]) Count() []int {
	n := make([]int, len(v.Choices))
	for i, c := range v.Choices {
		for _, voted := range v.votes {
			if voted == c {
				n[i]++
			}
		}
	}
	return n
}

// Tick takes how many people may vote now, and answers what won once the vote is over: the same from then on.
func (v *Vote[T]) Tick(nowMs float64, people int) (winner T, over bool) {
	if v.over || len(v.Choices) == 0 {
		return v.winner, v.over
	}
	first, second := 0, 0
	var best []T
	for i, n := range v.Count() {
		switch {
		case n > first, i == 0:
			first, second, best = n, first, []T{v.Choices[i]}
		case n == first:
			second, best = n, append(best, v.Choices[i])
		default:
			second = max(second, n)
		}
	}
	rest := people - len(v.votes)
	if nowMs < v.EndMs && (len(v.votes) == 0 || rest > 0 && first-second <= rest) {
		return v.winner, false
	}
	v.over, v.winner = true, best[0]
	if len(best) > 1 && v.Dice != nil {
		v.winner = best[v.Dice(len(best))]
	}
	return v.winner, true
}

func or(v, d float64) float64 {
	if v == 0 {
		return d
	}
	return v
}
