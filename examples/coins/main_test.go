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

// TestCoins plays a whole match against the mock agent with two players of the Go SDK, one coming back midway: one of
// them wins, both are told, and the agent gets the result.
func TestCoins(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	go func() { _ = run(ctx, slot.Env()) }()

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
	// The game asks for no news of late players, but their seats are read all the same: the platform's build check wants it.
	if err := a.WaitFor(ctx, func(o mockagent.Observations) bool { return len(o.Readies) == 2 }); err != nil {
		t.Fatal(err)
	}
	if err := a.AddSeats("m1", []agentapi.Player{{PlayerId: "late", Seat: mockagent.Seat("m1", "late")}}, false); err != nil {
		t.Fatal(err)
	}
	if err := a.WaitFor(ctx, func(o mockagent.Observations) bool { return len(o.SeatReads) > 0 }); err != nil {
		t.Fatal("the late seat was not read")
	}
	won := make(chan string, 2)
	for _, id := range []string{"ann", "bob"} {
		go func() { won <- chase(ctx, t, to, id, id == "bob") }()
	}
	first, second := <-won, <-won
	if first != second || first != "ann" && first != "bob" {
		t.Errorf("winners %q and %q", first, second)
	}
	if err := a.WaitFor(ctx, func(o mockagent.Observations) bool { return len(o.Ended) == 1 }); err != nil {
		t.Fatal(err)
	}
	e := a.Observed().Ended[0].Body
	places := map[any]any{}
	for _, p := range (*e.Results)["players"].([]any) {
		one := p.(map[string]any)
		if places[one["playerId"]] = one["place"]; one["playerId"] == first && one["score"] != float64(Goal) {
			t.Errorf("the winner's score: %v", one)
		}
	}
	if e.Reason != "won" || len(places) != 2 || places[first] != 1.0 {
		t.Errorf("ended %+v, places %v", e, places)
	}
}

// chase runs after the coin until the match ends, and answers the winner it was told.
func chase(ctx context.Context, t *testing.T, to *play.Assignment, id string, comesBack bool) string {
	c, _, err := play.Join(ctx, to, id, play.Options{Retry: 50 * time.Millisecond, Tries: 100})
	for states := 0; err == nil; {
		var got transport.Message
		if got, err = c.Receive(ctx); err != nil {
			break
		}
		var m message
		if err = json.Unmarshal(got.Data, &m); err != nil {
			break
		}
		switch m.Type {
		case "ended":
			return m.Winner
		case "state":
			send(c, message{Type: "move", X: m.Coin.X, Y: m.Coin.Y})
			if states++; comesBack && states == 10 {
				c.Close()
				c, _, err = play.Join(ctx, to, id, play.Options{})
			}
		}
	}
	t.Errorf("%s: %v", id, err)
	return ""
}

// TestCoinsApart plays five races at once in one server, two players in each, and nothing of one shows in another (arena
// plan P2.11 T10).
func TestCoinsApart(t *testing.T) {
	slottest.Isolated(t, slottest.Game{
		Run: run,
		Play: func(p *slottest.Player, b []byte) {
			if m := (message{}); json.Unmarshal(b, &m) == nil && m.Coin != nil {
				to, _ := json.Marshal(message{Type: "move", X: m.Coin.X, Y: m.Coin.Y})
				p.Send(to)
			}
		},
		Wait: func(p *slottest.Player) { p.Send([]byte(`{"type":"ping"}`)) }, // or the server takes them for gone
		Own: func(b []byte) []string { // where a race's coin is, which names no player
			m := message{}
			if json.Unmarshal(b, &m) != nil || m.Coin == nil {
				return nil
			}
			return []string{fmt.Sprint("the coin at ", *m.Coin)}
		},
	})
}
