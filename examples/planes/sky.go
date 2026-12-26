package main

import (
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/runonflux/arena-oss/framework/match"
	"github.com/runonflux/arena-oss/framework/transport"
)

// What planes can do, in units of the field and seconds. A client moves its own plane and must keep to them.
const (
	Size      = 100.0
	Planes    = 6
	speed     = 25.0
	shotSpeed = 70.0
	shotsPerS = 4.0
	shotLife  = 700.0 // ms
	hit       = 2.5   // how close a shot takes a plane
	aiSpeed   = 18.0
	aiTurn    = 2.2 // radians a second
	aiShots   = 1.0
	margin    = 12.0 // AI planes turn back this close to the edge, and planes start farther in
	tickMs    = 50.0
)

// rules are how long things take. The tests have quicker ones.
type rules struct {
	goal                             int // hits that win a round
	waitMs, shortMs, roundMs, voteMs float64
}

var theRules = rules{goal: 15, waitMs: 15_000, shortMs: 3_000, roundMs: 180_000, voteMs: 10_000}

// The phases of a battle.
const (
	lobby  = "lobby" // the countdown runs
	flying = "fly"
	voting = "vote" // whether to fly again
)

// The choices of the vote. A tie, or no vote, is stop: the first.
const (
	stop  = "stop"
	again = "again"
)

// plane is what a place in the match keeps, whoever flies it.
type plane struct {
	x, y, a float64 // where it is and heads, in radians
	score   int
	shots   match.Rate

	// Of the person who flies it.
	c     *transport.Conn
	ready bool
	moves match.Mover
	// placed numbers the places the server gave the client. What it sends with an older number was sent before it heard,
	// and is ignored.
	placed int
}

// entries are how a person got their plane, as joined says it.
var entries = map[match.Entry]string{match.New: "new", match.TookOver: "took_over", match.Back: "back"}

type seat = match.Seat[plane]

type shot struct {
	x, y, dx, dy float64
	by           *seat
	until        float64
}

// sky is one battle: its rules without its connections. Its times are ms since the match began.
type sky struct {
	rules
	phase  string
	seats  *match.Seats[plane]
	count  match.Countdown
	vote   match.Vote[string]
	left   int // seconds until the phase ends, to show
	shots  []shot
	round  int
	until  float64 // when the round ends, whatever the score
	winner string  // of the last round
}

func newSky(r rules) *sky {
	return &sky{rules: r, phase: lobby, seats: match.NewSeats[plane](Planes),
		count: match.Countdown{Need: 1, All: Planes, WaitMs: r.waitMs, ShortMs: r.shortMs}}
}

// name is who flies a plane, as the scores call them.
func name(s *seat) string {
	if s.Player() != "" {
		return s.Player()
	}
	return fmt.Sprint("AI ", s.N+1)
}

// enter gives a person a plane: their own if they come back, else a free one, else an AI player's as it flies.
func (k *sky) enter(now float64, id string, c *transport.Conn) (*seat, match.Entry) {
	s, how := k.seats.Enter(id)
	if how == match.Full {
		return nil, how
	}
	p := &s.State
	if p.c != nil {
		p.c.Close() // the newest connection counts
	}
	if how == match.New {
		p.x, p.y, p.a = start()
	}
	p.c, p.ready = c, false
	p.shots = match.Rate{PerSecond: shotsPerS}
	p.moves = match.Mover{Speed: speed * 1.05} // a client's clock may run a little fast
	if c != nil {                              // before its place: the SDK hands over the connection once it has joined
		send(c, map[string]any{"type": "joined", "playerId": id, "plane": s.N, "how": entries[how]})
	}
	k.place(now, s, p.x, p.y)
	return s, how
}

// leave gives the plane to an AI player, who keeps it for the person. Before the first round there is none: it is free.
func (k *sky) leave(id string) {
	k.vote.Leave(id)
	if k.round == 0 {
		k.seats.Remove(id)
	} else if s := k.seats.Leave(id); s != nil {
		k.pilot(s)
	}
}

// pilot sets a plane up for an AI player.
func (k *sky) pilot(s *seat) {
	s.State.c, s.State.shots = nil, match.Rate{PerSecond: aiShots, Burst: 1}
}

// place puts a plane somewhere, and tells the person who flies it.
func (k *sky) place(now float64, s *seat, x, y float64) {
	p := &s.State
	p.x, p.y = x, y
	p.moves.Place(now, match.Point{X: x, Y: y})
	k.tell(p)
}

// tell has the client go on from where the server has its plane.
func (k *sky) tell(p *plane) {
	if p.c == nil {
		return
	}
	p.placed++
	send(p.c, map[string]any{"type": "placed", "n": p.placed, "x": p.x, "y": p.y})
}

// fly takes where a client says its plane is. One that says too far is put where it can have come.
func (k *sky) fly(now float64, s *seat, m message) {
	p := &s.State
	if k.phase != flying || m.N != p.placed {
		return
	}
	at, ok := p.moves.Move(now, match.Point{X: clamp(m.X), Y: clamp(m.Y)})
	p.x, p.y, p.a = at.X, at.Y, m.A
	if !ok { // the check has it there already: a Place would give a cheat the room for lag again, each time
		k.tell(p)
	}
}

// shoot fires from where the server has the plane; too many shots are ignored.
func (k *sky) shoot(now float64, s *seat) {
	p := &s.State
	if k.phase == flying && p.shots.Allow(now) {
		k.shots = append(k.shots, shot{p.x, p.y, math.Cos(p.a) * shotSpeed, math.Sin(p.a) * shotSpeed, s, now + shotLife})
	}
}

// step moves the battle on by a tick; true when it is over.
func (k *sky) step(now float64) bool {
	people := k.seats.People()
	switch k.phase {
	case lobby:
		ready := 0
		for _, s := range k.seats.All() {
			if s.Player() != "" && s.State.ready {
				ready++
			}
		}
		var phase match.Phase
		if phase, k.left = k.count.Tick(now, people, ready); phase == match.Started {
			k.begin(now)
		}
	case flying:
		k.left = seconds(k.until - now)
		k.steer(now)
		k.hits(now)
		if best := k.best(); best.State.score >= k.goal || now >= k.until {
			k.winner, k.phase, k.shots = name(best), voting, nil
			k.vote = match.Vote[string]{Choices: []string{stop, again}, EndMs: now + k.voteMs}
		}
	case voting:
		k.left = seconds(k.vote.EndMs - now)
		won, over := k.vote.Tick(now, people)
		if over && won == stop {
			return true
		}
		if over {
			k.rest()
		}
	}
	return false
}

// begin starts a round: AI players take the free planes, and all start somewhere new.
func (k *sky) begin(now float64) {
	k.phase, k.until = flying, now+k.roundMs
	k.round++
	for _, s := range k.seats.Fill() {
		k.pilot(s)
	}
	for _, s := range k.seats.All() {
		x, y, a := start()
		s.State.score, s.State.a = 0, a
		k.place(now, s, x, y)
	}
}

// rest waits for the next round. Planes are no longer kept for those who did not come back.
func (k *sky) rest() {
	k.phase = lobby
	k.count.Reset()
	for _, s := range k.seats.All() {
		k.seats.Release(s.KeptFor())
		s.State.ready = false
	}
}

// steer has the AI players fly at the nearest plane, and shoot once it is ahead.
func (k *sky) steer(now float64) {
	const dt = tickMs / 1000
	for _, s := range k.seats.All() {
		if !s.AI() {
			continue
		}
		p := &s.State
		near, aim := math.Inf(1), p.a
		for _, other := range k.seats.All() {
			o := &other.State
			if far := math.Hypot(o.x-p.x, o.y-p.y); other != s && far < near {
				near, aim = far, math.Atan2(o.y-p.y, o.x-p.x)
			}
		}
		off := turn(p.a, aim)
		if near < shotSpeed*shotLife/1000 && math.Abs(off) < 0.15 {
			k.shoot(now, s)
		}
		if min(p.x, p.y, Size-p.x, Size-p.y) < margin { // back in, and not along the edge
			off = turn(p.a, math.Atan2(Size/2-p.y, Size/2-p.x))
		}
		p.a += min(max(off, -aiTurn*dt), aiTurn*dt)
		p.x, p.y = clamp(p.x+math.Cos(p.a)*aiSpeed*dt), clamp(p.y+math.Sin(p.a)*aiSpeed*dt)
	}
}

// hits moves the shots and counts those that take a plane, which starts again elsewhere.
func (k *sky) hits(now float64) {
	const dt = tickMs / 1000
	kept := k.shots[:0]
	for _, x := range k.shots {
		x.x, x.y = x.x+x.dx*dt, x.y+x.dy*dt
		var took *seat
		for _, s := range k.seats.All() {
			if s != x.by && math.Hypot(s.State.x-x.x, s.State.y-x.y) < hit {
				took = s
			}
		}
		if took != nil {
			x.by.State.score++
			at, y, a := start()
			took.State.a = a
			k.place(now, took, at, y)
		} else if now < x.until {
			kept = append(kept, x)
		}
	}
	k.shots = kept
}

// best is the plane with the most hits; of several, the first.
func (k *sky) best() *seat {
	all := k.seats.All()
	best := all[0]
	for _, s := range all {
		if s.State.score > best.State.score {
			best = s
		}
	}
	return best
}

// start is somewhere to begin, away from the edge.
func start() (x, y, a float64) {
	in := func() float64 { return margin + rand.Float64()*(Size-2*margin) } //nolint:gosec // a game's dice
	return in(), in(), rand.Float64() * 2 * math.Pi                         //nolint:gosec // a game's dice
}

// turn is how far to turn from a heading to another, the short way.
func turn(from, to float64) float64 { return math.Remainder(to-from, 2*math.Pi) }

func clamp(v float64) float64 { return min(max(v, 0), Size) }

func seconds(ms float64) int { return max(int(math.Ceil(ms/1000)), 0) }
