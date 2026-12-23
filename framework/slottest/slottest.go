// Package slottest tests a game made with framework/slot (docs/framework.md). Isolated plays several matches at once in
// one server, over real connections, and fails when one match shows in another. FluxArena's build check can't: it
// watches what the server tells the agent, not what it tells its players.
package slottest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

// The defaults of Game.
const (
	DefaultMatches = slot.DefaultPerMatch
	DefaultTimeout = time.Minute
)

const (
	perMatch  = 2                      // players in each match
	settle    = 100 * time.Millisecond // for an end to reach the players of a match it is not of
	more      = 500 * time.Millisecond // for what else is wrong to show, once something is
	waitEvery = time.Second            // between two calls of Game.Wait
	stopWait  = 15 * time.Second       // for the server to stop: more than slot.DefaultShutdownWait
	heartbeat = 50                     // ms
)

// Game is the server under test and how its players play.
type Game struct {
	// Run runs the server until ctx ends, as the program's main does.
	Run func(ctx context.Context, env slot.Environment) error
	// Play is called with each message a player gets, once the player's match is to be played, and first with the last
	// one it got before. It answers with p.Send, so that the match ends in the end, or leaves with p.Leave.
	Play func(p *Player, msg []byte)

	// Wait is called each second for a player whose match is not played yet: send what your clients send to stay, such
	// as a ping, if your server hangs up on a silent player (transport.Limits.Idle).
	Wait func(p *Player)
	// Join connects and joins with the player's seat, and answers the server's first message. By default it is
	// play.Join, the Web SDK's join.
	Join func(ctx context.Context, to *play.Assignment, playerID string) (*transport.Conn, []byte, error)
	// Own lists what in a message can only be of the player's match, besides the IDs, which are always looked for: a
	// random place, a card dealt. A value seen in two matches fails the test. Without it, state that names nobody can
	// be shared unseen.
	Own func(msg []byte) []string
	// Match sets what else the i-th match has: its map, mode or config.
	Match func(i int, m *agentapi.MatchContext)
	// Ports are the names of the ports each match gets, for a build with several ports per match, such as game and query:
	// players join on the first. One, game, by default.
	Ports []string
	// Matches is how many play at once (5), and Path where players connect (/play).
	Matches int
	Path    string
	// Timeout bounds the whole test (1 min).
	Timeout time.Duration
}

// Player is one of a match's two players.
type Player struct {
	MatchID, ID string

	conn *transport.Conn
	left bool // it hung up itself
	last []byte
	in   chan []byte // what the server sent, closed when it hung up
}

// Send sends the server a message.
func (p *Player) Send(b []byte) { _ = p.conn.Send(b) } // a server that hung up is seen by the reader

// Leave hangs up.
func (p *Player) Leave() {
	p.left = true
	p.conn.Close()
}

// match is a match under test.
type match struct {
	id      string
	players []*Player
	on      chan struct{} // closed when it is to be played
}

// Isolated runs the server, puts two players in each of its matches, plays the first to its end while the others wait,
// then those together. It fails when a player gets a message that names another match or its players, or a value of
// another match (Game.Own); when a match ends, or hangs up on its players, before it is played; when a result or a
// player who left is reported for another match; and when a match does not end.
func Isolated(t *testing.T, g Game) {
	t.Helper()
	for _, c := range isolated(t.Context(), t.TempDir(), g) {
		t.Error(c)
	}
}

// run is one call of isolated.
type run struct {
	g       Game
	agent   *mockagent.Agent
	matches []*match

	mu    sync.Mutex
	stop  context.CancelCauseFunc // ends the test, with errFound once something crossed
	over  bool                    // the test hangs up itself from here on
	found []string
	seen  map[string]string // Game.Own's values, and the match each was first seen in
}

// errFound ends a test that has found what it looks for.
var errFound = errors.New("slottest: something crossed")

func (r *run) report(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.found, s) {
		r.found = append(r.found, s)
	}
	if len(r.found) == 1 && r.stop != nil {
		time.AfterFunc(more, func() { r.stop(errFound) })
	}
}

// isolated is what crossed, or why the test could not be done.
func isolated(ctx context.Context, dir string, g Game) []string {
	if len(g.Ports) == 0 {
		g.Ports = []string{"game"}
	}
	if g.Matches == 0 {
		g.Matches = DefaultMatches
	}
	if g.Timeout == 0 {
		g.Timeout = DefaultTimeout
	}
	if g.Path == "" {
		g.Path = transport.DefaultPath
	}
	if g.Join == nil {
		g.Join = func(ctx context.Context, to *play.Assignment, id string) (*transport.Conn, []byte, error) {
			c, joined, err := play.Join(ctx, to, id, play.Options{Retry: 20 * time.Millisecond, Tries: 500})
			return c, joined, err
		}
	}
	r := &run{g: g, seen: map[string]string{}}
	ctx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()
	if err := r.play(ctx, dir); err != nil && !errors.Is(err, errFound) {
		r.report("%v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.found
}

func (r *run) play(ctx context.Context, dir string) error {
	var err error
	if r.agent, err = mockagent.New(mockagent.Config{HeartbeatMs: heartbeat, DataDir: dir}); err != nil {
		return err
	}
	srv := httptest.NewServer(r.agent.Handler())
	defer srv.Close()
	ports, err := freePorts(r.g.Matches * len(r.g.Ports))
	if err != nil {
		return err
	}
	list := make([]string, len(ports))
	for i, p := range ports {
		list[i] = strconv.Itoa(p)
	}
	env := map[string]string{"AGENT_URL": srv.URL, "ARENA_PORTS": strings.Join(list, ","), "ARENA_DATA_DIR": filepath.Join(dir, "home")}

	// The server stops last, once its players are gone.
	serving, stop := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan error, 1)
	go func() { stopped <- r.g.Run(serving, slot.EnvFrom(func(k string) string { return env[k] })) }()
	defer func() {
		stop()
		select {
		case <-stopped: //nolint:errcheck // an early stop is reported below; after the test it says nothing
		case <-time.After(stopWait):
			r.report("the server did not stop")
		}
	}()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r.mu.Lock()
	r.stop = cancel
	r.mu.Unlock()
	go func() {
		select {
		case err := <-stopped:
			stopped <- err
			cancel(fmt.Errorf("the server stopped before its matches were over: %w", errors.Join(err, context.Canceled)))
		case <-ctx.Done():
		}
	}()

	var playing sync.WaitGroup
	defer playing.Wait()
	defer func() { // ends the players' readers
		r.mu.Lock()
		r.over = true
		r.mu.Unlock()
		for _, m := range r.matches {
			for _, p := range m.players {
				if p.conn != nil {
					p.conn.Close()
				}
			}
		}
	}()
	for i := range r.g.Matches {
		if err := r.start(ctx, i, ports[i*len(r.g.Ports):(i+1)*len(r.g.Ports)], &playing); err != nil {
			return errors.Join(err, context.Cause(ctx))
		}
	}

	first, rest := r.matches[0], r.matches[1:]
	close(first.on)
	if err := r.ended(ctx, first); err != nil {
		return err
	}
	select {
	case <-time.After(settle):
	case <-ctx.Done():
	}
	for _, e := range r.agent.Observed().Ended {
		if e.Body.MatchId != first.id {
			r.report("match %s ended (%s) while only %s was played", e.Body.MatchId, e.Body.Reason, first.id)
		}
	}
	for _, m := range rest {
		close(m.on)
	}
	for _, m := range rest {
		if err := r.ended(ctx, m); err != nil {
			return err
		}
	}
	r.told()
	return nil
}

// ways are how a port is reached.
func (r *run) ways(port int) []play.Transport {
	host := "127.0.0.1:" + strconv.Itoa(port) + r.g.Path
	return []play.Transport{{Type: transport.WebTransport, URL: "https://" + host, CertSHA256: r.agent.CertSHA256()},
		{Type: transport.WebSocket, URL: "ws://" + host}}
}

// start gives the server the i-th match and joins its players.
func (r *run) start(ctx context.Context, i int, ports []int, playing *sync.WaitGroup) error {
	letter := string(rune('a' + i))
	m := &match{id: "arena-match-" + letter, on: make(chan struct{})}
	mc := agentapi.MatchContext{MatchId: m.id, MatchToken: "token-" + letter, Port: ports[0], ContainerPort: ports[0], MaxDurationS: int(r.g.Timeout.Seconds()) + 1}
	to := &play.Assignment{MatchID: m.id}
	theirs := make([]agentapi.MatchPort, len(ports))
	for n, port := range ports {
		theirs[n] = agentapi.MatchPort{Name: r.g.Ports[n], Port: port, ContainerPort: port, Protocol: agentapi.Both}
		to.Ports = append(to.Ports, play.Port{Name: r.g.Ports[n], Host: "127.0.0.1", Port: port, Protocol: "both", Transports: r.ways(port)})
	}
	mc.Ports, to.Transports = &theirs, to.Ports[0].Transports
	for n := range perMatch {
		id := fmt.Sprintf("arena-player-%s%d", letter, n+1)
		seat := mockagent.Seat(m.id, id)
		mc.Players = append(mc.Players, agentapi.Player{PlayerId: id, Seat: seat})
		to.Seats = append(to.Seats, play.Seat{PlayerID: id, JoinToken: seat})
		m.players = append(m.players, &Player{MatchID: m.id, ID: id, in: make(chan []byte)})
	}
	if r.g.Match != nil {
		r.g.Match(i, &mc)
	}
	if _, err := r.agent.Allocate(mc); err != nil {
		return err
	}
	r.matches = append(r.matches, m)
	for n, p := range m.players {
		by := *to
		way := n % len(to.Transports)
		by.Transports = to.Transports[way : way+1] // one by each
		c, joined, err := r.g.Join(ctx, &by, p.ID)
		if err != nil {
			return fmt.Errorf("%s could not join %s by %s: %w", p.ID, m.id, by.Transports[0].Type, err)
		}
		p.conn, p.last = c, joined
		r.look(p, joined)
		playing.Go(func() { r.read(p) })
		playing.Go(func() { r.follow(m, p) })
	}
	return nil
}

// read passes on what the server sends the player.
func (r *run) read(p *Player) {
	defer close(p.in)
	for {
		m, err := p.conn.Receive(context.Background()) // ended by Close
		if err != nil {
			return
		}
		p.in <- m.Data
	}
}

// follow looks at what the player gets, and plays once the match is on.
func (r *run) follow(m *match, p *Player) {
	on, playing := m.on, false
	waiting := time.NewTicker(waitEvery)
	defer waiting.Stop()
	for {
		select {
		case <-waiting.C:
			if !playing && r.g.Wait != nil {
				r.g.Wait(p)
			}
		case <-on:
			on, playing = nil, true
			r.g.Play(p, p.last)
		case b, ok := <-p.in:
			if !ok {
				select {
				case <-m.on:
				default:
					r.mu.Lock()
					over := r.over
					r.mu.Unlock()
					if !over {
						r.report("match %s hung up on %s before it was played", m.id, p.ID)
					}
				}
				return
			}
			r.look(p, b)
			p.last = b
			if playing && !p.left {
				r.g.Play(p, b)
			}
		}
	}
}

// look finds what in a message is not of the player's match.
func (r *run) look(p *Player, msg []byte) {
	if name := foreign(p.MatchID, msg, r.g.Matches); name != "" {
		r.report("%s of match %s got a message that names %s: %.300q", p.ID, p.MatchID, name, msg)
	}
	if r.g.Own == nil {
		return
	}
	for _, v := range r.g.Own(msg) {
		r.mu.Lock()
		of, known := r.seen[v]
		if !known {
			r.seen[v] = p.MatchID
		}
		r.mu.Unlock()
		if known && of != p.MatchID {
			r.report("match %s sent its players %s, which is of match %s", p.MatchID, v, of)
			return
		}
	}
}

// foreign is another match's ID, or its player's, in b.
func foreign(matchID string, b []byte, matches int) string {
	for i := range matches {
		letter := string(rune('a' + i))
		if matchID == "arena-match-"+letter {
			continue
		}
		for _, name := range []string{"arena-match-" + letter, "arena-player-" + letter} {
			if bytes.Contains(b, []byte(name)) {
				return name
			}
		}
	}
	return ""
}

// ended waits until the match's end is reported.
func (r *run) ended(ctx context.Context, m *match) error {
	err := r.agent.WaitFor(ctx, func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == m.id })
	})
	if err != nil {
		return fmt.Errorf("match %s did not end: %w", m.id, context.Cause(ctx))
	}
	return nil
}

// told looks at what the server told the agent: results and players of another match.
func (r *run) told() {
	o := r.agent.Observed()
	for _, e := range o.Ended {
		if e.Body.Results == nil {
			continue
		}
		b, err := json.Marshal(*e.Body.Results)
		if err != nil {
			slog.Warn("slottest: a result can't be read", "err", err)
			continue
		}
		if name := foreign(e.Body.MatchId, b, r.g.Matches); name != "" {
			r.report("match %s was reported with a result that names %s: %.300q", e.Body.MatchId, name, b)
		}
	}
	for _, l := range o.Lefts {
		if name := foreign(l.Body.MatchId, []byte(l.Body.PlayerId), r.g.Matches); name != "" {
			r.report("%s was reported to have left match %s", l.Body.PlayerId, l.Body.MatchId)
		}
	}
}

// freePorts are n ports free on TCP and UDP.
func freePorts(n int) ([]int, error) {
	var ports []int
	for len(ports) < n {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			return nil, err
		}
		defer func() { _ = l.Close() }() // held until all are chosen
		port := l.Addr().(*net.TCPAddr).Port
		if u, err := net.ListenPacket("udp", ":"+strconv.Itoa(port)); err == nil {
			_ = u.Close()
			ports = append(ports, port)
		}
	}
	return ports, nil
}
