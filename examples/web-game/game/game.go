// Package game is FluxArena's sample web game: players move dots in a shared field from a browser. It is a server on
// FluxArena's framework (docs/framework.md), with its own rules and protocol, to read from top to bottom:
//
//   - framework/slot runs the Arena Contract at level 1 and makes a room for each match, up to five at once;
//   - framework/transport serves the container ports (7001 to 7005, one for each match) to players by WebTransport,
//     WebSocket and TLS;
//   - framework/slotcert keeps the slot's certificate, which the agent writes to /data/.arena/tls and changes;
//   - this file is the game: it admits each player whose seat the agent accepts, moves a room's dots TickHz times a
//     second and sends its players the field, and ends the match when every player has left.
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
	"sync/atomic"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/examples/web-game/wire"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

// The game's fixed settings. Its container ports are part of the image, as any game's are: the build declares them
// (Architecture › Build settings), fleet maps each to a public port, and players learn theirs from their assignment.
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

// Config is what the image's main sets (examples/web-game: AGENT_URL, ports 7001 to 7005, /data/.arena/tls); tests set other
// ports and shorter times. Zero values take the defaults above.
type Config struct {
	// AgentURL is the agent's API.
	AgentURL string
	// Ports are the container ports, each served on TCP (WebSocket, TLS) and UDP (WebTransport), on every interface.
	Ports []int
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
	// slowest is the longest tick of any room since the last heartbeat, in microseconds.
	slowest atomic.Int64
}

// tickMs is the longest tick since it was last asked, for the heartbeat.
func (g *game) tickMs() float32 {
	return float32(g.slowest.Swap(0)) / float32(time.Millisecond/time.Microsecond)
}

// took notes a tick's length.
func (g *game) took(d time.Duration) {
	for us := d.Microseconds(); ; {
		if was := g.slowest.Load(); us <= was || g.slowest.CompareAndSwap(was, us) {
			return
		}
	}
}

// ticks is how a room's ticks went, which its end logs: whether the server keeps up with the matches it holds.
type ticks struct {
	count, late   int           // late: those that began half a tick or more after their time
	slowest, most time.Duration // the longest tick, and the most one began after its time
}

func (t *ticks) add(took, behind, every time.Duration) {
	t.count++
	t.slowest, t.most = max(t.slowest, took), max(t.most, behind)
	if behind >= every/2 {
		t.late++
	}
}

// room is one match: its players and their dots. Rooms share nothing but the configuration.
type room struct {
	cfg   Config
	match *slot.Match

	mu      sync.Mutex
	over    bool
	players map[string]*player // admitted, by player ID
	tick    int64
	left    map[string]wire.Dot // where each player who left was, so one who rejoins gets their dot back
}

// player is an admitted player, guarded by room.mu.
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
	g.slot = slot.NewPerMatch(slot.Options{AgentURL: cfg.AgentURL, SDK: "web-game/1.6", Kicks: true, RetryEvery: cfg.RetryEvery, EarlyJoinWait: cfg.RetryEvery,
		PollWait: time.Duration(or(cfg.AllocationWait, allocationWait)) * time.Second, TickMs: g.tickMs, Log: cfg.Log}, g.newRoom)

	// Listen before the hello: the platform checks the ports once the game is ready.
	certCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	certs := slotcert.New(slotcert.Options{Dir: cfg.TLSDir, NextAfter: cfg.NextCertAfter, Poll: cfg.CertPoll, Log: cfg.Log})
	go certs.Watch(certCtx)
	l, err := transport.ListenAll(transport.Options{Path: Path, Certs: certs, Log: cfg.Log,
		Limits: transport.Limits{MaxMessage: wire.MaxSize, Idle: cfg.IdleAfter}}, cfg.Ports...)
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

// newRoom opens a match's field and starts its ticks.
func (g *game) newRoom(m *slot.Match) slot.MatchHandler {
	r := &room{cfg: g.cfg, match: m, players: map[string]*player{}, left: map[string]wire.Dot{}}
	m.Log().Info("match", "id", m.MatchId, "players", len(m.MatchContext.Players), "publicPort", m.Port)
	go m.Do(func() { // in Do, a panic ends this match and no other
		tick := time.NewTicker(r.cfg.TickEvery)
		defer tick.Stop()
		var t ticks
		for last := time.Now(); ; {
			select {
			case <-tick.C:
				began := time.Now()
				r.step()
				took := time.Since(began)
				g.took(took)
				t.add(took, began.Sub(last)-r.cfg.TickEvery, r.cfg.TickEvery)
				last = began
			case <-m.Done():
				m.Log().Info("ticks", "count", t.count, "late", t.late, "slowest", t.slowest, "mostBehind", t.most)
				return
			}
		}
	})
	return r
}

// Ended tells every player, hangs up, and gives them a moment to hear it.
func (r *room) Ended(reason string) {
	late := time.After(goodbye)
	for _, p := range r.close() { // nothing changes them once the room is closed
		send(p.c, wire.Message{Type: wire.Ended, MatchID: r.match.MatchId, Reason: reason})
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

// close lets nobody in or out any more, and answers who was in.
func (r *room) close() map[string]*player {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
	players := make([]any, 0, len(r.players))
	for id := range r.players {
		players = append(players, map[string]any{"playerId": id})
	}
	r.match.SetResults(map[string]any{"players": players, "data": map[string]any{"playersAtEnd": len(r.players)}})
	return r.players
}

// SeatGiven tells the players who is coming: a late joiner, or a player rejoining. The player itself is admitted as any
// other, by its seat.
func (r *room) SeatGiven(p agentapi.Player, rejoin bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over {
		return
	}
	for _, to := range r.players {
		send(to.c, wire.Message{Type: wire.Seat, MatchID: r.match.MatchId, PlayerID: p.PlayerId, Rejoin: rejoin})
	}
}

// PlayerKicked removes a player whom the studio kicked: told, hung up on, and with no dot to come back to.
func (r *room) PlayerKicked(id, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.left, id)
	p := r.players[id]
	if r.over || p == nil {
		return
	}
	delete(r.players, id)
	r.match.Log().Info("player kicked", "player", id)
	send(p.c, wire.Message{Type: wire.Kicked, MatchID: r.match.MatchId, Reason: reason})
	p.c.Close()
	if len(r.players) == 0 {
		r.match.End("", nil)
	}
}

// step is one tick: every dot moves by its player's input, and every player gets the field.
func (r *room) step() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over {
		return
	}
	r.tick++
	move := speed * r.cfg.TickEvery.Seconds()
	dots := make([]wire.Dot, 0, len(r.players))
	for _, p := range r.players {
		p.x = min(max(p.x+p.dx*move, 0), fieldWidth)
		p.y = min(max(p.y+p.dy*move, 0), fieldHeight)
		dots = append(dots, wire.Dot{ID: p.id, X: p.x, Y: p.y})
	}
	slices.SortFunc(dots, func(a, b wire.Dot) int { return strings.Compare(a.ID, b.ID) })
	state := wire.Encode(wire.Message{Type: wire.State, Tick: r.tick, Dots: dots})
	for _, p := range r.players {
		_ = p.c.SendLatest(state) // a slow player gets the newest, and one who is gone leaves in play
	}
}

// session serves one player's connection: their match is the one their seat is for, whichever port they came in on.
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
	m, err := g.slot.Join(ctx, first.MatchID, first.PlayerID, first.Seat)
	if err != nil {
		reason := wire.NoMatch
		if refused := (*slot.Refused)(nil); errors.As(err, &refused) {
			reason = refused.Reason
		}
		g.refuse(c, first, reason)
		return
	}
	c.Admit()
	m.Do(func() {
		if r := m.Handler().(*room); !r.play(ctx, first.PlayerID, c) {
			g.refuse(c, first, wire.NoMatch) // the match ended meanwhile
		}
	})
}

func (g *game) refuse(c *transport.Conn, first wire.Message, reason string) {
	g.cfg.Log.Info("player refused", "player", first.PlayerID, "match", first.MatchID, "reason", reason)
	send(c, wire.Message{Type: wire.Refused, MatchID: first.MatchID, Reason: reason})
}

// play is a player's time in the room, from their dot appearing to their leaving or the match's end; false when the
// match was over already.
func (r *room) play(ctx context.Context, id string, c *transport.Conn) bool {
	p := r.enter(id, c)
	if p == nil {
		return false
	}
	defer r.leave(p)
	for {
		m, err := receive(ctx, c)
		if err != nil { // hung up, silent too long, or the match is over
			return true
		}
		switch m.Type {
		case wire.Input:
			r.hold(p, m)
		case wire.Ping:
			send(c, wire.Message{Type: wire.Pong, T: m.T})
		}
	}
}

func (r *room) hold(p *player, m wire.Message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p.dx, p.dy = min(max(m.DX, -1), 1), min(max(m.DY, -1), 1)
}

// enter puts the player's dot in the field; nil when the match is over, or the player was kicked from it as they came.
func (r *room) enter(id string, c *transport.Conn) *player {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over || r.match.Kicked(id) {
		return nil
	}
	p := &player{id: id, c: c, x: rand.Float64() * fieldWidth, y: rand.Float64() * fieldHeight} //nolint:gosec // a dot's place, not a secret
	if old := r.players[p.id]; old != nil {                                                     // a page reloaded before its old connection was noticed gone
		p.x, p.y = old.x, old.y
		old.c.Close()
	} else if d, ok := r.left[p.id]; ok { // back after leaving: the dot where it was
		p.x, p.y = d.X, d.Y
		delete(r.left, p.id)
	}
	// The answer is queued before the player is in the field, so it comes before the first state.
	send(c, wire.Message{Type: wire.Joined, MatchID: r.match.MatchId, PlayerID: p.id, Width: fieldWidth, Height: fieldHeight,
		TickHz: int(time.Second / r.cfg.TickEvery)})
	r.players[p.id] = p
	r.match.Log().Info("player joined", "player", p.id, "transport", c.Transport())
	return p
}

// leave removes a player who hung up or fell silent, and ends the match when nobody is left.
func (r *room) leave(p *player) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over || r.players[p.id] != p { // the match is over, or the player is on a new connection
		return
	}
	delete(r.players, p.id)
	r.left[p.id] = wire.Dot{ID: p.id, X: p.x, Y: p.y}
	r.match.Log().Info("player left", "player", p.id)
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
