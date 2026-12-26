package match

import "math"

// Rate says whether an action comes too often, such as a player's shots. It tells; the game decides: ignore the action.
type Rate struct {
	// PerSecond is how many are allowed a second; none when 0.
	PerSecond float64
	// Burst is how many may come at once (one, and those of half a second): what the network held back arrives together.
	Burst int

	free float64 // when all before are used up, at PerSecond
}

// Allow reports whether one more may happen now, and counts it when it may.
func (r *Rate) Allow(nowMs float64) bool {
	if r.PerSecond <= 0 {
		return false
	}
	every := 1000 / r.PerSecond //nolint:mnd // ms in a second
	burst := float64(r.Burst)
	if burst == 0 {
		burst = 1 + math.Ceil(r.PerSecond/2) //nolint:mnd // half a second's
	}
	from := max(r.free, nowMs)
	if from-nowMs > (burst-1)*every {
		return false
	}
	r.free = from + every
	return true
}

// Point is a place, for Mover. A flat game leaves Z.
type Point struct{ X, Y, Z float64 }

// Mover checks the places a client says its player is at: no farther than the player can have come. It tells, and answers
// the farthest place allowed; the game decides: put the player there, ignore it, or count it. A game whose server moves the
// players needs none (docs/framework.md).
//
// It counts time, not messages: those that a slow network held back and delivers at once pass.
type Mover struct {
	// Speed is the fastest a player goes, in the game's units a second. Give it a few percent more than the game's own: a
	// player's clock may run a little faster than the server's. It may change during play.
	Speed float64
	// LagMs is how unevenly messages may arrive (250): a player may be ahead by so much of their way.
	LagMs float64

	at     Point
	placed bool
	last   float64 // when at was accepted
	spare  float64 // ms of travel not used before that
}

const defaultLagMs = 250

// Place puts the player somewhere without a check: at the start, after a hit, through a door. Until the client has heard of
// it, what it says is about the place before: number the places you set, and have the client send the number back.
func (m *Mover) Place(nowMs float64, at Point) {
	m.at, m.placed, m.last, m.spare = at, true, nowMs, m.lag()
}

func (m *Mover) lag() float64 { return or(m.LagMs, defaultLagMs) }

// Move takes where the client says the player is now, and answers where they are: there and true, or as far on the way
// there as they can have come and false. Either is accepted: tell the client, but do not Place the player there, which gives
// the room for lag anew. Without a Place before, the first is believed.
func (m *Mover) Move(nowMs float64, to Point) (Point, bool) {
	if !finite(to) {
		return m.at, false
	}
	if !m.placed {
		m.Place(nowMs, to)
		return to, true
	}
	passed := max(nowMs-m.last, 0)
	// What a gap left over lasts as long as the gap did, for the messages held back in it; then only the lag's is kept.
	travel := max(min(m.spare, m.lag()), m.spare-passed) + passed
	dx, dy, dz := to.X-m.at.X, to.Y-m.at.Y, to.Z-m.at.Z
	far := math.Hypot(math.Hypot(dx, dy), dz)
	m.last = max(m.last, nowMs)
	if can := m.Speed * travel / 1000; far > can { //nolint:mnd // ms in a second
		part := can / far
		m.at, m.spare = Point{m.at.X + dx*part, m.at.Y + dy*part, m.at.Z + dz*part}, 0
		return m.at, false
	}
	m.at, m.spare = to, travel
	if far > 0 {
		m.spare -= far / m.Speed * 1000 //nolint:mnd // ms in a second
	}
	return to, true
}

// At is the place last accepted.
func (m *Mover) At() Point { return m.at }

func finite(p Point) bool {
	sum := math.Abs(p.X) + math.Abs(p.Y) + math.Abs(p.Z)
	return !math.IsNaN(sum) && !math.IsInf(sum, 0)
}
