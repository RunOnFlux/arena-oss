// Command coins is a small whole game on FluxArena's framework (docs/framework.md), to copy and start from: players race
// for coins, and the first to Goal wins. Everything a server needs is in this file; `arena deploy --upload
// ./examples/coins` runs it on FluxArena, with no image.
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
	Port   = 7001
	Goal   = 5     // coins to win
	Size   = 100.0 // the field is Size by Size
	step   = 2.0   // how far a player moves in a tick
	reach  = 3.0   // how close takes the coin
	tickMs = 50
)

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

type game struct {
	mu      sync.Mutex
	match   *slot.Match
	players map[string]*player
	coin    point
	winner  string
}

func somewhere() point { return point{rand.Float64() * Size, rand.Float64() * Size} } //nolint:gosec // a game's dice

func (g *game) MatchStarted(m *slot.Match) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.match, g.players, g.coin, g.winner = m, map[string]*player{}, somewhere(), ""
	ctx, stop := context.WithCancel(context.Background())
	go func() { <-m.Done(); stop() }()
	ticks := netcode.Ticker{StepMs: tickMs}
	go ticks.Run(ctx, func(int) { g.tick(m) })
}

func (g *game) MatchEnded(m *slot.Match, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	coins := map[string]any{}
	for _, p := range g.players {
		coins[p.ID] = p.Coins
		if p.c != nil {
			send(p.c, message{Type: "ended", Reason: reason, Winner: g.winner})
			p.c.Close()
		}
	}
	m.SetResults(map[string]any{"winner": g.winner, "coins": coins})
	g.match = nil
}

// tick moves everyone toward where they are going, hands out the coin, and sends the state.
func (g *game) tick(m *slot.Match) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.match != m || g.winner != "" {
		return
	}
	state := message{Type: "state", Coin: &g.coin}
	for _, p := range g.players {
		dx, dy := p.to.X-p.At.X, p.to.Y-p.At.Y
		if far := math.Hypot(dx, dy); far > step {
			dx, dy = dx/far*step, dy/far*step
		}
		p.At = point{p.At.X + dx, p.At.Y + dy}
		if math.Hypot(p.At.X-g.coin.X, p.At.Y-g.coin.Y) < reach {
			p.Coins++
			g.coin = somewhere()
		}
		if p.Coins == Goal && g.winner == "" {
			g.winner = p.ID
		}
		state.Players = append(state.Players, p)
	}
	slices.SortFunc(state.Players, func(a, b *player) int { return strings.Compare(a.ID, b.ID) })
	b, _ := json.Marshal(state)
	for _, p := range g.players {
		if p.c != nil {
			_ = p.c.SendLatest(b)
		}
	}
	if g.winner != "" {
		m.End("won", nil)
	}
}

// session is one connection, from its join to its end.
func (g *game) session(ctx context.Context, s *slot.Slot, c *transport.Conn) {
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
	p := g.enter(m, first.PlayerID, c)
	if p == nil {
		send(c, message{Type: "refused", Reason: slot.NoMatch})
		return
	}
	for {
		msg, err := receive(ctx, c)
		if err != nil {
			g.leave(m, p, c)
			return
		}
		if msg.Type == "move" {
			g.mu.Lock()
			p.to = point{min(max(msg.X, 0), Size), min(max(msg.Y, 0), Size)}
			g.mu.Unlock()
		}
	}
}

func (g *game) enter(m *slot.Match, id string, c *transport.Conn) *player {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.match != m {
		return nil
	}
	p := g.players[id]
	if p == nil {
		at := somewhere()
		p = &player{ID: id, At: at, to: at}
		g.players[id] = p
	}
	if p.c != nil {
		p.c.Close() // the newest connection counts
	}
	p.c = c
	send(c, message{Type: "joined", PlayerID: id})
	return p
}

func (g *game) leave(m *slot.Match, p *player, c *transport.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.match != m || p.c != c {
		return
	}
	p.c = nil
	m.Leave(p.ID, "")
	for _, other := range g.players {
		if other.c != nil {
			return
		}
	}
	m.End("everyone_left", nil)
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
	g := &game{}
	s := slot.New(slot.Options{AgentURL: env.AgentURL, SDK: "coins/1"}, g)
	certs := slotcert.New(slotcert.Options{Dir: filepath.Join(env.Volume, ".arena", "tls")})
	go certs.Watch(ctx)
	l, err := transport.Listen(transport.Options{Port: env.Port(Port), Certs: certs})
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
			go g.session(context.Background(), s, c)
		}
	}()
	return s.Run(ctx)
}
