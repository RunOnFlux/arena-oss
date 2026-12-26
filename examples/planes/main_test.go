package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slottest"
	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

// answer is any message of the server.
type answer struct {
	state
	Plane  int
	How    string
	Reason string
	N      int
	X, Y   float64
}

// client is a player of the Go SDK.
type client struct {
	t     *testing.T
	c     *transport.Conn
	plane int
	how   string
}

func joins(ctx context.Context, t *testing.T, to *play.Assignment, id string) *client {
	t.Helper()
	c, first, err := play.Join(ctx, to, id, play.Options{Retry: 50 * time.Millisecond, Tries: 100})
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	var a answer
	if err := json.Unmarshal(first, &a); err != nil {
		t.Fatal(err)
	}
	return &client{t, c, a.Plane, a.How}
}

// until reads until a message is what is wanted.
func (c *client) until(ctx context.Context, want func(answer) bool) answer {
	c.t.Helper()
	for {
		m, err := c.c.Receive(ctx)
		if err != nil {
			c.t.Fatal(err)
		}
		var a answer
		if err := json.Unmarshal(m.Data, &a); err != nil {
			c.t.Fatalf("%s: %v", m.Data, err)
		}
		if want(a) {
			return a
		}
	}
}

func (c *client) say(m map[string]any) { send(c.c, m) }

func in(phase string) func(answer) bool { return func(a answer) bool { return a.Phase == phase } }

// serve runs the server with a match for ann and bob.
func serve(ctx context.Context, t *testing.T, r rules) (*mockagent.Agent, *play.Assignment) {
	t.Helper()
	a, err := mockagent.New(mockagent.Config{HeartbeatMs: 50, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	t.Setenv("AGENT_URL", srv.URL)
	t.Setenv("ARENA_PORTS", strconv.Itoa(port))
	t.Setenv("ARENA_DATA_DIR", t.TempDir()+"/home")
	env := slot.Env()
	go func() { _ = run(ctx, env, r) }()

	m := agentapi.MatchContext{MatchId: "m1", MatchToken: "t", Port: port, ContainerPort: port, MaxDurationS: 60}
	to := &play.Assignment{MatchID: "m1", Transports: []play.Transport{{Type: transport.WebSocket, URL: "ws://127.0.0.1:" + strconv.Itoa(port) + "/play"}}}
	for _, id := range []string{"ann", "bob"} {
		seat := mockagent.Seat("m1", id)
		m.Players = append(m.Players, agentapi.Player{PlayerId: id, Seat: seat})
		to.Seats = append(to.Seats, play.Seat{PlayerID: id, JoinToken: seat})
	}
	if _, err := a.Allocate(m); err != nil {
		t.Fatal(err)
	}
	return a, to
}

// TestPlanes plays a match over real connections: a person starts it, one comes late and takes over an AI plane, the first
// loses the connection and gets their plane back, one who says too far is put back, and a vote ends it.
func TestPlanes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	a, to := serve(ctx, t, rules{goal: 1000, waitMs: 60_000, shortMs: 100, roundMs: 4000, voteMs: 60_000})
	ann := joins(ctx, t, to, "ann")
	if ann.how != "new" {
		t.Errorf("ann's plane is %q", ann.how)
	}
	ann.say(map[string]any{"type": "ready"})
	if s := ann.until(ctx, in(flying)); len(s.Planes) != Planes || !s.Planes[1].AI || s.Planes[0].Name != "ann" {
		t.Errorf("the sky: %+v", s.Planes)
	}
	bob := joins(ctx, t, to, "bob")
	if bob.how != "took_over" || bob.plane != 1 {
		t.Errorf("bob's plane is %d, %q", bob.plane, bob.how)
	}

	// Far too far: placed elsewhere, on the way there.
	at := bob.until(ctx, func(a answer) bool { return a.Type == "placed" })
	bob.say(map[string]any{"type": "fly", "n": at.N, "x": Size, "y": at.Y})
	if to := bob.until(ctx, func(a answer) bool { return a.Type == "placed" }); to.N != at.N+1 || to.X > at.X+speed*2 {
		t.Errorf("from %+v to %+v", at, to)
	}

	ann.c.Close()
	bob.until(ctx, func(s answer) bool { return s.Phase == flying && s.Planes[ann.plane].AI })
	back := joins(ctx, t, to, "ann")
	if back.how != "back" || back.plane != ann.plane {
		t.Errorf("ann came back to plane %d, %q", back.plane, back.how)
	}
	back.until(ctx, in(voting))
	for _, c := range []*client{back, bob} {
		c.say(map[string]any{"type": "vote", "choice": stop})
		if end := c.until(ctx, func(a answer) bool { return a.Type == "ended" || a.Votes[stop] == 1 }); end.Type == "" {
			t.Error("no answer to a vote")
		}
	}
	if end := back.until(ctx, func(a answer) bool { return a.Type == "ended" }); end.Reason != "won" || end.Winner == "" {
		t.Errorf("the end: %+v", end)
	}
	if err := a.WaitFor(ctx, func(o mockagent.Observations) bool { return len(o.Ended) == 1 }); err != nil {
		t.Fatal(err)
	}
	e := a.Observed().Ended[0].Body
	data, _ := (*e.Results)["data"].(map[string]any)
	if scores, _ := data["scores"].(map[string]any); e.Reason != "won" || len(scores) != Planes || len((*e.Results)["players"].([]any)) != 2 {
		t.Errorf("ended %+v", e)
	}
}

// TestPlanesDeserted: a match only AI players are left in ends.
func TestPlanesDeserted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a, to := serve(ctx, t, rules{goal: 1000, waitMs: 1, shortMs: 1, roundMs: 60_000, voteMs: 60_000})
	ann := joins(ctx, t, to, "ann")
	ann.until(ctx, in(flying))
	ann.c.Close()
	if err := a.WaitFor(ctx, func(o mockagent.Observations) bool { return len(o.Ended) == 1 }); err != nil {
		t.Fatal("the match goes on without people")
	}
	if e := a.Observed().Ended[0].Body; e.Reason != "everyone_left" {
		t.Errorf("ended %+v", e)
	}
}

// TestPlanesApart plays five battles at once in one server, two people in each, and nothing of one shows in another.
func TestPlanesApart(t *testing.T) {
	slottest.Isolated(t, slottest.Game{
		Run: func(ctx context.Context, env slot.Environment) error { // a battle that waits its turn does not start
			return run(ctx, env, rules{goal: 1000, waitMs: 60_000, shortMs: 100, roundMs: 1500, voteMs: 60_000})
		},
		Play: func(p *slottest.Player, b []byte) {
			var a answer
			_ = json.Unmarshal(b, &a)
			switch a.Phase {
			case voting:
				p.Send([]byte(`{"type":"vote","choice":"stop"}`))
			case lobby:
				p.Send([]byte(`{"type":"ready"}`))
			}
		},
		Wait: func(p *slottest.Player) { p.Send([]byte(`{"type":"ping"}`)) }, // or the server takes them for gone
		Own: func(b []byte) (own []string) { // where planes are, which names no match
			var a answer
			_ = json.Unmarshal(b, &a)
			for _, p := range a.Planes {
				if p.X != 0 && p.X != Size && p.Y != 0 && p.Y != Size { // a corner is not one battle's
					own = append(own, fmt.Sprint("a plane at ", p.X, ",", p.Y))
				}
			}
			return own
		},
	})
}
