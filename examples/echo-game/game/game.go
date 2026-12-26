// Package game is FluxArena's example game server (arena plan P1.2 T07) and the console's sample server. It
// implements Arena Contract level 1 with the generated Go client (contract/agentapi), in one file a studio can read
// from top to bottom (cmd: examples/echo-game, which runs it on its fixed ports):
//
//  1. listen on the game's UDP ports (the image's: 7001 to 7005) on every interface;
//  2. say hello to the agent at AGENT_URL, then send heartbeats and report ready;
//  3. wait for a match (a long-poll), confirm it, and admit each player who joins with a seat the agent accepts;
//  4. echo every datagram an admitted player sends;
//  5. end the match when every player has left, or at maxDurationS, report it, and do what the agent answers: take the
//     next match, or exit with code 0.
//
// It holds as many matches at once as Config.Matches says, each a running of its own. A build that gives each match two
// ports, game and query, gets the second answered with who plays on the first (contract 1.4's ports).
//
// Players speak the echo game's own protocol (package wire, README.md); client/ is its test client.
package game

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/examples/echo-game/wire"
)

// The game's fixed settings. Its container ports are part of the image, as any game's are: a build declares those it
// uses (Architecture › Build settings), fleet maps each to a public port, and players learn the public one from their
// assignment.
const (
	contractVersion = "1.4"
	allocationWait  = 30               // seconds per long-poll, as in the contract's examples
	idleAfter       = 10 * time.Second // a player silent this long has left: UDP has no hang-up
	retryEvery      = time.Second      // while the agent is not reachable yet
)

// Config is what the image's main sets (examples/echo-game: AGENT_URL and the fixed ports 7001-7005); tests and
// arena's development environment set other ports and shorter times.
type Config struct {
	// AgentURL is the agent's API; Ports the UDP ports the game listens on, on every interface.
	AgentURL string
	Ports    []int
	Log      *slog.Logger
	// Matches is the most matches the game holds at once (1); the agent is told, and gives no more.
	Matches int
	// IdleAfter is how long a silent player stays (10 s); AllocationWait the seconds of each long-poll (30);
	// RetryEvery the wait while the agent is not reachable yet (1 s).
	IdleAfter      time.Duration
	AllocationWait int
	RetryEvery     time.Duration
}

type game struct {
	cfg     Config
	agent   *agentapi.ClientWithResponses
	leaving chan struct{} // closed once the game is to exit after the matches it holds
	leave1  sync.Once

	mu       sync.Mutex
	changed  chan struct{}       // closed and replaced when a match is over or a flag changes
	matches  map[string]*running // the matches being played, by ID
	ending   map[string]bool     // those whose match/ended is not answered yet: the heartbeats still list them
	players  map[string]*player  // the admitted players of every match, by address
	checking map[string]bool     // addresses whose seat the agent is checking
	draining bool                // the agent's heartbeat flag
	failed   error
}

// running is one match being played, and nothing of another's.
type running struct {
	agentapi.MatchContext
	in       int           // its admitted players
	everyone chan struct{} // closed when the last of them has left
	emptied  bool          // everyone is closed, or about to be
}

// portNamed is the container port of the match's port of that name; false when it has none.
func (m *running) portNamed(name string) (int, bool) {
	if m.Ports != nil {
		for _, p := range *m.Ports {
			if p.Name == name {
				return p.ContainerPort, true
			}
		}
	}
	return 0, false
}

// has reports whether a port is one of the match's.
func (m *running) has(port int) bool {
	return port == m.ContainerPort || m.Ports != nil &&
		slices.ContainsFunc(*m.Ports, func(p agentapi.MatchPort) bool { return p.ContainerPort == port })
}

type player struct {
	id   string
	m    *running
	conn *net.UDPConn
	addr *net.UDPAddr
	seen time.Time
}

// queryPort is the name of a match's port that answers wire.Query.
const queryPort = "query"

// Run plays matches until the agent says to stop or ctx ends; it returns the exit code the process should end with.
func Run(ctx context.Context, cfg Config) (int, error) {
	if cfg.AgentURL == "" {
		return 1, errors.New("AGENT_URL is not set: the game runs beside the agent, whose address fleet sets there")
	}
	if cfg.Matches == 0 {
		cfg.Matches = 1
	}
	if cfg.IdleAfter == 0 {
		cfg.IdleAfter = idleAfter
	}
	if cfg.AllocationWait == 0 {
		cfg.AllocationWait = allocationWait
	}
	if cfg.RetryEvery == 0 {
		cfg.RetryEvery = retryEvery
	}
	// A call that does not reach the agent is retried: the agent may be restarting (retry.go).
	client := &http.Client{Transport: retrying{next: http.DefaultTransport, every: cfg.RetryEvery}}
	agent, err := agentapi.NewClientWithResponses(strings.TrimSuffix(cfg.AgentURL, "/")+"/v1", agentapi.WithHTTPClient(client))
	if err != nil {
		return 1, err
	}
	g := &game{cfg: cfg, agent: agent, leaving: make(chan struct{}), changed: make(chan struct{}), matches: map[string]*running{},
		ending: map[string]bool{}, players: map[string]*player{}, checking: map[string]bool{}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 1. Listen on every interface (0.0.0.0), never 127.0.0.1: the agent and the players come from outside.
	for _, port := range cfg.Ports {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err != nil {
			return 1, err
		}
		defer func() { _ = conn.Close() }()
		go g.serve(ctx, conn, port)
	}
	go g.sweep(ctx)

	// 2. Hello, heartbeats, ready.
	reply, err := g.hello(ctx)
	if err != nil {
		return 1, err
	}
	go g.heartbeats(ctx, time.Duration(reply.HeartbeatMs)*time.Millisecond)
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil {
		return 1, err
	}
	cfg.Log.Info("ready", "ports", cfg.Ports, "level", reply.Level)

	// 3-5. Matches, until the agent says to exit; those held are played to their ends first.
	var playing sync.WaitGroup
	for g.free(ctx) {
		m := g.take(ctx)
		if m == nil {
			continue
		}
		playing.Go(func() {
			next, err := g.play(ctx, m)
			g.change(func() {
				if err != nil && ctx.Err() == nil {
					g.failed = err
				}
			})
			if err != nil || next != agentapi.Reset { // exit or restart: exit 0, and FluxOS starts the game again
				cfg.Log.Info("exiting after the matches", "next", next)
				g.exit()
			}
		})
	}
	playing.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed != nil {
		return 1, g.failed
	}
	return 0, nil
}

// change edits what the game holds and wakes free.
func (g *game) change(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
	close(g.changed)
	g.changed = make(chan struct{})
}

// exit has the game take no more matches and exit once those it holds are over.
func (g *game) exit() { g.leave1.Do(func() { close(g.leaving) }) }

// free waits until the game can take one more match; false once it is to stop.
func (g *game) free(ctx context.Context) bool {
	for {
		g.mu.Lock()
		held, draining, changed := len(g.matches)+len(g.ending), g.draining, g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-g.leaving:
			return false
		default:
		}
		if held < g.cfg.Matches && !draining { // a draining game takes no more; the agent restarts or stops it
			return true
		}
		select {
		case <-changed:
		case <-g.leaving:
		case <-ctx.Done():
		}
	}
}

// take waits once for a match; nil when none came.
func (g *game) take(ctx context.Context) *running {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // told to exit while it waits
		select {
		case <-g.leaving:
			cancel()
		case <-ctx.Done():
		}
	}()
	wait := g.cfg.AllocationWait
	resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
	if err != nil || resp.JSON200 == nil {
		return nil
	}
	m := &running{MatchContext: *resp.JSON200, everyone: make(chan struct{})}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining { // it was sent as the drain began
		return nil
	}
	g.matches[m.MatchId] = m
	return m
}

// hello declares level 1 with no capabilities; it waits for the agent, which may start after the game.
func (g *game) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	sdk := "echo-game/" + contractVersion
	h := agentapi.Hello{Contract: contractVersion, Level: 1, Sdk: &sdk, Matches: &g.cfg.Matches}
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

// heartbeats reports the matches and their player counts every interval, and keeps the agent's drain and restart flags.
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
		for id, m := range g.matches {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: id, Players: m.in})
		}
		for id := range g.ending { // listed until match/ended is answered, so a restarted agent keeps it
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: id, Players: 0})
		}
		g.mu.Unlock()
		resp, err := g.agent.HeartbeatWithResponse(ctx, hb)
		if err != nil || resp.JSON200 == nil {
			g.cfg.Log.Warn("heartbeat", "err", err)
			continue
		}
		if resp.JSON200.Drain {
			g.change(func() { g.draining = true })
		}
		if resp.JSON200.Restart { // acted on between matches
			g.exit()
		}
	}
}

// play runs one match and returns what the agent says to do next.
func (g *game) play(ctx context.Context, m *running) (agentapi.MatchEndedReplyNext, error) {
	id := m.MatchId
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{MatchId: &id}); err != nil {
		return "", err
	}
	g.cfg.Log.Info("match", "id", m.MatchId, "players", len(m.Players), "publicPort", m.Port)

	// The contract's rule: a match ends no later than maxDurationS after allocatedAt.
	deadline := time.NewTimer(time.Until(m.AllocatedAt.Add(time.Duration(m.MaxDurationS) * time.Second)))
	defer deadline.Stop()
	reason := "completed"
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-m.everyone:
	case <-deadline.C:
		reason = "max_duration"
	}

	g.mu.Lock()
	admitted := m.in
	for key, p := range g.players {
		if p.m == m {
			p.send(wire.Message{Type: wire.Ended, MatchID: m.MatchId})
			delete(g.players, key)
		}
	}
	delete(g.matches, m.MatchId)
	g.ending[m.MatchId] = true
	g.mu.Unlock()
	durationS := int(time.Since(m.AllocatedAt).Seconds())
	results := map[string]any{"data": map[string]any{"playersAtEnd": admitted}}
	resp, err := g.agent.MatchEndedWithResponse(ctx, agentapi.MatchEnded{MatchId: m.MatchId, Reason: reason, DurationS: &durationS, Results: &results})
	g.change(func() { delete(g.ending, m.MatchId) })
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		return "", fmt.Errorf("match/ended: %s", resp.Status())
	}
	g.cfg.Log.Info("match ended", "id", m.MatchId, "reason", reason, "next", resp.JSON200.Next)
	return resp.JSON200.Next, nil
}

// serve reads one port's datagrams.
func (g *game) serve(ctx context.Context, conn *net.UDPConn, port int) {
	buf := make([]byte, wire.MaxSize)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			return // the port closed: the game is stopping
		}
		msg, err := wire.Decode(buf[:n])
		if err != nil {
			continue // not ours
		}
		switch msg.Type {
		case wire.Join:
			go g.join(ctx, conn, port, addr, msg)
		case wire.Query:
			g.query(conn, port, addr)
		case wire.Echo:
			g.echo(conn, addr, msg)
		case wire.Leave:
			g.leave(ctx, addr.String(), "quit")
		}
	}
}

// query answers who plays the match whose query port this is; no other match's players are named or counted.
func (g *game) query(conn *net.UDPConn, port int, addr *net.UDPAddr) {
	answer := wire.Message{Type: wire.Refused, Reason: wire.NoMatch}
	g.mu.Lock()
	for id, m := range g.matches {
		if p, ok := m.portNamed(queryPort); ok && p == port {
			answer = wire.Message{Type: wire.Status, MatchID: id, Data: strconv.Itoa(m.in)}
		}
	}
	g.mu.Unlock()
	_, _ = conn.WriteToUDP(wire.Encode(answer), addr)
}

// joinable is the match by its ID, nil when it is not played here or the port is another match's, or its query port.
// g.mu is held.
func (g *game) joinable(id string, port int) *running {
	for other, m := range g.matches {
		if q, ok := m.portNamed(queryPort); ok && q == port || other != id && m.has(port) {
			return nil
		}
	}
	return g.matches[id]
}

// join asks the agent whether the player's seat is good, and admits or refuses the player.
func (g *game) join(ctx context.Context, conn *net.UDPConn, port int, addr *net.UDPAddr, msg wire.Message) {
	reply := func(m wire.Message) { _, _ = conn.WriteToUDP(wire.Encode(m), addr) }
	key := addr.String()
	g.mu.Lock()
	switch {
	case g.joinable(msg.MatchID, port) == nil:
		g.mu.Unlock()
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: wire.NoMatch})
		return
	case g.players[key] != nil: // a join resent before our answer arrived
		g.mu.Unlock()
		reply(wire.Message{Type: wire.Joined, MatchID: msg.MatchID})
		return
	case g.checking[key]:
		g.mu.Unlock()
		return
	}
	g.checking[key] = true
	g.mu.Unlock()

	resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: msg.MatchID, PlayerId: msg.PlayerID, Seat: msg.Seat})
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.checking, key)
	m := g.matches[msg.MatchID]
	if m == nil { // the match ended meanwhile
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: wire.NoMatch})
		return
	}
	switch {
	case err != nil || resp.JSON200 == nil:
		g.cfg.Log.Warn("players/joined", "err", err)
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: "agent_unavailable"})
	case !resp.JSON200.Ok:
		reason := "refused"
		if resp.JSON200.Reason != nil {
			reason = *resp.JSON200.Reason
		}
		g.cfg.Log.Info("player refused", "player", msg.PlayerID, "reason", reason)
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: reason})
	default:
		m.in++
		g.players[key] = &player{id: msg.PlayerID, m: m, conn: conn, addr: addr, seen: time.Now()}
		g.cfg.Log.Info("player joined", "player", msg.PlayerID)
		reply(wire.Message{Type: wire.Joined, MatchID: msg.MatchID})
	}
}

// echo sends an admitted player's message back to it.
func (g *game) echo(conn *net.UDPConn, addr *net.UDPAddr, msg wire.Message) {
	g.mu.Lock()
	p := g.players[addr.String()]
	if p != nil {
		p.seen = time.Now()
	}
	g.mu.Unlock()
	if p == nil {
		_, _ = conn.WriteToUDP(wire.Encode(wire.Message{Type: wire.Refused, Reason: wire.NotJoined}), addr)
		return
	}
	p.send(msg)
}

// leave removes a player, tells the agent why, and ends the match when nobody is left.
func (g *game) leave(ctx context.Context, key, why string) {
	g.mu.Lock()
	p := g.players[key]
	if p == nil {
		g.mu.Unlock()
		return
	}
	delete(g.players, key)
	m := p.m
	m.in--
	last := m.in == 0 && !m.emptied
	m.emptied = m.emptied || last
	g.mu.Unlock()
	g.cfg.Log.Info("player left", "player", p.id, "why", why)
	if _, err := g.agent.PlayerLeftWithResponse(ctx, agentapi.PlayerLeft{MatchId: m.MatchId, PlayerId: p.id, Reason: &why}); err != nil {
		g.cfg.Log.Warn("players/left", "err", err)
	}
	if last { // only after players/left, so the agent hears the player leave before the match ends
		close(m.everyone)
	}
}

// sweep counts a player silent for IdleAfter as gone.
func (g *game) sweep(ctx context.Context) {
	t := time.NewTicker(g.cfg.IdleAfter / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var gone []string
		g.mu.Lock()
		for key, p := range g.players {
			if time.Since(p.seen) > g.cfg.IdleAfter {
				gone = append(gone, key)
			}
		}
		g.mu.Unlock()
		for _, key := range gone {
			g.leave(ctx, key, "disconnected")
		}
	}
}

func (p *player) send(m wire.Message) { _, _ = p.conn.WriteToUDP(wire.Encode(m), p.addr) }

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
