// Package game is FluxArena's sample web game: players move dots in a shared field from a browser. It implements
// Arena Contract level 1 as the echo game does (examples/echo-game), and adds what a browser game needs, in three
// files a studio can read from top to bottom:
//
//   - game.go (this file): the contract's loop and the match. Listen, say hello to the agent at AGENT_URL, send
//     heartbeats and report ready; wait for a match, confirm it, admit each player whose seat the agent accepts; move
//     the dots TickHz times a second and send every player the field; end the match when every player has left, or
//     at maxDurationS, report it and take the next match in memory, or exit. During a match it reads the seats given
//     after the start (contract 1.2: late joiners and rejoins) and tells the players who is coming.
//   - transport.go: the one container port (7001) serves WebSocket at /play and TLS (tcp-tls) on its TCP side, told
//     apart by the first byte, and WebTransport (HTTP/3) at /play on its UDP side. A player's connection is a conn,
//     whatever carries it.
//   - cert.go: WebTransport's TLS certificate is the slot's, which the agent writes to /data/.arena/tls; the game
//     reloads it when it changes and switches to the next one a day after it appears.
//
// Players speak the web game's own protocol (package wire, README.md); the page in web/ is its client.
package game

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/examples/web-game/wire"
)

// The game's fixed settings. Its container port is part of the image, as any game's is: the build declares it
// (Architecture › Build settings), fleet maps it to a public port, and players learn that one from their assignment.
const (
	contractVersion = "1.2"
	allocationWait  = 30                    // seconds per long-poll, as in the contract's examples
	retryEvery      = time.Second           // while the agent is not reachable yet
	tickEvery       = 50 * time.Millisecond // 20 ticks a second: each moves the dots and sends the field
	idleAfter       = 10 * time.Second      // a player silent this long has left (the page pings every second)
	writeWait       = 5 * time.Second       // a player that takes longer to accept a message has left

	// The field, in the game's units, and how far a dot moves in a second with its input held.
	fieldWidth  = 800
	fieldHeight = 600
	speed       = 240.0
	// outQueue is how many messages wait for a slow player before the next state is dropped: a newer one follows.
	outQueue = 8
)

// Config is what the image's main sets (examples/web-game: AGENT_URL, port 7001, /data/.arena/tls); tests set other
// ports and shorter times. Zero values take the defaults above.
type Config struct {
	// AgentURL is the agent's API.
	AgentURL string
	// Port is the container port, served on TCP (WebSocket, TLS) and UDP (WebTransport), on every interface.
	Port int
	// TLSDir holds the slot certificate the agent writes: cert.pem and key.pem, and cert.next.pem and key.next.pem
	// before a rotation (cert.go).
	TLSDir string
	Log    *slog.Logger
	// TickEvery is the time between two states (50 ms); IdleAfter how long a silent player stays (10 s);
	// AllocationWait the seconds of each long-poll (30); RetryEvery the wait while the agent is not reachable yet (1 s).
	TickEvery      time.Duration
	IdleAfter      time.Duration
	AllocationWait int
	RetryEvery     time.Duration
	// NextCertAfter is how long cert.next.pem exists before it is served (24 h); CertPoll how often the folder is
	// read (1 s). See cert.go.
	NextCertAfter time.Duration
	CertPoll      time.Duration
}

type game struct {
	cfg   Config
	agent *agentapi.ClientWithResponses

	mu       sync.Mutex
	room     *room  // the match being played, nil between matches
	ending   string // the match whose match/ended is not answered yet: the heartbeats still list it
	draining bool   // the agent's heartbeat flags
	restart  bool
}

// room is one match: its players and their dots.
type room struct {
	match   agentapi.MatchContext
	players map[string]*player // admitted, by player ID
	tick    int64
	empty   chan struct{}       // closed when the last admitted player has left
	emptied bool                // empty is closed, or about to be
	ended   chan struct{}       // closed when the match is over: every session sends ended and hangs up
	reason  string              // why it ended, set before ended is closed
	left    map[string]wire.Dot // where each player who left was, so one who rejoins gets their dot back
}

// player is an admitted player. Its fields other than out and replaced are guarded by game.mu.
type player struct {
	id       string
	x, y     float64
	dx, dy   float64           // the input held
	out      chan wire.Message // to the player's connection
	replaced chan struct{}     // closed when the same player joined again on another connection
}

// Run plays matches until the agent says to stop or ctx ends; it returns the exit code the process should end with.
func Run(ctx context.Context, cfg Config) (int, error) {
	if cfg.AgentURL == "" {
		return 1, errors.New("AGENT_URL is not set: the game runs beside the agent, whose address fleet sets there")
	}
	cfg.TickEvery = or(cfg.TickEvery, tickEvery)
	cfg.IdleAfter = or(cfg.IdleAfter, idleAfter)
	cfg.AllocationWait = or(cfg.AllocationWait, allocationWait)
	cfg.RetryEvery = or(cfg.RetryEvery, retryEvery)
	// A call that does not reach the agent is retried: the agent may be restarting (retry.go).
	client := &http.Client{Transport: retrying{next: http.DefaultTransport, every: cfg.RetryEvery}}
	agent, err := agentapi.NewClientWithResponses(strings.TrimSuffix(cfg.AgentURL, "/")+"/v1", agentapi.WithHTTPClient(client))
	if err != nil {
		return 1, err
	}
	g := &game{cfg: cfg, agent: agent}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 1. Listen on every interface, never 127.0.0.1: the agent and the players come from outside (transport.go).
	stop, err := g.listen(ctx)
	if err != nil {
		return 1, err
	}
	defer stop()

	// 2. Hello, heartbeats, ready.
	reply, err := g.hello(ctx)
	if err != nil {
		return 1, err
	}
	go g.heartbeats(ctx, time.Duration(reply.HeartbeatMs)*time.Millisecond)
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil {
		return 1, err
	}
	cfg.Log.Info("ready", "port", cfg.Port, "level", reply.Level)

	// 3-5. One match after another.
	for {
		g.mu.Lock()
		restart, draining := g.restart, g.draining
		g.mu.Unlock()
		switch {
		case restart:
			return 0, nil
		case draining: // take no more matches; the agent restarts or stops the game
			if err := sleep(ctx, cfg.RetryEvery); err != nil {
				return 0, nil
			}
			continue
		}
		wait := cfg.AllocationWait
		resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil
			}
			return 1, err
		}
		g.mu.Lock()
		draining = g.draining
		g.mu.Unlock()
		if resp.JSON200 == nil || draining { // no match, or one sent as the drain began: a draining game takes none
			continue
		}
		next, err := g.play(ctx, *resp.JSON200)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil
			}
			return 1, err
		}
		if next != agentapi.Reset { // exit or restart: exit 0, and FluxOS starts the game again
			cfg.Log.Info("exiting after the match", "next", next)
			return 0, nil
		}
	}
}

// hello declares level 1 with no capabilities; it waits for the agent, which may start after the game.
func (g *game) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	sdk := "web-game/" + contractVersion
	h := agentapi.Hello{Contract: contractVersion, Level: 1, Sdk: &sdk}
	for {
		resp, err := g.agent.HelloWithResponse(ctx, h)
		switch {
		case err == nil && resp.JSON200 != nil:
			return resp.JSON200, nil
		case err == nil && resp.StatusCode() == http.StatusConflict:
			return nil, errors.New("the agent does not take contract 1.x, and this game has no level 0 mode")
		case err == nil:
			return nil, fmt.Errorf("hello: %s", resp.Status())
		}
		g.cfg.Log.Debug("the agent is not reachable yet", "err", err)
		if err := sleep(ctx, g.cfg.RetryEvery); err != nil {
			return nil, err
		}
	}
}

// heartbeats reports the match and its player count every interval, and keeps the agent's drain and restart flags.
func (g *game) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		hb := agentapi.Heartbeat{Matches: []agentapi.MatchLoad{}} // the contract requires the list, even empty
		if r := g.room; r != nil {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: r.match.MatchId, Players: len(r.players)})
		} else if g.ending != "" { // listed until match/ended is answered, so a restarted agent keeps it
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: g.ending, Players: 0})
		}
		g.mu.Unlock()
		resp, err := g.agent.HeartbeatWithResponse(ctx, hb)
		if err != nil || resp.JSON200 == nil {
			g.cfg.Log.Warn("heartbeat", "err", err)
			continue
		}
		g.mu.Lock()
		g.draining = g.draining || resp.JSON200.Drain
		g.restart = g.restart || resp.JSON200.Restart // acted on between matches
		g.mu.Unlock()
	}
}

// play runs one match, ticking until it ends, and returns what the agent says to do next.
func (g *game) play(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchEndedReplyNext, error) {
	r := &room{match: m, players: map[string]*player{}, empty: make(chan struct{}), ended: make(chan struct{}),
		left: map[string]wire.Dot{}}
	g.mu.Lock()
	g.room = r
	g.mu.Unlock()
	id := m.MatchId
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{MatchId: &id}); err != nil {
		return "", err
	}
	g.cfg.Log.Info("match", "id", m.MatchId, "players", len(m.Players), "publicPort", m.Port)
	seatsCtx, stopSeats := context.WithCancel(ctx)
	defer stopSeats()
	go g.seats(seatsCtx, r)

	// The contract's rule: a match ends no later than maxDurationS after allocatedAt.
	deadline := time.NewTimer(time.Until(m.AllocatedAt.Add(time.Duration(m.MaxDurationS) * time.Second)))
	defer deadline.Stop()
	tick := time.NewTicker(g.cfg.TickEvery)
	defer tick.Stop()
	reason := "completed"
loop:
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-r.empty:
			break loop
		case <-deadline.C:
			reason = "max_duration"
			break loop
		case <-tick.C:
			g.step(r)
		}
	}

	g.mu.Lock()
	admitted := len(r.players)
	r.reason = reason
	g.room, g.ending = nil, m.MatchId
	close(r.ended) // every player is told, and hung up on (session)
	g.mu.Unlock()
	durationS := int(time.Since(m.AllocatedAt).Seconds())
	results := map[string]any{"playersAtEnd": admitted}
	resp, err := g.agent.MatchEndedWithResponse(ctx, agentapi.MatchEnded{MatchId: m.MatchId, Reason: reason, DurationS: &durationS, Results: &results})
	g.mu.Lock()
	g.ending = ""
	g.mu.Unlock()
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		return "", fmt.Errorf("match/ended: %s", resp.Status())
	}
	g.cfg.Log.Info("match ended", "id", m.MatchId, "reason", reason, "next", resp.JSON200.Next)
	return resp.JSON200.Next, nil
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
	state := wire.Message{Type: wire.State, Tick: r.tick, Dots: dots}
	for _, p := range r.players {
		p.post(state)
	}
}

// session serves one player's connection, from its join to its leaving or the match's end.
func (g *game) session(ctx context.Context, c conn) {
	defer c.Close()
	first, err := c.Read()
	if err != nil {
		return
	}
	if first.Type != wire.Join {
		_ = c.Write(wire.Message{Type: wire.Refused, Reason: wire.NotJoined})
		return
	}
	r, p, answer := g.join(ctx, first, c.Transport())
	if err := c.Write(answer); err != nil || p == nil {
		if p != nil {
			g.leave(ctx, r, p)
		}
		return
	}

	// The player's messages, read until it hangs up or falls silent.
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			m, err := c.Read()
			if err != nil {
				return
			}
			g.handle(p, m)
		}
	}()
	for {
		select {
		case m := <-p.out:
			if c.Write(m) != nil {
				g.leave(ctx, r, p)
				return
			}
		case <-gone:
			g.leave(ctx, r, p)
			return
		case <-p.replaced: // the player joined again on a new connection, which keeps its seat
			return
		case <-r.ended:
			_ = c.Write(wire.Message{Type: wire.Ended, MatchID: r.match.MatchId, Reason: r.reason})
			return
		case <-ctx.Done():
			return
		}
	}
}

// join asks the agent whether the player's seat is good, and admits it to the match, or answers why not.
func (g *game) join(ctx context.Context, msg wire.Message, transport string) (*room, *player, wire.Message) {
	refuse := func(reason string) (*room, *player, wire.Message) {
		return nil, nil, wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: reason}
	}
	g.mu.Lock()
	r := g.room
	g.mu.Unlock()
	if r == nil || r.match.MatchId != msg.MatchID {
		return refuse(wire.NoMatch)
	}
	resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: msg.MatchID, PlayerId: msg.PlayerID, Seat: msg.Seat})
	switch {
	case err != nil || resp.JSON200 == nil:
		g.cfg.Log.Warn("players/joined", "err", err)
		return refuse(wire.AgentUnavailable)
	case !resp.JSON200.Ok:
		reason := "refused"
		if resp.JSON200.Reason != nil {
			reason = *resp.JSON200.Reason
		}
		g.cfg.Log.Info("player refused", "player", msg.PlayerID, "reason", reason)
		return refuse(reason)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room != r { // the match ended meanwhile
		return refuse(wire.NoMatch)
	}
	p := &player{id: msg.PlayerID, x: rand.Float64() * fieldWidth, y: rand.Float64() * fieldHeight, //nolint:gosec // a dot's place, not a secret
		out: make(chan wire.Message, outQueue), replaced: make(chan struct{})}
	if old := r.players[p.id]; old != nil { // a page reloaded before its old connection was noticed gone
		p.x, p.y = old.x, old.y
		close(old.replaced)
	} else if d, ok := r.left[p.id]; ok { // back after leaving: the dot where it was
		p.x, p.y = d.X, d.Y
		delete(r.left, p.id)
	}
	r.players[p.id] = p
	g.cfg.Log.Info("player joined", "player", p.id, "transport", transport)
	tickHz := int(time.Second / g.cfg.TickEvery)
	return r, p, wire.Message{Type: wire.Joined, MatchID: r.match.MatchId, PlayerID: p.id, Width: fieldWidth, Height: fieldHeight, TickHz: tickHz}
}

// handle takes one message from an admitted player.
func (g *game) handle(p *player, m wire.Message) {
	switch m.Type {
	case wire.Input:
		g.mu.Lock()
		p.dx, p.dy = min(max(m.DX, -1), 1), min(max(m.DY, -1), 1)
		g.mu.Unlock()
	case wire.Ping:
		p.post(wire.Message{Type: wire.Pong, T: m.T})
	}
}

// leave removes a player who hung up or fell silent, tells the agent, and ends the match when nobody is left.
func (g *game) leave(ctx context.Context, r *room, p *player) {
	g.mu.Lock()
	if g.room != r || r.players[p.id] != p { // the match is over, or the player is on a new connection
		g.mu.Unlock()
		return
	}
	delete(r.players, p.id)
	r.left[p.id] = wire.Dot{ID: p.id, X: p.x, Y: p.y}
	last := len(r.players) == 0 && !r.emptied
	r.emptied = r.emptied || last
	g.mu.Unlock()
	g.cfg.Log.Info("player left", "player", p.id)
	why := "disconnected"
	if _, err := g.agent.PlayerLeftWithResponse(ctx, agentapi.PlayerLeft{MatchId: r.match.MatchId, PlayerId: p.id, Reason: &why}); err != nil {
		g.cfg.Log.Warn("players/left", "err", err)
	}
	if last { // only after players/left, so the agent hears the player leave before the match ends
		close(r.empty)
	}
}

// seats reads the seats given in the match after its start (contract 1.2, GET /v1/match/seats) until ctx ends or the
// agent no longer holds the match, and tells every player who is coming: a late joiner, or a player rejoining. The
// player itself is admitted as any other, by its seat at players/joined; an agent before contract 1.2 answers 404 at
// once, and the game then plays on without the news.
func (g *game) seats(ctx context.Context, r *room) {
	after := 0
	for ctx.Err() == nil {
		wait := g.cfg.AllocationWait
		resp, err := g.agent.GetSeatsWithResponse(ctx, &agentapi.GetSeatsParams{MatchId: r.match.MatchId, After: &after, Wait: &wait})
		switch {
		case err != nil:
			if sleep(ctx, g.cfg.RetryEvery) != nil {
				return
			}
			continue
		case resp.StatusCode() == http.StatusNotFound:
			return
		case resp.JSON200 == nil: // 204: none came; ask again
			continue
		}
		for _, s := range resp.JSON200.Seats {
			g.cfg.Log.Info("seat given", "match", r.match.MatchId, "player", s.Player.PlayerId, "rejoin", s.Rejoin)
			msg := wire.Message{Type: wire.Seat, MatchID: r.match.MatchId, PlayerID: s.Player.PlayerId, Rejoin: s.Rejoin}
			g.mu.Lock()
			for _, p := range r.players {
				p.post(msg)
			}
			g.mu.Unlock()
		}
		after = resp.JSON200.Next
	}
}

// post queues m for the player, or drops it when the player is too slow to take it.
func (p *player) post(m wire.Message) {
	select {
	case p.out <- m:
	default:
	}
}

func or[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
