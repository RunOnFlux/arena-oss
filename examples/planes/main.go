// Command planes is a small air battle on FluxArena's framework (docs/framework.md): the second example, with what a match
// of a real game needs around its play, from framework/match. Six planes fly; AI players have those no person has, and a
// person who comes late takes one over as it flies. Start from examples/coins if this is your first game.
//
//   - A countdown starts a round, sooner once everyone there says ready.
//   - Clients move their own plane, as a fast game may want, so the server checks how far it came and how often it shoots.
//     A game whose server moves the players needs no such checks: see examples/coins.
//   - Who loses the connection gets their plane back, with its score; an AI player flies it meanwhile.
//   - After a round people vote whether to fly again.
//
// sky.go has the rules, this file the connections. The messages are JSON. A player sends the Web SDK's join, then
//
//	{"type":"ready"}                          to start sooner
//	{"type":"fly","n":..,"x":..,"y":..,"a":..} where its plane is, 20 times a second; n is the last placed's
//	{"type":"shoot"}
//	{"type":"vote","choice":"again"}          or "stop"
//	{"type":"ping"}                           when it has nothing else to say
//
// and gets joined (its plane's number, and how it got it), placed (the server put the plane somewhere), state twenty times a
// second, and ended.
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/framework/match"
	"github.com/runonflux/arena-oss/framework/netcode"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

// ports are the game's own as an image; as server code it takes those FluxArena gives it. One for each match at once.
var ports = []int{7001, 7002, 7003, 7004, 7005}

// message is what a client sends.
type message struct {
	Type     string  `json:"type"`
	MatchID  string  `json:"matchId"`
	PlayerID string  `json:"playerId"`
	Seat     string  `json:"seat"`
	N        int     `json:"n"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	A        float64 `json:"a"`
	Choice   string  `json:"choice"`
}

// state is the whole battle, sent each tick.
type state struct {
	Type   string         `json:"type"`
	At     float64        `json:"at"` // ms since the match began
	Phase  string         `json:"phase"`
	Left   int            `json:"left"` // seconds
	Winner string         `json:"winner,omitempty"`
	Planes []planeState   `json:"planes"`
	Shots  [][2]float64   `json:"shots"`
	Votes  map[string]int `json:"votes,omitempty"`
}

type planeState struct {
	N     int     `json:"n"`
	Name  string  `json:"name"`
	AI    bool    `json:"ai,omitempty"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	A     float64 `json:"a"`
	Score int     `json:"score"`
}

// battle is one match. Everything a match has is in here, so two matches never share anything.
type battle struct {
	match *slot.Match
	start time.Time

	mu   sync.Mutex
	sky  *sky
	over bool
}

// newBattle starts a match.
func newBattle(m *slot.Match, r rules) slot.MatchHandler {
	b := &battle{match: m, start: time.Now(), sky: newSky(r)}
	ctx, stop := context.WithCancel(context.Background())
	go func() { <-m.Done(); stop() }()
	ticks := netcode.Ticker{StepMs: tickMs}
	go m.Do(func() { ticks.Run(ctx, func(int) { b.tick() }) }) // in Do, a panic ends this match and no other
	return b
}

// now is the match's time.
func (b *battle) now() float64 { return float64(time.Since(b.start)) / float64(time.Millisecond) }

// Ended tells the players who won.
func (b *battle) Ended(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.over = true
	// What FluxArena reads of a match (docs/game-server.md, Results): the people's scores of the last round. AI players are no
	// players of the match, so they are in data, which is the game's own.
	players, scores := []any{}, map[string]any{}
	for _, s := range b.sky.seats.All() {
		if s.Player() == "" && !s.AI() {
			continue
		}
		scores[name(s)] = s.State.score
		if s.Player() != "" {
			players = append(players, map[string]any{"playerId": s.Player(), "score": s.State.score})
		}
		if c := s.State.c; c != nil {
			send(c, map[string]any{"type": "ended", "reason": reason, "winner": b.sky.winner})
			c.Close()
		}
	}
	b.match.SetResults(map[string]any{"players": players,
		"data": map[string]any{"winner": b.sky.winner, "rounds": b.sky.round, "scores": scores}})
}

// PlayerKicked gives a kicked player's plane to an AI player, tells them and hangs up.
func (b *battle) PlayerKicked(id, _ string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sky.seats.Of(id)
	if b.over || s == nil {
		return
	}
	if c := s.State.c; c != nil {
		send(c, map[string]any{"type": "ended", "reason": slot.Kicked})
		c.Close()
	}
	b.sky.leave(id)
	b.endIfEmpty()
}

func (b *battle) tick() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over {
		return
	}
	now := b.now()
	if b.sky.step(now) {
		b.over = true
		b.match.End("won", nil)
		return
	}
	all, _ := json.Marshal(b.sky.state(now))
	for _, s := range b.sky.seats.All() {
		if s.State.c != nil {
			_ = s.State.c.SendLatest(all)
		}
	}
}

func (k *sky) state(now float64) state {
	st := state{Type: "state", At: now, Phase: k.phase, Left: k.left, Winner: k.winner, Shots: [][2]float64{}}
	for _, s := range k.seats.All() {
		if s.Player() != "" || s.AI() {
			st.Planes = append(st.Planes, planeState{s.N, name(s), s.AI(), s.State.x, s.State.y, s.State.a, s.State.score})
		}
	}
	for _, x := range k.shots {
		st.Shots = append(st.Shots, [2]float64{x.x, x.y})
	}
	if k.phase == voting {
		n := k.vote.Count()
		st.Votes = map[string]int{stop: n[0], again: n[1]}
	}
	return st
}

// session is one connection, from its join to its end.
func session(ctx context.Context, s *slot.Slot, c *transport.Conn) {
	defer c.Close()
	first, err := receive(ctx, c)
	if err != nil {
		return
	}
	m, err := s.Join(ctx, first.MatchID, first.PlayerID, first.Seat)
	if err != nil {
		send(c, map[string]any{"type": "refused", "reason": slot.Reason(err)})
		return
	}
	c.Admit()
	m.Do(func() { m.Handler().(*battle).play(ctx, first.PlayerID, c) })
}

// play is a player's part of the battle.
func (b *battle) play(ctx context.Context, id string, c *transport.Conn) {
	s, refused := b.enter(id, c)
	if s == nil {
		send(c, map[string]any{"type": "refused", "reason": refused})
		return
	}
	defer b.leave(id, s, c)
	for {
		m, err := receive(ctx, c)
		if err != nil {
			return
		}
		b.take(id, s, c, m)
	}
}

func (b *battle) enter(id string, c *transport.Conn) (s *seat, refused string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.over:
		return nil, slot.NoMatch
	case b.match.Kicked(id):
		return nil, slot.Kicked
	}
	s, how := b.sky.enter(b.now(), id, c)
	if how == match.Full { // the queue takes more players than there are planes
		return nil, "full"
	}
	return s, ""
}

// take is one message of a player.
func (b *battle) take(id string, s *seat, c *transport.Conn, m message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over || s.State.c != c { // over, or on a newer connection
		return
	}
	switch m.Type {
	case "ready":
		s.State.ready = true
	case "fly":
		b.sky.fly(b.now(), s, m)
	case "shoot":
		b.sky.shoot(b.now(), s)
	case "vote":
		if b.sky.phase == voting {
			b.sky.vote.Cast(id, m.Choice)
		}
	}
}

func (b *battle) leave(id string, s *seat, c *transport.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over || s.State.c != c {
		return
	}
	b.sky.leave(id)
	b.match.Leave(id, "")
	b.endIfEmpty()
}

func (b *battle) endIfEmpty() {
	if b.sky.seats.People() == 0 { // AI players alone would hold the server for nobody
		b.over = true
		b.match.End("everyone_left", nil)
	}
}

func receive(ctx context.Context, c *transport.Conn) (message, error) {
	m, err := c.Receive(ctx)
	if err != nil {
		return message{}, err
	}
	var msg message
	return msg, json.Unmarshal(m.Data, &msg)
}

func send(c *transport.Conn, m any) {
	b, _ := json.Marshal(m)
	_ = c.Send(b)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, slot.Env(), theRules); err != nil {
		log.Fatal(err) //nolint:gocritic // stop only frees the signal
	}
}

func run(ctx context.Context, env slot.Environment, r rules) error {
	s := slot.NewPerMatch(slot.Options{AgentURL: env.AgentURL, SDK: "planes/2", Kicks: true}, func(m *slot.Match) slot.MatchHandler { return newBattle(m, r) })
	certs := slotcert.New(slotcert.Options{Dir: filepath.Join(env.Volume, ".arena", "tls")})
	go certs.Watch(ctx)
	l, err := transport.ListenAll(transport.Options{Certs: certs}, env.Ports(ports...)...)
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			go session(context.Background(), s, c)
		}
	}()
	return s.Run(ctx)
}
