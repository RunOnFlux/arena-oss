// Package mockgame is a game server for testing agents and the conformance suite (arena plan P1.0 T08). It
// implements contract levels 0–3: level 0 through the shared volume's files, level 1 through the agent API
// (contract/agentapi), levels 2 and 3 by serving the control API (contract/controlapi). Each match is simulated: the
// players in the match context join with their seats, the match lasts Config.MatchDuration unless ended earlier, and
// it ends with results. Misbehaviour makes it break the contract on purpose, one rule at a time, so each conformance
// check can be shown to fail.
package mockgame

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// Misbehaviour breaks one contract rule each; the conformance item it breaks is in brackets (FluxArena Architecture ›
// Conformance and certification).
type Misbehaviour struct {
	ListenLoopback        bool          // game ports on 127.0.0.1, not 0.0.0.0 [1, 9]
	ControlOnGamePort     bool          // the control API on the first game port, reachable from outside [1]
	NoHello               bool          // a level 1+ game that never says hello: it runs as level 0
	OverclaimCapabilities bool          // declares `snapshot` and `spectate` without serving them [2]
	SkipHeartbeats        bool          // sends no heartbeats [3]
	HeartbeatEvery        time.Duration // heartbeats at this interval instead of the agent's [3]
	NoConfirm             bool          // never confirms an allocation [3]
	ConfirmDelay          time.Duration // confirms an allocation this late [3]
	IgnoreJoinVerdict     bool          // keeps a player the agent refused [4]
	NoAuth                bool          // control API answers without the slot secret [5]
	BadHealth             bool          // `health` answers with a status outside the schema [5]
	SlowControl           time.Duration // every control API answer comes this late [5]
	IgnoreDrain           bool          // takes matches after `drain` and does not end by the deadline [6]
	BadSnapshot           bool          // a snapshot restores to a different room [7]
	NoReset               bool          // exits after a match although told to reset [8]
	IgnoreMaxDuration     bool          // plays MatchDuration, past the match's maxDurationS [8]
	NonZeroExit           bool          // a level 0 game exits with code 1 after its match [9]
	ExitOnAgentError      bool          // gives up when a call or heartbeat does not reach the agent, as while it restarts [10, advice]
	IgnoreSeats           bool          // never reads the seats given after a match starts (contract 1.2) [11, 13, advice]
	IgnoreKicks           bool          // reads a kick among the seats and keeps the player (contract 1.6) [13, advice]
	NoMatchEnd            bool          // does not declare match.end, as a game before contract 1.7: no rule broken
	IgnoreMatchEnd        bool          // declares match.end and plays on when its match is to end (contract 1.7)
	EndTogether           bool          // with Matches above 1: one match's end ends them all [12]
	MixMatches            bool          // with Matches above 1: a match's end is reported under another's ID [12]
	TakeOne               bool          // with Matches above 1: takes one match at a time all the same [12]
	ListenFirstPort       bool          // listens on the first of its ports only [1, 9]
}

// Config configures the mock game. Zero values take the defaults named on each field.
type Config struct {
	// Level is the contract level the game implements, 0 to 3.
	Level int
	// Ports are the container ports it listens on (default 7001).
	Ports []int
	// Transports names each port's transport (mockwire): Echo, TCP and UDP echo without joins, by default.
	Transports map[int]string
	// Joins is how players join: "simulated" (default), the players in the match context join with their seats
	// at once, or "clients", players join by connecting to a port with mockwire.
	Joins string
	// Host is the address it listens on (default 0.0.0.0).
	Host string
	// Matches is how many matches a level 1 game with simulated joins holds at once, each on a port of its own, as its
	// hello then says (default 1, and hello says nothing).
	Matches int
	silent  bool // Matches was not given
	// DataDir is its volume (default /data); the agent writes .arena/ there.
	DataDir string
	// AgentURL is the agent API's address (default: AGENT_URL, else http://fluxagent_<FLUX_APP_NAME>:7070).
	AgentURL string
	// ControlPort is the control API's port at level 2+ (default 7071).
	ControlPort int
	// Secret is the slot secret (default: SLOT_SECRET, else the contents of DataDir/.arena/secret).
	Secret string
	// MatchDuration is how long a match lasts unless ended earlier or its maxDurationS comes first (default 10 s).
	MatchDuration time.Duration
	// Poll is how often a level 0 game reads its files (default 1 s, Architecture › Shared volume layout).
	Poll time.Duration
	// AllocationWait is the long-poll wait in seconds (default 30).
	AllocationWait int
	// Misbehave breaks contract rules on purpose.
	Misbehave Misbehaviour
	// Log receives the game's own log (default: discarded).
	Log *slog.Logger
}

func (c *Config) defaults() {
	if len(c.Ports) == 0 {
		c.Ports = []int{7001}
	}
	if c.Host == "" {
		c.Host = "0.0.0.0"
	}
	if c.Matches == 0 {
		c.Matches, c.silent = 1, true
	}
	if c.Joins == "" {
		c.Joins = JoinsSimulated
	}
	if c.Misbehave.ListenLoopback {
		c.Host = "127.0.0.1"
	}
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.AgentURL == "" {
		c.AgentURL = os.Getenv("AGENT_URL")
	}
	if c.AgentURL == "" {
		c.AgentURL = "http://fluxagent_" + os.Getenv("FLUX_APP_NAME") + ":7070"
	}
	if c.ControlPort == 0 {
		c.ControlPort = 7071
	}
	if c.Secret == "" {
		c.Secret = os.Getenv("SLOT_SECRET")
	}
	if c.MatchDuration == 0 {
		c.MatchDuration = 10 * time.Second
	}
	if c.Poll == 0 {
		c.Poll = time.Second
	}
	if c.AllocationWait == 0 {
		c.AllocationWait = 30
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// How players join (Config.Joins).
const (
	JoinsSimulated = "simulated"
	JoinsClients   = "clients"
)

// room is the match the game is playing.
type room struct {
	ID      string
	Match   agentapi.MatchContext
	Players []string // players in the room, sorted
	Paused  bool
	done    chan struct{} // closed when the match ends
	stop    chan struct{} // closed when another match's end ends this one (EndTogether)
	asked   chan string   // receives the reason its seats ask it to end with (contract 1.7)
	// kicked are the players kicked from this match, by its seats or the control API: a simulated join whose verdict
	// comes after the kick does not bring them back.
	kicked map[string]bool
	// Seats are the seats given after the match started, as GET /v1/match/seats told them (contract 1.2).
	Seats []agentapi.SeatNotice
}

// kick takes the player out of the room for good, and reports whether they were in it.
func (r *room) kick(player string) bool {
	if r.kicked == nil {
		r.kicked = map[string]bool{}
	}
	r.kicked[player] = true
	n := len(r.Players)
	r.Players = slices.DeleteFunc(r.Players, func(p string) bool { return p == player })
	return len(r.Players) < n
}

// Game is a mock game server. Create it with New and run it with Run.
type Game struct {
	cfg      Config
	agent    *agentapi.ClientWithResponses
	listener []io.Closer
	control  *http.Server

	mu           sync.Mutex
	room         *room            // the match being played, the latest of several
	rooms        map[string]*room // by match ID; more than one with Config.Matches
	endRoom      chan string      // receives a reason to end the current match early
	draining     bool
	restartAfter bool
	restartNow   chan struct{}
	agentLost    chan struct{} // closed when the agent was out of reach (ExitOnAgentError)
	lostOnce     sync.Once
	stopped      bool
	broadcasts   []string
	logLevel     string
	configVer    string
	caps         []string
}

// New returns a mock game with cfg's defaults filled in.
func New(cfg Config) (*Game, error) {
	cfg.defaults()
	if cfg.Level < 0 || cfg.Level > 3 {
		return nil, fmt.Errorf("mockgame: level %d is not 0 to 3", cfg.Level)
	}
	if cfg.Joins != JoinsSimulated && cfg.Joins != JoinsClients {
		return nil, fmt.Errorf("mockgame: joins %q is not %s or %s", cfg.Joins, JoinsSimulated, JoinsClients)
	}
	if cfg.Matches > 1 && (cfg.Level != 1 || cfg.Joins != JoinsSimulated) {
		return nil, errors.New("mockgame: several matches need level 1 and simulated joins")
	}
	for p, t := range cfg.Transports {
		if !mockwire.Valid(t) || !slices.Contains(cfg.Ports, p) {
			return nil, fmt.Errorf("mockgame: transport %q for port %d", t, p)
		}
	}
	var opts []agentapi.ClientOption
	if !cfg.Misbehave.ExitOnAgentError { // retry a call the agent did not answer, as contract 1.1 advises
		opts = append(opts, agentapi.WithHTTPClient(&http.Client{Transport: retrying{next: http.DefaultTransport, every: cfg.Poll}}))
	}
	agent, err := agentapi.NewClientWithResponses(strings.TrimSuffix(cfg.AgentURL, "/")+"/v1", opts...)
	if err != nil {
		return nil, err
	}
	g := &Game{cfg: cfg, agent: agent, rooms: map[string]*room{}, endRoom: make(chan string, 1), restartNow: make(chan struct{}), agentLost: make(chan struct{})}
	g.caps = testkit.Capabilities(cfg.Level)
	if cfg.Level == 1 && cfg.Misbehave.OverclaimCapabilities {
		g.caps = []string{"snapshot", "spectate"}
	}
	if cfg.Level >= 1 && !cfg.Misbehave.NoMatchEnd {
		g.caps = append(g.caps, testkit.MatchEnd)
	}
	return g, nil
}

// Capabilities are the capabilities the game declares in hello.
func (g *Game) Capabilities() []string { return slices.Clone(g.caps) }

// ControlPort is the port its control API listens on (the first game port with ControlOnGamePort).
func (g *Game) ControlPort() int {
	if g.cfg.Misbehave.ControlOnGamePort {
		return g.cfg.Ports[0]
	}
	return g.cfg.ControlPort
}

// Run starts the game and returns its exit code: 0 for a clean exit (after a match, on `restart`, or when the agent
// says `exit` or `restart`), 1 for NonZeroExit. It returns early with ctx's error.
func (g *Game) Run(ctx context.Context) (int, error) {
	if err := g.listen(); err != nil {
		return 1, err
	}
	defer g.close()
	if g.cfg.Level >= 2 {
		if err := g.serveControl(); err != nil {
			return 1, err
		}
	}
	if g.cfg.Level == 0 || g.cfg.Misbehave.NoHello {
		return g.runLevel0(ctx)
	}
	return g.runIntegrated(ctx)
}

// listen opens every game port on Host: its transport (Config.Transports), else TCP and UDP echo.
func (g *Game) listen() error {
	for i, p := range g.cfg.Ports {
		if i > 0 && g.cfg.Misbehave.ListenFirstPort {
			break
		}
		addr := net.JoinHostPort(g.cfg.Host, strconv.Itoa(p))
		if t := g.cfg.Transports[p]; t != "" && t != mockwire.Echo {
			if err := g.serveTransport(t, addr); err != nil {
				return err
			}
			continue
		}
		if i == 0 && g.cfg.Misbehave.ControlOnGamePort && g.cfg.Level >= 2 {
			// The control API takes this TCP port (serveControl); UDP still echoes.
		} else {
			tl, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			g.listener = append(g.listener, tl)
			go func() {
				for {
					c, err := tl.Accept()
					if err != nil {
						return
					}
					go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
				}
			}()
		}
		ul, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		g.listener = append(g.listener, ul)
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, err := ul.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = ul.WriteTo(buf[:n], from)
			}
		}()
	}
	return nil
}

func (g *Game) close() {
	for _, l := range g.listener {
		_ = l.Close()
	}
	if g.control != nil {
		_ = g.control.Close()
	}
}

func (g *Game) arena(name string) string { return filepath.Join(g.cfg.DataDir, ".arena", name) }

func (g *Game) exitCode() int {
	if g.cfg.Misbehave.NonZeroExit {
		return 1
	}
	return 0
}

// runLevel0 plays one match from match.json, writes `ended` and exits; `restart` exits at once between matches, or
// after the match (at once with "now"); `drain` stops it taking a match.
func (g *Game) runLevel0(ctx context.Context) (int, error) {
	t := time.NewTicker(g.cfg.Poll)
	defer t.Stop()
	for {
		if _, err := os.Stat(g.arena("restart")); err == nil {
			return 0, nil
		}
		_, drainErr := os.Stat(g.arena("drain"))
		draining := drainErr == nil && !g.cfg.Misbehave.IgnoreDrain
		if b, err := os.ReadFile(g.arena("match.json")); err == nil && !draining {
			var m agentapi.MatchContext
			if err := json.Unmarshal(b, &m); err != nil {
				return 1, fmt.Errorf("mockgame: match.json: %w", err)
			}
			g.start(m, true)
			reason := g.play(ctx, m, true)
			g.finish(m.MatchId)
			results, _ := json.Marshal(map[string]any{"winner": firstPlayer(m), "reason": reason})
			if err := os.WriteFile(g.arena("ended"), results, 0o644); err != nil {
				return 1, err
			}
			return g.exitCode(), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-t.C:
		}
	}
}

func firstPlayer(m agentapi.MatchContext) string {
	if len(m.Players) == 0 {
		return ""
	}
	return m.Players[0].PlayerId
}

// runIntegrated is levels 1–3: hello, ready, heartbeats, and matches from the allocation long-poll.
func (g *Game) runIntegrated(ctx context.Context) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // ExitOnAgentError: an agent out of reach ends the process, and its match with it
		select {
		case <-g.agentLost:
			cancel()
		case <-ctx.Done():
		}
	}()
	if g.cfg.Misbehave.ExitOnAgentError {
		go g.watchAgent(ctx)
	}
	reply, err := g.hello(ctx)
	if err != nil {
		return 1, err
	}
	if reply == nil { // 409: the agent runs us as level 0
		return g.runLevel0(ctx)
	}
	if !g.cfg.Misbehave.SkipHeartbeats {
		every := time.Duration(reply.HeartbeatMs) * time.Millisecond
		if g.cfg.Misbehave.HeartbeatEvery > 0 {
			every = g.cfg.Misbehave.HeartbeatEvery
		}
		go g.heartbeats(ctx, every)
	}
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil {
		return 1, err
	}
	if g.cfg.Level == 3 {
		if _, err := g.agent.PostCapacityWithResponse(ctx, agentapi.Capacity{RoomsFree: 1, RoomsMax: 1}); err != nil {
			return 1, err
		}
	}
	if g.cfg.Matches > 1 {
		return g.runSeveral(ctx)
	}
	for {
		if g.shouldExit() {
			return 0, nil
		}
		if g.isDraining() {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-g.restartNow:
				return 0, nil
			case <-time.After(g.cfg.Poll):
			}
			continue
		}
		wait := g.cfg.AllocationWait
		resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 1, err
		}
		if resp.JSON200 == nil || g.isDraining() { // a draining game takes no new match, even one already sent
			continue
		}
		next, err := g.match(ctx, *resp.JSON200)
		if err != nil {
			return 1, err
		}
		if next != agentapi.Reset || g.cfg.Misbehave.NoReset || g.shouldExit() {
			return 0, nil
		}
	}
}

// hello declares the game; it returns nil after a 409.
func (g *Game) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	h := agentapi.Hello{Contract: testkit.Contract, Level: g.cfg.Level}
	if len(g.caps) > 0 { // the schema has no null list: a game without capabilities leaves the field out
		h.Capabilities = &g.caps
	}
	sdk := "mockgame/" + testkit.Contract
	h.Sdk = &sdk
	if !g.cfg.silent {
		h.Matches = &g.cfg.Matches
	}
	if g.cfg.Level >= 2 {
		port := g.ControlPort()
		h.ControlPort = &port
		h.Commands = &[]agentapi.Command{{Name: "echo", Schema: map[string]any{"type": "object"}}}
		maxRooms := 1
		h.Rooms = &struct {
			Max *int `json:"max,omitempty"`
		}{Max: &maxRooms}
	}
	for {
		resp, err := g.agent.HelloWithResponse(ctx, h)
		switch {
		case err == nil && resp.JSON200 != nil:
			return resp.JSON200, nil
		case err == nil && resp.StatusCode() == http.StatusConflict:
			return nil, nil
		case err == nil:
			return nil, fmt.Errorf("mockgame: hello: %s", resp.Status())
		}
		g.cfg.Log.Debug("agent not reachable yet", "err", err)
		select { // the agent may start after the game
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(g.cfg.Poll):
		}
	}
}

func (g *Game) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		hb := testkit.Beat()
		for _, r := range g.rooms {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: r.Match.MatchId, Players: len(r.Players)})
		}
		g.mu.Unlock()
		resp, err := g.agent.HeartbeatWithResponse(ctx, hb)
		if err != nil && g.cfg.Misbehave.ExitOnAgentError && ctx.Err() == nil {
			g.lostOnce.Do(func() { close(g.agentLost) })
		}
		if err != nil || resp.JSON200 == nil {
			continue
		}
		g.mu.Lock()
		if resp.JSON200.Drain && !g.cfg.Misbehave.IgnoreDrain {
			g.draining = true
		}
		if resp.JSON200.Restart {
			g.restartAfter = true
		}
		g.mu.Unlock()
	}
}

// watchAgent is ExitOnAgentError between heartbeats, one of which need not fall in a quick restart: it holds a connection
// to the agent, which ends with the agent's process.
func (g *Game) watchAgent(ctx context.Context) {
	u, err := url.Parse(g.cfg.AgentURL)
	if err != nil {
		return
	}
	const renew = 10 * time.Second // before a server drops a connection that says nothing
	for ctx.Err() == nil {
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", u.Host)
		if err == nil {
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			_ = c.SetReadDeadline(time.Now().Add(renew))
			_, err = c.Read(make([]byte, 1))
			stop()
			_ = c.Close()
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() == nil {
			g.lostOnce.Do(func() { close(g.agentLost) })
			return
		}
	}
}

func (g *Game) shouldExit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.restartAfter && len(g.rooms) == 0
}

func (g *Game) isDraining() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draining
}

// match confirms m, admits its players, plays it and reports its end; it returns the agent's `next`.
func (g *Game) match(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchEndedReplyNext, error) {
	g.start(m, false)
	if !g.cfg.Misbehave.NoConfirm {
		if d := g.cfg.Misbehave.ConfirmDelay; d > 0 {
			time.Sleep(d)
		}
		id := m.MatchId
		if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{MatchId: &id}); err != nil {
			return "", err
		}
	}
	for _, p := range m.Players {
		if g.cfg.Joins == JoinsClients {
			break // players join by connecting (players.go)
		}
		if err := g.simulateJoin(ctx, m.MatchId, p); err != nil {
			return "", err
		}
	}
	seatsCtx, stopSeats := context.WithCancel(ctx)
	seatsDone := make(chan struct{})
	go func() { defer close(seatsDone); g.readSeats(seatsCtx, m.MatchId) }()
	began := time.Now()
	reason := g.play(ctx, m, false)
	stopSeats()
	<-seatsDone
	g.finish(m.MatchId)
	endedID := g.endedID(m.MatchId)
	results := map[string]any{"winner": firstPlayer(m)}
	durationS := int(time.Since(began).Seconds())
	resp, err := g.agent.MatchEndedWithResponse(ctx, agentapi.MatchEnded{MatchId: endedID, Reason: reason, DurationS: &durationS, Results: &results})
	g.mu.Lock()
	if g.cfg.Matches == 1 || g.room == g.rooms[m.MatchId] {
		g.room = nil
	}
	delete(g.rooms, m.MatchId)
	if g.room == nil && g.cfg.Matches == 1 {
		clear(g.rooms) // a restored room goes with the match it came beside
	}
	g.mu.Unlock()
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		return "", fmt.Errorf("mockgame: match/ended: %s", resp.Status())
	}
	return resp.JSON200.Next, nil
}

// simulateJoin has p join the match with its seat, as a player connecting would: in the room once the agent admits it.
func (g *Game) simulateJoin(ctx context.Context, matchID string, p agentapi.Player) error {
	resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: matchID, PlayerId: p.PlayerId, Seat: p.Seat})
	if err != nil {
		return err
	}
	if resp.JSON200 == nil || (!resp.JSON200.Ok && !g.cfg.Misbehave.IgnoreJoinVerdict) {
		return nil // refused: never in the room, so no heartbeat counts it
	}
	// Admitted as its verdict comes, as a real game counts a player; a kick that came meanwhile holds.
	g.mu.Lock()
	if r := g.rooms[matchID]; r != nil && !r.kicked[p.PlayerId] && !slices.Contains(r.Players, p.PlayerId) {
		r.Players = append(r.Players, p.PlayerId)
		slices.Sort(r.Players)
	}
	g.mu.Unlock()
	return nil
}

// readSeats long-polls the seats given in the match after its start until ctx ends or the agent no longer holds it
// (contract 1.2): each is kept in the room, and with simulated joins its player joins with the new seat. A rejoin is
// the same player again: it keeps its place in the room. A call that fails is tried again after Poll.
func (g *Game) readSeats(ctx context.Context, matchID string) {
	if g.cfg.Misbehave.IgnoreSeats {
		return
	}
	after, wait := 0, g.cfg.AllocationWait
	for ctx.Err() == nil {
		resp, err := g.agent.GetSeatsWithResponse(ctx, &agentapi.GetSeatsParams{MatchId: matchID, After: &after, Wait: &wait})
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			_ = sleepCtx(ctx, g.cfg.Poll)
			continue
		case resp.StatusCode() == http.StatusNotFound:
			return
		case resp.JSON200 == nil:
			continue // 204: no seat before the wait ended
		}
		after = resp.JSON200.Next
		g.mu.Lock()
		if r := g.rooms[matchID]; r != nil {
			r.Seats = append(r.Seats, resp.JSON200.Seats...)
			if end := resp.JSON200.End; end != nil && !g.cfg.Misbehave.IgnoreMatchEnd {
				select {
				case r.asked <- end.Reason:
				default: // asked already
				}
			}
		}
		g.mu.Unlock()
		if g.cfg.Joins == JoinsClients {
			continue // players join by connecting (players.go)
		}
		for _, n := range resp.JSON200.Seats {
			if n.Kicked != nil && *n.Kicked {
				g.remove(ctx, matchID, n.Player.PlayerId)
				continue
			}
			if err := g.simulateJoin(ctx, matchID, n.Player); err != nil && ctx.Err() == nil {
				g.cfg.Log.Warn("a late seat's join", "err", err)
			}
		}
	}
}

// remove takes a player kicked from the match out of its room, and says so with players/left (contract 1.6).
func (g *Game) remove(ctx context.Context, matchID, playerID string) {
	if g.cfg.Misbehave.IgnoreKicks {
		return
	}
	g.mu.Lock()
	r := g.rooms[matchID]
	was := r != nil && r.kick(playerID)
	g.mu.Unlock()
	if !was {
		return
	}
	reason := "kicked"
	if _, err := g.agent.PlayerLeftWithResponse(ctx, agentapi.PlayerLeft{MatchId: matchID, PlayerId: playerID, Reason: &reason}); err != nil && ctx.Err() == nil {
		g.cfg.Log.Warn("a kicked player's leave", "err", err)
	}
}

// Seats returns the seats the current match was given after it started, as the game read them.
func (g *Game) Seats() []agentapi.SeatNotice {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room == nil {
		return nil
	}
	return slices.Clone(g.room.Seats)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// start opens m's room. At level 0 the match context's players are in it at once (there is no agent to ask);
// otherwise it starts empty, and each player is counted once the agent admits it (match, players.go).
func (g *Game) start(m agentapi.MatchContext, level0 bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var players []string
	if level0 && g.cfg.Joins == JoinsSimulated {
		for _, p := range m.Players {
			players = append(players, p.PlayerId)
		}
		slices.Sort(players)
	}
	g.room = &room{ID: "room-" + m.MatchId, Match: m, Players: players, done: make(chan struct{}), stop: make(chan struct{}), asked: make(chan string, 1)}
	g.rooms[m.MatchId] = g.room
	select { // drop a stale end request from an earlier match
	case <-g.endRoom:
	default:
	}
}

// finish tells the connected players the match is over.
func (g *Game) finish(matchID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := g.rooms[matchID]; r != nil && r.done != nil {
		close(r.done)
		r.done = nil
	}
}

// play waits for the match to end and returns why: its duration, an `end` call, a restart "now", or ctx. The match
// ends by its maxDurationS after allocatedAt at the latest (contract 1.0, plan P1.2 D15).
func (g *Game) play(ctx context.Context, m agentapi.MatchContext, level0 bool) string {
	limit := g.cfg.MatchDuration
	if m.MaxDurationS > 0 && !g.cfg.Misbehave.IgnoreMaxDuration {
		limit = min(limit, time.Until(m.AllocatedAt.Add(time.Duration(m.MaxDurationS)*time.Second)))
	}
	g.mu.Lock()
	stop, asked := g.rooms[m.MatchId].stop, g.rooms[m.MatchId].asked
	g.mu.Unlock()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	poll := time.NewTicker(g.cfg.Poll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return "abandoned"
		case <-timer.C:
			return "completed"
		case r := <-g.endRoom:
			return r
		case <-stop:
			return "completed"
		case r := <-asked:
			return r
		case <-g.restartNow:
			return "restart"
		case <-poll.C:
			if level0 {
				if b, err := os.ReadFile(g.arena("restart")); err == nil && strings.TrimSpace(string(b)) == "now" {
					return "restart"
				}
			}
		}
	}
}

// Room returns the current room, if any.
func (g *Game) Room() (id string, players []string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room == nil {
		return "", nil, false
	}
	return g.room.ID, slices.Clone(g.room.Players), true
}

var errNoRoom = errors.New("no such room")

// ParseMisbehaviour reads the Misbehaviour fields named in spec, comma-separated: a flag by name, a duration as
// Name=10s ("NoConfirm,ConfirmDelay=5s"), as MOCKGAME_MISBEHAVE gives them.
func ParseMisbehaviour(spec string) (Misbehaviour, error) {
	var m Misbehaviour
	v := reflect.ValueOf(&m).Elem()
	for item := range strings.SplitSeq(spec, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, value, hasValue := strings.Cut(item, "=")
		f := v.FieldByName(name)
		if !f.IsValid() {
			return m, fmt.Errorf("no misbehaviour %q", name)
		}
		switch {
		case f.Kind() == reflect.Bool && !hasValue:
			f.SetBool(true)
		case f.Type() == reflect.TypeFor[time.Duration]() && hasValue:
			d, err := time.ParseDuration(value)
			if err != nil {
				return m, fmt.Errorf("%s: %w", name, err)
			}
			f.SetInt(int64(d))
		default:
			return m, fmt.Errorf("%q takes %s", name, f.Type())
		}
	}
	return m, nil
}
