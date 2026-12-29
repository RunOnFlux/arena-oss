// Command coins is a small whole game on FluxArena's framework (docs/framework.md), to copy and start from: players race
// for coins, and the first to Goal wins. Everything a server needs is in this file; `arena deploy --upload
// ./examples/coins` runs it on FluxArena, with no image. A server plays up to five matches at once, each in a race of its
// own.
//
// Its messages are JSON. A player sends the Web SDK's join, then {"type":"move","x":..,"y":..} with where to go, and gets
// {"type":"state",...} twenty times a second and {"type":"ended","winner":".."} at the end.
package main

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/runonflux/arena-oss/framework/netcode"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

// The rules.
const (
	Goal   = 5     // coins to win
	Size   = 100.0 // the field is Size by Size
	step   = 2.0   // how far a player moves in a tick
	reach  = 3.0   // how close takes the coin
	tickMs = 50
)

// ports are the game's own as an image; as server code it takes those FluxArena gives it. One for each match at once.
var ports = []int{7001, 7002, 7003, 7004, 7005}

type message struct {
	Type     string    `json:"type"`
	MatchID  string    `json:"matchId,omitempty"`
	PlayerID string    `json:"playerId,omitempty"`
	Seat     string    `json:"seat,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Winner   string    `json:"winner,omitempty"`
	X        float64   `json:"x,omitempty"`
	Y        float64   `json:"y,omitempty"`
	Coin     *point    `json:"coin,omitempty"`
	Players  []*player `json:"players,omitempty"`
}

type point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type player struct {
	ID    string `json:"id"`
	At    point  `json:"at"`
	Coins int    `json:"coins"`
	to    point
	c     *transport.Conn // nil while away: a player who comes back has their coins
}

// race is one match. Everything a match has is in here, so two matches never share anything.
type race struct {
	match *slot.Match

	mu      sync.Mutex
	players map[string]*player
	coin    point
	winner  string
	over    bool
}

func somewhere() point { return point{rand.Float64() * Size, rand.Float64() * Size} } //nolint:gosec // a game's dice

// newRace starts a match.
func newRace(m *slot.Match) slot.MatchHandler {
	r := &race{match: m, players: map[string]*player{}, coin: somewhere()}
	ctx, stop := context.WithCancel(context.Background())
	go func() { <-m.Done(); stop() }()
	ticks := netcode.Ticker{StepMs: tickMs}
	go m.Do(func() { ticks.Run(ctx, func(int) { r.tick() }) }) // in Do, a panic ends this match and no other
	return r
}

// Ended tells the players who won.
func (r *race) Ended(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
	// What FluxArena reads of a match (docs/game-server.md, Results): the scores, and, when somebody won, the places. A
	// leaderboard of match wins counts the first ones.
	var results []any
	for _, p := range r.players {
		one := map[string]any{"playerId": p.ID, "score": p.Coins}
		if r.winner != "" {
			place := 1
			for _, other := range r.players {
				if other.Coins > p.Coins {
					place++
				}
			}
			one["place"] = place
		}
		results = append(results, one)
		if p.c != nil {
			send(p.c, message{Type: "ended", Reason: reason, Winner: r.winner})
			p.c.Close()
		}
	}
	r.match.SetResults(map[string]any{"players": results})
}

// PlayerKicked removes a player whom you kicked in the console: told, hung up on, and out of the results.
func (r *race) PlayerKicked(id, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.players[id]
	if p == nil {
		return
	}
	delete(r.players, id)
	if p.c != nil {
		send(p.c, message{Type: "ended", Reason: slot.Kicked})
		p.c.Close()
	}
	r.endIfEmpty()
}

// tick moves everyone toward where they are going, hands out the coin, and sends the state.
func (r *race) tick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over || r.winner != "" {
		return
	}
	state := message{Type: "state", Coin: &r.coin}
	for _, p := range r.players {
		dx, dy := p.to.X-p.At.X, p.to.Y-p.At.Y
		if far := math.Hypot(dx, dy); far > step {
			dx, dy = dx/far*step, dy/far*step
		}
		p.At = point{p.At.X + dx, p.At.Y + dy}
		if math.Hypot(p.At.X-r.coin.X, p.At.Y-r.coin.Y) < reach {
			p.Coins++
			r.coin = somewhere()
		}
		if p.Coins == Goal && r.winner == "" {
			r.winner = p.ID
		}
		state.Players = append(state.Players, p)
	}
	slices.SortFunc(state.Players, func(a, b *player) int { return strings.Compare(a.ID, b.ID) })
	b, _ := json.Marshal(state)
	for _, p := range r.players {
		if p.c != nil {
			_ = p.c.SendLatest(b)
		}
	}
	if r.winner != "" {
		r.match.End("won", nil)
	}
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
		send(c, message{Type: "refused", Reason: slot.Reason(err)})
		return
	}
	c.Admit()
	m.Do(func() { m.Handler().(*race).play(ctx, first.PlayerID, c) })
}

// play is a player's part of the race.
func (r *race) play(ctx context.Context, id string, c *transport.Conn) {
	p := r.enter(id, c)
	if p == nil {
		send(c, message{Type: "refused", Reason: slot.NoMatch})
		return
	}
	for {
		msg, err := receive(ctx, c)
		if err != nil {
			r.leave(p, c)
			return
		}
		if msg.Type == "move" {
			r.mu.Lock()
			p.to = point{min(max(msg.X, 0), Size), min(max(msg.Y, 0), Size)}
			r.mu.Unlock()
		}
	}
}

func (r *race) enter(id string, c *transport.Conn) *player {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over || r.match.Kicked(id) {
		return nil
	}
	p := r.players[id]
	if p == nil {
		at := somewhere()
		p = &player{ID: id, At: at, to: at}
		r.players[id] = p
	}
	if p.c != nil {
		p.c.Close() // the newest connection counts
	}
	p.c = c
	send(c, message{Type: "joined", PlayerID: id})
	return p
}

func (r *race) leave(p *player, c *transport.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over || p.c != c {
		return
	}
	p.c = nil
	r.match.Leave(p.ID, "")
	r.endIfEmpty()
}

// endIfEmpty ends the match when nobody is connected.
func (r *race) endIfEmpty() {
	for _, other := range r.players {
		if other.c != nil {
			return
		}
	}
	r.match.End("everyone_left", nil)
}

func receive(ctx context.Context, c *transport.Conn) (message, error) {
	m, err := c.Receive(ctx)
	if err != nil {
		return message{}, err
	}
	var msg message
	return msg, json.Unmarshal(m.Data, &msg)
}

func send(c *transport.Conn, m message) {
	b, _ := json.Marshal(m)
	_ = c.Send(b)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, slot.Env()); err != nil {
		log.Fatal(err) //nolint:gocritic // stop only frees the signal
	}
}

func run(ctx context.Context, env slot.Environment) error {
	s := slot.NewPerMatch(slot.Options{AgentURL: env.AgentURL, SDK: "coins/3", Kicks: true}, newRace)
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
