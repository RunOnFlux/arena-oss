package game

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/examples/web-game/wire"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slottest"
)

// The web game against the mock agent, in-process (arena plan P2.G T11): seats, the field sent to every player, a
// player leaving, the match's end and the next match. transport_test.go plays over each transport.

const (
	beat = 50 * time.Millisecond
	wait = 10 * time.Second
	tick = 10 * time.Millisecond
)

type web struct {
	agent *mockagent.Agent
	port  int
	tls   string // .arena/tls, with the slot certificate the mock agent wrote
	exit  chan int
}

// start runs the game against a new mock agent and waits for its first ready; tune changes the game's config.
func start(t *testing.T, agentCfg mockagent.Config, tune ...func(*Config)) *web {
	t.Helper()
	agentCfg.HeartbeatMs = int(beat / time.Millisecond)
	agentCfg.DataDir = t.TempDir()
	a, err := mockagent.New(agentCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	w := &web{agent: a, port: freePort(t), tls: agentCfg.DataDir + "/.arena/tls", exit: make(chan int, 1)}
	cfg := Config{AgentURL: srv.URL, Ports: []int{w.port}, TLSDir: w.tls, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		TickEvery: tick, IdleAfter: 20 * beat, AllocationWait: 1, RetryEvery: beat}
	for _, f := range tune {
		f(&cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		code, err := Run(ctx, cfg)
		if err != nil && ctx.Err() == nil {
			t.Errorf("run: %v", err)
		}
		w.exit <- code
	}()
	w.waitFor(t, "ready", func(o mockagent.Observations) bool { return len(o.Readies) > 0 })
	return w
}

// freePort finds a port free on both TCP and UDP.
func freePort(t *testing.T) int {
	t.Helper()
	for range 20 {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		_ = l.Close()
		if err == nil {
			_ = u.Close()
			return port
		}
	}
	t.Fatal("no port free on both TCP and UDP")
	return 0
}

func (w *web) waitFor(t *testing.T, what string, cond func(mockagent.Observations) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := w.agent.WaitFor(ctx, cond); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// allocate hands the game a match, and waits for the game to confirm it; "!name" is a player with a bad seat.
func (w *web) allocate(t *testing.T, id string, maxDuration time.Duration, players ...string) agentapi.MatchContext {
	t.Helper()
	m := agentapi.MatchContext{MatchId: id, MatchToken: "token-" + id, Port: 23411, ContainerPort: w.port,
		MaxDurationS: max(1, int(maxDuration/time.Second))}
	for _, p := range players {
		seat := mockagent.Seat(id, p)
		if p[0] == '!' {
			p, seat = p[1:], "forged"
		}
		m.Players = append(m.Players, agentapi.Player{PlayerId: p, Seat: seat})
	}
	m, err := w.agent.Allocate(m)
	if err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, "match "+id+" confirmed", func(o mockagent.Observations) bool {
		for _, r := range o.Readies {
			if r.Body.MatchId != nil && *r.Body.MatchId == id {
				return true
			}
		}
		return false
	})
	return m
}

func ended(id string) func(mockagent.Observations) bool {
	return func(o mockagent.Observations) bool {
		for _, e := range o.Ended {
			if e.Body.MatchId == id {
				return true
			}
		}
		return false
	}
}

func players(matchID string, n int) func(mockagent.Observations) bool {
	return func(o mockagent.Observations) bool {
		p, ok := -1, false
		for _, h := range o.Heartbeats {
			if c, found := testkit.Players(h.Body, matchID); found {
				p, ok = c, true
			}
		}
		return ok && p == n
	}
}

// peer is one player's connection, over any transport.
type peer struct {
	t    *testing.T
	name string
	rw   messages
}

// messages is a transport as a client sees it.
type messages interface {
	send(wire.Message) error
	recv(time.Duration) (wire.Message, error)
	close()
}

// dialWS connects to the game's WebSocket.
func dialWS(t *testing.T, port int) messages {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+strconv.Itoa(port)+Path, nil) //nolint:bodyclose // closed with the connection
	if err != nil {
		t.Fatal(err)
	}
	ws := &wsClient{c: c}
	t.Cleanup(ws.close)
	return ws
}

type wsClient struct{ c *websocket.Conn }

func (w *wsClient) send(m wire.Message) error {
	return w.c.Write(context.Background(), websocket.MessageText, wire.Encode(m))
}

func (w *wsClient) recv(within time.Duration) (wire.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	_, b, err := w.c.Read(ctx)
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(b)
}

func (w *wsClient) close() { _ = w.c.CloseNow() }

func (p *peer) send(m wire.Message) {
	p.t.Helper()
	if err := p.rw.send(m); err != nil {
		p.t.Fatalf("%s: send: %v", p.name, err)
	}
}

// expect returns the next message of type typ, skipping states and pongs unless typ is one of them.
func (p *peer) expect(typ string) wire.Message {
	p.t.Helper()
	until := time.Now().Add(wait)
	for time.Now().Before(until) {
		m, err := p.rw.recv(time.Until(until))
		if err != nil {
			p.t.Fatalf("%s: waiting for %s: %v", p.name, typ, err)
		}
		if m.Type == typ || (m.Type != wire.State && m.Type != wire.Pong) {
			return m
		}
	}
	p.t.Fatalf("%s: no %s", p.name, typ)
	return wire.Message{}
}

// stateWith returns the first state with n dots: the field of a match n players have joined.
func (p *peer) stateWith(n int) wire.Message {
	p.t.Helper()
	for range 100 {
		if s := p.expect(wire.State); len(s.Dots) == n {
			return s
		}
	}
	p.t.Fatalf("%s: no state with %d dots", p.name, n)
	return wire.Message{}
}

// join sends the player's join for m with its seat, and returns the game's answer.
func join(t *testing.T, rw messages, m agentapi.MatchContext, name string) (*peer, wire.Message) {
	t.Helper()
	p := &peer{t: t, name: name, rw: rw}
	seat := "none"
	for _, pl := range m.Players {
		if pl.PlayerId == name {
			seat = pl.Seat
		}
	}
	p.send(wire.Message{Type: wire.Join, MatchID: m.MatchId, PlayerID: name, Seat: seat})
	return p, p.expect(wire.Joined)
}

func mustJoin(t *testing.T, rw messages, m agentapi.MatchContext, name string) *peer {
	t.Helper()
	p, r := join(t, rw, m, name)
	if r.Type != wire.Joined || r.PlayerID != name || r.Width != fieldWidth || r.Height != fieldHeight || r.TickHz != int(time.Second/tick) {
		t.Fatalf("%s: joined %+v", name, r)
	}
	return p
}

// dot finds a player's dot in a state.
func dot(s wire.Message, id string) (wire.Dot, bool) {
	for _, d := range s.Dots {
		if d.ID == id {
			return d, true
		}
	}
	return wire.Dot{}, false
}

func TestWebGame(t *testing.T) {
	// A good seat is admitted; a bad one is refused with the agent's reason; another match is no_match; a first
	// message that is not a join is refused.
	t.Run("seats", func(t *testing.T) {
		w := start(t, mockagent.Config{})
		m := w.allocate(t, "m1", time.Minute, "good", "!bad")
		mustJoin(t, dialWS(t, w.port), m, "good")
		if _, r := join(t, dialWS(t, w.port), m, "bad"); r.Type != wire.Refused || r.Reason != "bad_signature" {
			t.Errorf("bad seat: %+v", r)
		}
		other := m
		other.MatchId = "m9"
		if _, r := join(t, dialWS(t, w.port), other, "good"); r.Type != wire.Refused || r.Reason != wire.NoMatch {
			t.Errorf("another match: %+v", r)
		}
		p := &peer{t: t, name: "rude", rw: dialWS(t, w.port)}
		p.send(wire.Message{Type: wire.Input, DX: 1})
		if r := p.expect(wire.Refused); r.Type != wire.Refused || r.Reason != wire.NotJoined {
			t.Errorf("input before join: %+v", r)
		}
		w.waitFor(t, "a heartbeat counting one player", players("m1", 1))
		if j := w.agent.Observed().Joins; len(j) != 2 {
			t.Errorf("%d players/joined, want 2 (the other match is never asked)", len(j))
		}
	})

	// Every player gets every dot each tick; a dot moves by its player's input; a ping comes back as a pong.
	t.Run("state to every player", func(t *testing.T) {
		w := start(t, mockagent.Config{})
		m := w.allocate(t, "m1", time.Minute, "a", "b")
		a, b := mustJoin(t, dialWS(t, w.port), m, "a"), mustJoin(t, dialWS(t, w.port), m, "b")
		for _, p := range []*peer{a, b} {
			s := p.stateWith(2)
			if _, okA := dot(s, "a"); !okA {
				t.Errorf("%s: state %+v, want both dots", p.name, s)
			}
		}
		// States queue on b's connection, so the next one may predate the input (a loaded machine handles the input
		// late): read on until a's dot moves, within wait.
		before, _ := dot(b.expect(wire.State), "a")
		a.send(wire.Message{Type: wire.Input, DX: -1})
		after := before
		for deadline := time.Now().Add(wait); before.X > 0 && after.X >= before.X && time.Now().Before(deadline); {
			after, _ = dot(b.expect(wire.State), "a")
		}
		if after.X >= before.X && before.X > 0 {
			t.Errorf("a held left: x %.1f, then %.1f", before.X, after.X)
		}
		a.send(wire.Message{Type: wire.Ping, T: 1234.5})
		if r := a.expect(wire.Pong); r.T != 1234.5 {
			t.Errorf("pong %+v", r)
		}
	})

	// A player who hangs up has left: the agent hears it, the others play on; the last one leaving ends the match.
	t.Run("a leave", func(t *testing.T) {
		w := start(t, mockagent.Config{})
		m := w.allocate(t, "m1", time.Minute, "a", "b")
		a, b := mustJoin(t, dialWS(t, w.port), m, "a"), mustJoin(t, dialWS(t, w.port), m, "b")
		w.waitFor(t, "two players", players("m1", 2))
		a.rw.close()
		w.waitFor(t, "a left", func(o mockagent.Observations) bool { return len(o.Lefts) == 1 })
		if l := w.agent.Observed().Lefts[0].Body; l.PlayerId != "a" || *l.Reason != "disconnected" {
			t.Errorf("left %+v", l)
		}
		w.waitFor(t, "one player", players("m1", 1))
		if s := b.stateWith(1); s.Dots[0].ID != "b" {
			t.Errorf("b sees %+v", s.Dots)
		}
		b.rw.close()
		w.waitFor(t, "match/ended", ended("m1"))
		if e := w.agent.Observed().Ended[0].Body; e.Reason != "completed" {
			t.Errorf("ended %+v", e)
		}
	})

	// A player silent for IdleAfter has left, though its connection is open.
	t.Run("a silent player", func(t *testing.T) {
		w := start(t, mockagent.Config{})
		m := w.allocate(t, "m1", time.Minute, "a")
		mustJoin(t, dialWS(t, w.port), m, "a")
		w.waitFor(t, "match/ended", ended("m1"))
		if l := w.agent.Observed().Lefts; len(l) != 1 || l[0].Body.PlayerId != "a" {
			t.Errorf("left %+v", l)
		}
	})

	// The contract's rule: with a player still in it, the match ends at maxDurationS after allocatedAt, and the
	// player is told.
	t.Run("the end at maxDurationS", func(t *testing.T) {
		w := start(t, mockagent.Config{}, func(c *Config) { c.IdleAfter = wait })
		m := w.allocate(t, "m1", time.Second, "a")
		a := mustJoin(t, dialWS(t, w.port), m, "a")
		if r := a.expect(wire.Ended); r.Type != wire.Ended || r.Reason != "max_duration" || r.MatchID != "m1" {
			t.Errorf("got %+v, want ended", r)
		}
		w.waitFor(t, "match/ended", ended("m1"))
		e := w.agent.Observed().Ended[0]
		if took := e.At.Sub(m.AllocatedAt); e.Body.Reason != "max_duration" || took < time.Second || took > 2*time.Second {
			t.Errorf("ended %+v after %s", e.Body, took)
		}
		if l := w.agent.Observed().Lefts; len(l) != 0 {
			t.Errorf("players/left after the end: %+v", l)
		}
	})

	// After match/ended answers reset, the game takes the next match in memory: an empty field, no restart.
	t.Run("reset for the next match", func(t *testing.T) {
		w := start(t, mockagent.Config{})
		m1 := w.allocate(t, "m1", time.Minute, "a")
		a := mustJoin(t, dialWS(t, w.port), m1, "a")
		a.rw.close()
		w.waitFor(t, "match/ended", ended("m1"))
		m2 := w.allocate(t, "m2", time.Minute, "b")
		if _, r := join(t, dialWS(t, w.port), m1, "a"); r.Type != wire.Refused || r.Reason != wire.NoMatch {
			t.Errorf("the old match: %+v", r)
		}
		b := mustJoin(t, dialWS(t, w.port), m2, "b")
		if s := b.expect(wire.State); len(s.Dots) != 1 || s.Dots[0].ID != "b" {
			t.Errorf("the next match's field: %+v", s.Dots)
		}
		if n := len(w.agent.Observed().Hellos); n != 1 {
			t.Errorf("%d hellos: the game restarted", n)
		}
	})

	// The same player joining again on a new connection (a reloaded page) keeps its seat and its dot; the old
	// connection is dropped without a players/left.
	t.Run("a rejoin", func(t *testing.T) {
		w := start(t, mockagent.Config{}, func(c *Config) { c.IdleAfter = wait })
		m := w.allocate(t, "m1", time.Minute, "a")
		mustJoin(t, dialWS(t, w.port), m, "a")
		again := mustJoin(t, dialWS(t, w.port), m, "a")
		if s := again.expect(wire.State); len(s.Dots) != 1 {
			t.Errorf("field %+v", s.Dots)
		}
		time.Sleep(10 * tick)
		if o := w.agent.Observed(); len(o.Lefts) != 0 || len(o.Ended) != 0 {
			t.Errorf("left %+v, ended %+v", o.Lefts, o.Ended)
		}
	})

	// Seats given after the start (contract 1.2): the players in the match are told of a late joiner, who joins with
	// the new seat and is seen by all; a player who left and is given their seat again is told as a rejoin and gets
	// their dot back where it was.
	t.Run("a late seat and a rejoin", func(t *testing.T) {
		w := start(t, mockagent.Config{}, func(c *Config) { c.IdleAfter = wait })
		m := w.allocate(t, "m1", time.Minute, "a")
		a := mustJoin(t, dialWS(t, w.port), m, "a")
		late := agentapi.Player{PlayerId: "b", Seat: mockagent.Seat("m1", "b")}
		if err := w.agent.AddSeats("m1", []agentapi.Player{late}, false); err != nil {
			t.Fatal(err)
		}
		if n := a.expect(wire.Seat); n.PlayerID != "b" || n.Rejoin || n.MatchID != "m1" {
			t.Fatalf("a was told %+v, want b's late seat", n)
		}
		m.Players = append(m.Players, late)
		b := mustJoin(t, dialWS(t, w.port), m, "b")
		was, _ := dot(a.stateWith(2), "b")
		if s := b.stateWith(2); len(s.Dots) != 2 {
			t.Fatalf("b sees %+v", s.Dots)
		}
		b.rw.close()
		w.waitFor(t, "b left", func(o mockagent.Observations) bool { return len(o.Lefts) == 1 })
		if err := w.agent.AddSeats("m1", []agentapi.Player{late}, true); err != nil {
			t.Fatal(err)
		}
		if n := a.expect(wire.Seat); n.PlayerID != "b" || !n.Rejoin {
			t.Fatalf("a was told %+v, want b's rejoin", n)
		}
		mustJoin(t, dialWS(t, w.port), m, "b")
		if now, ok := dot(a.stateWith(2), "b"); !ok || now.X != was.X || now.Y != was.Y {
			t.Errorf("b's dot %+v after the rejoin, was %+v", now, was)
		}
	})

	// When the agent answers match/ended with exit, the game exits 0.
	t.Run("exit after the match", func(t *testing.T) {
		w := start(t, mockagent.Config{Next: agentapi.Exit})
		w.allocate(t, "m1", time.Second)
		select {
		case c := <-w.exit:
			if c != 0 {
				t.Errorf("exit code %d", c)
			}
		case <-time.After(wait):
			t.Fatal("the game did not exit")
		}
	})
}

// TestKickedPlayerDropped (arena plan P2.6 T17): the game tells a kicked player, hangs up and takes their dot from the
// field; they cannot come back, and the others play on. The last one kicked ends the match.
func TestKickedPlayerDropped(t *testing.T) {
	w := start(t, mockagent.Config{}, func(c *Config) { c.IdleAfter = wait })
	m := w.allocate(t, "m1", time.Minute, "a", "b")
	a, b := mustJoin(t, dialWS(t, w.port), m, "a"), mustJoin(t, dialWS(t, w.port), m, "b")
	b.stateWith(2)
	if err := w.agent.Kick("m1", "a", "spam"); err != nil {
		t.Fatal(err)
	}
	if k := a.expect(wire.Kicked); k.MatchID != "m1" || k.Reason != "spam" {
		t.Errorf("a was told %+v", k)
	}
	if _, err := a.rw.recv(wait); err == nil {
		t.Error("a is still connected")
	}
	if s := b.stateWith(1); s.Dots[0].ID != "b" {
		t.Errorf("b sees %+v", s.Dots)
	}
	w.waitFor(t, "a left", func(o mockagent.Observations) bool {
		return len(o.Lefts) == 1 && o.Lefts[0].Body.PlayerId == "a" && *o.Lefts[0].Body.Reason == slot.Kicked
	})
	if _, r := join(t, dialWS(t, w.port), m, "a"); r.Type != wire.Refused || r.Reason != slot.Kicked {
		t.Errorf("a joins again: %+v", r)
	}
	if err := w.agent.Kick("m1", "b", ""); err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, "match/ended", ended("m1"))
}

// TestWebGameApart plays five matches at once in one server, two players in each, and nothing of one shows in another
// (arena plan P2.11 T11): each player sees its own match's dots, and the four matches that wait play on when the first
// ends.
func TestWebGameApart(t *testing.T) {
	seen := map[string]int{} // states each player got once its match was played
	var mu sync.Mutex
	slottest.Isolated(t, slottest.Game{
		Run: func(ctx context.Context, env slot.Environment) error {
			_, err := Run(ctx, Config{AgentURL: env.AgentURL, Ports: env.Ports(), TLSDir: filepath.Join(env.Volume, ".arena", "tls"),
				Log: slog.New(slog.DiscardHandler), TickEvery: tick, RetryEvery: beat})
			return err
		},
		Wait: func(p *slottest.Player) { p.Send(wire.Encode(wire.Message{Type: wire.Ping, T: 1})) },
		Play: func(p *slottest.Player, b []byte) {
			m, err := wire.Decode(b)
			if err != nil || m.Type != wire.State {
				return
			}
			mu.Lock()
			seen[p.ID]++
			n := seen[p.ID]
			mu.Unlock()
			if len(m.Dots) != 2 && n == 1 {
				t.Errorf("%s sees %d dots, want its match's 2", p.ID, len(m.Dots))
			}
			if n == 50 { // the match ends when both have left
				p.Leave()
			}
		},
	})
}
