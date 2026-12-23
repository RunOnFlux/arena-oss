package slot_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/transport"
)

// TestMatchListener (arena plan P2.11 T23, D10): with two ports per match and two matches at once, each match's named
// listener gets what comes in on its own port and nothing of the other's; a later match on the port gets nothing of the
// one before; the shared Accept keeps the ports nobody took.
func TestMatchListener(t *testing.T) {
	t.Parallel()
	l, err := transport.ListenAll(transport.Options{}, 0, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	ports := l.Ports()
	started := make(chan *slot.Match, 3)
	r := newRig(t, mockagent.Config{}, func(o *slot.Options) { o.Listener = l }, func(o slot.Options, g *game) *slot.Slot {
		return slot.NewPerMatch(o, func(m *slot.Match) slot.MatchHandler {
			started <- m
			return &room{g: g, m: m}
		})
	})
	r.up()
	give := func(id string, first int) *slot.Match {
		t.Helper()
		mc := agentapi.MatchContext{MatchId: id, MatchToken: "t", Port: 23411 + first, ContainerPort: ports[first], MaxDurationS: 60,
			Ports: &[]agentapi.MatchPort{{Name: "game", Port: 23411 + first, ContainerPort: ports[first], Protocol: agentapi.Both},
				{Name: "query", Port: 23412 + first, ContainerPort: ports[first+1], Protocol: agentapi.Tcp}}}
		if _, err := r.agent.Allocate(mc); err != nil {
			t.Fatal(err)
		}
		select {
		case m := <-started:
			return m
		case <-time.After(within):
			t.Fatal("no match started")
			return nil
		}
	}
	// call connects to a port and says so; the conn that got it reads the same words.
	call := func(port int, words string) *transport.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), within)
		defer cancel()
		c, err := transport.Dial(ctx, transport.Target{Type: transport.WebSocket, URL: fmt.Sprintf("ws://127.0.0.1:%d/play", port)}, transport.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.Send([]byte(words)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	type accepts interface {
		Accept(ctx context.Context) (*transport.Conn, error)
	}
	hears := func(who string, from accepts, words string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), within)
		defer cancel()
		c, err := from.Accept(ctx)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		c.Admit()
		msg, err := c.Receive(ctx)
		if err != nil || string(msg.Data) != words {
			t.Errorf("%s got %q %v, want %q", who, msg.Data, err, words)
		}
	}
	named := func(m *slot.Match, name string) *transport.Port {
		t.Helper()
		p, err := m.Listener(name)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	a, b := give("a", 0), give("b", 2)
	qa, qb := named(a, "query"), named(b, "query")
	if qa.Number() != ports[1] || qb.Number() != ports[3] || named(a, "query") != qa {
		t.Errorf("a's query is %d and b's %d, of %v", qa.Number(), qb.Number(), ports)
	}
	for i := range 5 { // both at once, b's first: whoever accepts, each hears its own port only
		words := fmt.Sprint(i)
		call(ports[3], "for b "+words)
		call(ports[1], "for a "+words)
		hears("a", qa, "for a "+words)
		hears("b", qb, "for b "+words)
	}
	call(ports[0], "a player") // the game's port is not taken: the server's own Accept answers it
	hears("the server", l, "a player")
	if _, err := a.Listener("voice"); !errors.Is(err, slot.ErrNoPort) {
		t.Errorf("a port it does not have: %v", err)
	}

	// a ends while something waits on its port: neither a nor the next match on the port is given the other's.
	waiting := make(chan error, 1)
	go func() { _, err := qa.Accept(context.WithoutCancel(t.Context())); waiting <- err }()
	a.End("", nil)
	select {
	case err := <-waiting:
		if !errors.Is(err, transport.ErrClosed) {
			t.Errorf("a's listener after its end: %v", err)
		}
	case <-time.After(within):
		t.Fatal("a's listener still waits")
	}
	if _, err := a.Listener("game"); !errors.Is(err, slot.ErrOver) {
		t.Errorf("a port of a match that is over: %v", err)
	}
	c := give("c", 0)
	qc := named(c, "query")
	call(ports[1], "for c")
	if _, err := qa.Accept(t.Context()); !errors.Is(err, transport.ErrClosed) {
		t.Errorf("a's listener answered for c: %v", err)
	}
	hears("c", qc, "for c")
	call(ports[3], "still b")
	hears("b", qb, "still b")
}

// TestMatchListenerOnePort: a match told one port, or by an agent before contract 1.4, has it as game and as "".
func TestMatchListenerOnePort(t *testing.T) {
	t.Parallel()
	m := &slot.Match{MatchContext: agentapi.MatchContext{ContainerPort: 7001}}
	for name, want := range map[string]bool{"": true, "game": true, "query": false} {
		if p, ok := m.PortNamed(name); ok != want || ok && p != 7001 {
			t.Errorf("%q: %d %v", name, p, ok)
		}
	}
}
