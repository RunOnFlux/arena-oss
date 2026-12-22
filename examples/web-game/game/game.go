// Package game is FluxArena's sample web game: players move dots in a shared field from a browser. It is a server on
// FluxArena's framework (docs/framework.md), with its own rules and protocol, to read from top to bottom:
//
//   - framework/slot runs the Arena Contract at level 1 and tells the game when a match starts and ends;
//   - framework/transport serves the one container port (7001) to players by WebTransport, WebSocket and TLS;
//   - framework/slotcert keeps the slot's certificate, which the agent writes to /data/.arena/tls and changes;
//   - this file is the game: it admits each player whose seat the agent accepts, moves the dots TickHz times a second
//     and sends every player the field, and ends the match when every player has left.
//
// Players speak the web game's own protocol (package wire, README.md); the page in web/ is its client.
package game

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/examples/web-game/wire"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

// The game's fixed settings. Its container port is part of the image, as any game's is: the build declares it
// (Architecture › Build settings), fleet maps it to a public port, and players learn that one from their assignment.
const (
	allocationWait = 30                    // seconds per long-poll, as in the contract's examples
	retryEvery     = time.Second           // while the agent is not reachable yet
	tickEvery      = 50 * time.Millisecond // 20 ticks a second: each moves the dots and sends the field
	idleAfter      = 10 * time.Second      // a player silent this long has left (the page pings every second)
	goodbye        = time.Second           // for the players to be told the end, before it is reported

	// The field, in the game's units, and how far a dot moves in a second with its input held.
	fieldWidth  = 800
	fieldHeight = 600
	speed       = 240.0
)

// Path is where players connect by WebSocket and by WebTransport (tcp-tls has no path).
const Path = transport.DefaultPath

// Config is what the image's main sets (examples/web-game: AGENT_URL, port 7001, /data/.arena/tls); tests set other
// ports and shorter times. Zero values take the defaults above.
type Config struct {
	// AgentURL is the agent's API.
	AgentURL string
	// Port is the container port, served on TCP (WebSocket, TLS) and UDP (WebTransport), on every interface.
	Port int
	// TLSDir holds the slot certificate the agent writes (framework/slotcert).
	TLSDir string
	Log    *slog.Logger
	// TickEvery is the time between two states (50 ms); IdleAfter how long a silent player stays (10 s);
	// AllocationWait the seconds of each long-poll (30); RetryEvery the wait while the agent is not reachable yet (1 s).
	TickEvery      time.Duration
	IdleAfter      time.Duration
	AllocationWait int
	RetryEvery     time.Duration
	// NextCertAfter is how long cert.next.pem exists before it is served (24 h); CertPoll how often the folder is
	// read (1 s).
	NextCertAfter time.Duration
	CertPoll      time.Duration
}

type game struct {
	cfg  Config
	slot *slot.Slot

	mu   sync.Mutex
	room *room // the match being played, nil between matches
}

// room is one match: its players and their dots.
type room struct {
	match   *slot.Match
	players map[string]*player // admitted, by player ID
	tick    int64
	left    map[string]wire.Dot // where each player who left was, so one who rejoins gets their dot back
}

// player is an admitted player, guarded by game.mu.
type player struct {
	id     string
	x, y   float64
	dx, dy float64 // the input held
	c      *transport.Conn
}

// Run plays matches until the agent says to stop or ctx ends; it returns the exit code the process should end with.
func Run(ctx context.Context, cfg Config) (int, error) {
	if cfg.AgentURL == "" {
		return 1, errors.New("AGENT_URL is not set: the game runs beside the agent, whose address fleet sets there")
	}
	cfg.TickEvery = or(cfg.TickEvery, tickEvery)
	cfg.IdleAfter = or(cfg.IdleAfter, idleAfter)
	cfg.RetryEvery = or(cfg.RetryEvery, retryEvery)
	g := &game{cfg: cfg}
	// The page asks again when the match is not here yet, so a player who comes early is not held for long.
	g.slot = slot.New(slot.Options{AgentURL: cfg.AgentURL, SDK: "web-game/1.2", RetryEvery: cfg.RetryEvery, EarlyJoinWait: cfg.RetryEvery,
		PollWait: time.Duration(or(cfg.AllocationWait, allocationWait)) * time.Second, Log: cfg.Log}, g)

	// Listen before the hello: the platform checks the port once the game is ready.
	certCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	certs := slotcert.New(slotcert.Options{Dir: cfg.TLSDir, NextAfter: cfg.NextCertAfter, Poll: cfg.CertPoll, Log: cfg.Log})
	go certs.Watch(certCtx)
	l, err := transport.Listen(transport.Options{Port: cfg.Port, Path: Path, Certs: certs, Log: cfg.Log,
		Limits: transport.Limits{MaxMessage: wire.MaxSize, Idle: cfg.IdleAfter}})
	if err != nil {
		return 1, err
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept(certCtx)
			if err != nil {
				return
			}
			go g.session(certCtx, c)
		}
	}()

	if err := g.slot.Run(ctx); err != nil {
		return 1, err
	}
	return 0, nil
}

// MatchStarted opens the field and starts its ticks.
func (g *game) MatchStarted(m *slot.Match) {
	g.mu.Lock()
	g.room = &room{match: m, players: map[string]*player{}, left: map[string]wire.Dot{}}
	r := g.room
	g.mu.Unlock()
	g.cfg.Log.Info("match", "id", m.MatchId, "players", len(m.MatchContext.Players), "publicPort", m.Port)
	go func() {
		tick := time.NewTicker(g.cfg.TickEvery)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				g.step(r)
			case <-m.Done():
				return
			}
		}
	}()
}

// MatchEnded tells every player, hangs up, and gives them a moment to hear it.
func (g *game) MatchEnded(m *slot.Match, reason string) {
	g.mu.Lock()
	r := g.room
	g.room = nil
	m.SetResults(map[string]any{"playersAtEnd": len(r.players)})
	g.mu.Unlock()
	late := time.After(goodbye)
	for _, p := range r.players { // nothing changes them once the room is closed
		send(p.c, wire.Message{Type: wire.Ended, MatchID: m.MatchId, Reason: reason})
		p.c.Close()
	}
	for _, p := range r.players {
		select {
		case <-p.c.Done():
		case <-late:
			return
		}
	}
}

// SeatGiven tells the players who is coming: a late joiner, or a player rejoining. The player itself is admitted as any
// other, by its seat.
func (g *game) SeatGiven(m *slot.Match, p agentapi.Player, rejoin bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room == nil || g.room.match != m {
		return
	}
	for _, to := range g.room.players {
		send(to.c, wire.Message{Type: wire.Seat, MatchID: m.MatchId, PlayerID: p.PlayerId, Rejoin: rejoin})
	}
}

// step is one tick: every dot moves by its player's input, and every player gets the field.
func (g *game) step(r *room) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r.tick++
	move := speed * g.cfg.TickEvery.Seconds()
	dots := make([]wire.Dot, 0, len(r.players))
	for _, p := range r.players {
		p.x = min(max(p.x+p.dx*move, 0), fieldWidth)
		p.y = min(max(p.y+p.dy*move, 0), fieldHeight)
		dots = append(dots, wire.Dot{ID: p.id, X: p.x, Y: p.y})
	}
	slices.SortFunc(dots, func(a, b wire.Dot) int { return strings.Compare(a.ID, b.ID) })
	state := wire.Encode(wire.Message{Type: wire.State, Tick: r.tick, Dots: dots})
	for _, p := range r.players {
		_ = p.c.SendLatest(state) // a slow player gets the newest, and one who is gone leaves in session
	}
}

// session serves one player's connection, from its join to its leaving or the match's end.
func (g *game) session(ctx context.Context, c *transport.Conn) {
	defer c.Close()
	first, err := receive(ctx, c)
	if err != nil {
		return
	}
	if first.Type != wire.Join {
		send(c, wire.Message{Type: wire.Refused, Reason: wire.NotJoined})
		return
	}
	p, err := g.join(ctx, first, c)
	if err != nil {
		reason := wire.NoMatch
		if refused := (*slot.Refused)(nil); errors.As(err, &refused) {
			reason = refused.Reason
		}
		g.cfg.Log.Info("player refused", "player", first.PlayerID, "reason", reason)
		send(c, wire.Message{Type: wire.Refused, MatchID: first.MatchID, Reason: reason})
		return
	}
	defer g.leave(p)
	for {
		m, err := receive(ctx, c)
		if err != nil { // hung up, silent too long, or the match is over
			return
		}
		switch m.Type {
		case wire.Input:
			g.mu.Lock()
			p.dx, p.dy = min(max(m.DX, -1), 1), min(max(m.DY, -1), 1)
			g.mu.Unlock()
		case wire.Ping:
			send(c, wire.Message{Type: wire.Pong, T: m.T})
		}
	}
}

// join asks the agent whether the player's seat is good, and puts the player's dot in the field.
func (g *game) join(ctx context.Context, msg wire.Message, c *transport.Conn) (*player, error) {
	m, err := g.slot.Join(ctx, msg.MatchID, msg.PlayerID, msg.Seat)
	if err != nil {
		return nil, err
	}
	c.Admit()
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.room
	if r == nil || r.match != m { // the match ended meanwhile
		return nil, &slot.Refused{Reason: wire.NoMatch}
	}
	p := &player{id: msg.PlayerID, c: c, x: rand.Float64() * fieldWidth, y: rand.Float64() * fieldHeight} //nolint:gosec // a dot's place, not a secret
	if old := r.players[p.id]; old != nil {                                                               // a page reloaded before its old connection was noticed gone
		p.x, p.y = old.x, old.y
		old.c.Close()
	} else if d, ok := r.left[p.id]; ok { // back after leaving: the dot where it was
		p.x, p.y = d.X, d.Y
		delete(r.left, p.id)
	}
	// The answer is queued before the player is in the field, so it comes before the first state.
	send(c, wire.Message{Type: wire.Joined, MatchID: m.MatchId, PlayerID: p.id, Width: fieldWidth, Height: fieldHeight,
		TickHz: int(time.Second / g.cfg.TickEvery)})
	r.players[p.id] = p
	g.cfg.Log.Info("player joined", "player", p.id, "transport", c.Transport())
	return p, nil
}

// leave removes a player who hung up or fell silent, and ends the match when nobody is left.
func (g *game) leave(p *player) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.room
	if r == nil || r.players[p.id] != p { // the match is over, or the player is on a new connection
		return
	}
	delete(r.players, p.id)
	r.left[p.id] = wire.Dot{ID: p.id, X: p.x, Y: p.y}
	g.cfg.Log.Info("player left", "player", p.id)
	r.match.Leave(p.id, "")
	if len(r.players) == 0 {
		r.match.End("", nil)
	}
}

func receive(ctx context.Context, c *transport.Conn) (wire.Message, error) {
	m, err := c.Receive(ctx)
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(m.Data)
}

// send queues a message; a player who can't take it is dropped, and leaves in session.
func send(c *transport.Conn, m wire.Message) { _ = c.Send(wire.Encode(m)) }

func or[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}
