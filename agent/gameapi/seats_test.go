package gameapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// getSeats calls GET /v1/match/seats as a game would and returns the status and, for 200, the body.
func (r *rig) getSeats(matchID string, after, waitS int) (int, agentapi.MatchSeats) {
	r.t.Helper()
	q := url.Values{"matchId": {matchID}, "after": {strconv.Itoa(after)}, "wait": {strconv.Itoa(waitS)}}
	resp, err := http.Get(r.url + "/v1/match/seats?" + q.Encode())
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out agentapi.MatchSeats
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			r.t.Fatal(err)
		}
	}
	return resp.StatusCode, out
}

// TestSeatsAfterStart (contract 1.2; arena plan P2.3 T06, Q16): seats given in a running match reach the game through
// GET /v1/match/seats with their team, party and attributes, in order from after; the mock game reads them and its
// late player is admitted by the new seat; a rejoin carries rejoin; a match the slot does not hold is refused and
// answers 404, and a wait for a match that ends ends with 404; a leave the game reports becomes a match event.
func TestSeatsAfterStart(t *testing.T) {
	r := newRig(t, true)
	r.gameFor(1, mockgame.Misbehaviour{}, 4*time.Second)
	r.allocate(r.match("m1", 30))
	if e := r.event("m1"); e.GetConfirmed() == nil {
		t.Fatalf("first event %v, want confirmed", e)
	}
	team := int32(2)
	late := &natsapi.Player{PlayerId: "p3", PartyId: "party", Team: &team, Seat: r.seat("m1", "p3"), AttrsJson: []byte(`{"skill":7}`)}
	if reason := r.s.AddSeats("m1", []*natsapi.Player{late}, false); reason != "" {
		t.Fatalf("AddSeats: %s", reason)
	}
	// The game reads the seat and its player joins with it.
	deadline := time.Now().Add(wait)
	for {
		o := r.rec.Observed()
		read := slices.ContainsFunc(o.SeatReads, func(s mockagent.Timed[mockagent.SeatRead]) bool {
			return s.Body.MatchID == "m1" && len(s.Body.Seats) == 1 && s.Body.Seats[0].Player.PlayerId == "p3"
		})
		joined := slices.ContainsFunc(o.Joins, func(j mockagent.Timed[mockagent.Join]) bool {
			return j.Body.Request.PlayerId == "p3" && j.Body.Verdict.Ok
		})
		if read && joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the game did not read p3's seat and join it: reads %+v, joins %+v", o.SeatReads, o.Joins)
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, got := r.getSeats("m1", 0, 0)
	if code != http.StatusOK || got.Next != 1 || len(got.Seats) != 1 {
		t.Fatalf("seats from 0: %d %+v", code, got)
	}
	p := got.Seats[0].Player
	if p.Team == nil || *p.Team != 2 || p.PartyId == nil || *p.PartyId != "party" || p.Attrs == nil || (*p.Attrs)["skill"] != 7.0 ||
		got.Seats[0].Rejoin {
		t.Errorf("seat %+v", got.Seats[0])
	}
	// A rejoin: p1's seat again, with a fresh token; read from after 1.
	if reason := r.s.AddSeats("m1", []*natsapi.Player{{PlayerId: "p1", Seat: r.seat("m1", "p1")}}, true); reason != "" {
		t.Fatalf("AddSeats rejoin: %s", reason)
	}
	if code, got := r.getSeats("m1", 1, 0); code != http.StatusOK || got.Next != 2 || len(got.Seats) != 1 ||
		!got.Seats[0].Rejoin || got.Seats[0].Player.PlayerId != "p1" {
		t.Errorf("seats from 1: %d %+v", code, got)
	}
	// Nothing after 2: the wait ends with 204.
	if code, _ := r.getSeats("m1", 2, 0); code != http.StatusNoContent {
		t.Errorf("seats from 2: %d, want 204", code)
	}
	// A leave the game reports is a match event.
	body := `{"matchId":"m1","playerId":"p3","reason":"disconnected"}`
	resp, err := http.Post(r.url+"/v1/players/left", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	for {
		e := r.event("m1")
		if l := e.GetLeft(); l != nil {
			if l.GetPlayerId() != "p3" || l.GetReason() != "disconnected" {
				t.Errorf("left %v", l)
			}
			break
		}
	}
	// Refusals.
	if reason := r.s.AddSeats("m9", []*natsapi.Player{late}, false); reason != NoMatch {
		t.Errorf("a match not held: %q, want %q", reason, NoMatch)
	}
	if reason := r.s.AddSeats("m1", nil, false); reason != BadRequest {
		t.Errorf("no players: %q, want %q", reason, BadRequest)
	}
	if reason := r.s.AddSeats("m1", []*natsapi.Player{{PlayerId: "p4"}}, false); reason != BadRequest {
		t.Errorf("no seat: %q, want %q", reason, BadRequest)
	}
	if code, _ := r.getSeats("m9", 0, 0); code != http.StatusNotFound {
		t.Errorf("seats of a match not held: %d, want 404", code)
	}
	// A wait in progress ends with 404 at once when the match ends (here ended by the agent, before the game would).
	done := make(chan int, 1)
	began := time.Now()
	go func() { code, _ := r.getSeats("m1", 2, 30); done <- code }()
	time.Sleep(100 * time.Millisecond)
	r.s.end("m1", "test", 0, nil, "")
	select {
	case code := <-done:
		if code != http.StatusNotFound || time.Since(began) > 900*time.Millisecond {
			t.Errorf("a wait over the match's end: %d after %s, want 404 at once", code, time.Since(began))
		}
	case <-time.After(wait):
		t.Fatal("a wait over the match's end did not end")
	}
}

// TestSeatsKeptAcrossRestart: the seats given in a match are saved with it, so an agent that restarts (contract 1.1)
// still answers them.
func TestSeatsKeptAcrossRestart(t *testing.T) {
	r := newRig(t, true)
	r.gameFor(1, mockgame.Misbehaviour{}, 5*time.Second)
	r.allocate(r.match("m1", 30))
	if e := r.event("m1"); e.GetConfirmed() == nil {
		t.Fatalf("first event %v, want confirmed", e)
	}
	state := t.TempDir()
	r.s.cfg.StateDir = state // save from now on, as an agent with its volume does
	if reason := r.s.AddSeats("m1", []*natsapi.Player{{PlayerId: "p3", Seat: r.seat("m1", "p3")}}, false); reason != "" {
		t.Fatal(reason)
	}
	again, err := New(Config{SlotID: "s1", DataDir: t.TempDir(), StateDir: state, Ports: r.s.cfg.Ports,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	m := again.matches["m1"]
	if m == nil || len(m.seats) != 1 || m.seats[0].Player.PlayerId != "p3" {
		t.Fatalf("restored %+v", m)
	}
}
