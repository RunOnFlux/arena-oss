package gameapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// join has player join m1 with a good token and answers the agent's refusal, "" for none.
func (r *rig) join(player string) string {
	r.t.Helper()
	c, err := agentapi.NewClientWithResponses(r.url + "/v1")
	if err != nil {
		r.t.Fatal(err)
	}
	v, err := c.PlayerJoinedWithResponse(context.Background(), agentapi.PlayerJoined{MatchId: "m1", PlayerId: player, Seat: r.seat("m1", player)})
	switch {
	case err != nil || v.JSON200 == nil:
		r.t.Fatalf("players/joined: %v %v", v, err)
	case v.JSON200.Ok:
		return ""
	}
	return *v.JSON200.Reason
}

// kicked kicks player from m1 and answers what the platform is told.
func (r *rig) kicked(player string) (told bool, why string) {
	r.t.Helper()
	if why := r.s.Kick("m1", player, "cheating"); why != "" {
		r.t.Fatalf("kick %s: %s", player, why)
	}
	return r.s.TellKick(r.t.Context(), "m1", player, "cheating")
}

// left waits for the game's report that player left m1.
func (r *rig) left(player, reason string) {
	r.t.Helper()
	for {
		if l := r.event("m1").GetLeft(); l != nil {
			if l.GetPlayerId() != player || l.GetReason() != reason {
				r.t.Errorf("left %v, want %s, %s", l, player, reason)
			}
			return
		}
	}
}

// TestKick (arena plan P2.6 T17; contract 1.6).
func TestKick(t *testing.T) {
	within := func(d time.Duration) func(*rig) { return func(r *rig) { r.s.cfg.KickWithin = d } }
	start := func(t *testing.T, level int, mis mockgame.Misbehaviour, with ...func(*rig)) *rig {
		r := newRig(t, true)
		for _, f := range with {
			f(r)
		}
		if level < 2 {
			r.gameFor(level, mis, wait)
		} else {
			if err := r.s.WriteSecrets("5ec4e7", nil, nil); err != nil {
				t.Fatal(err)
			}
			g, err := mockgame.New(mockgame.Config{Level: level, Ports: []int{r.port}, Host: "127.0.0.1", DataDir: r.dir, AgentURL: r.url,
				ControlPort: testkit.FreePort(t), MatchDuration: wait, Poll: 50 * time.Millisecond, AllocationWait: 1, Misbehave: mis})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); _, _ = g.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			t.Cleanup(func() {
				if _, players, _ := g.Room(); slices.Contains(players, "p1") {
					t.Error("p1 is in the game's room after the kick")
				}
			})
		}
		r.allocate(r.match("m1", 60))
		if e := r.event("m1"); e.GetConfirmed() == nil {
			t.Fatalf("first event %v, want confirmed", e)
		}
		return r
	}

	t.Run("joined-refused", func(t *testing.T) {
		r := start(t, 1, mockgame.Misbehaviour{})
		if why := r.join("p1"); why != "" {
			t.Fatalf("p1 refused before the kick: %s", why)
		}
		if told, why := r.kicked("p1"); !told || why != "" {
			t.Errorf("told %v, %q", told, why)
		}
		if why := r.join("p1"); why != Kicked {
			t.Errorf("p1 joins again: %q, want %q", why, Kicked)
		}
		if _, why := r.s.Seated(t.Context(), "m1", "p1", r.seat("m1", "p1")); why != Kicked {
			t.Errorf("p1 for voice and text: %q, want %q", why, Kicked)
		}
		if why := r.s.AddSeats("m1", []*natsapi.Player{{PlayerId: "p1", Seat: r.seat("m1", "p1")}}, true); why != Kicked {
			t.Errorf("p1's seat given again: %q, want %q", why, Kicked)
		}
		if why := r.join("p3"); why != "" {
			t.Errorf("another player refused: %s", why)
		}
		if why := r.s.Kick("m9", "p1", ""); why != NoMatch {
			t.Errorf("a match not held: %q", why)
		}
		if why := r.s.Kick("m1", "", ""); why != BadRequest {
			t.Errorf("nobody named: %q", why)
		}
	})

	t.Run("seats-notice", func(t *testing.T) {
		r := start(t, 1, mockgame.Misbehaviour{})
		r.until("p1 in the match", func(g *natsapi.Game) bool { return len(g.GetMatches()) == 1 && g.GetMatches()[0].GetPlayers() == 1 })
		if k := r.s.State().GetKicks(); k != natsapi.Game_KICKS_TOLD {
			t.Errorf("announced %v", k)
		}
		for range 2 { // the same kick again: the game is told once
			if told, why := r.kicked("p1"); !told || why != "" {
				t.Errorf("told %v, %q", told, why)
			}
		}
		code, got := r.getSeats("m1", 0, 0)
		if code != http.StatusOK || len(got.Seats) != 1 {
			t.Fatalf("seats: %d %+v, want one entry", code, got)
		}
		if n := got.Seats[0]; n.Player.PlayerId != "p1" || n.Player.Seat != "" || n.Kicked == nil || !*n.Kicked || n.Reason == nil || *n.Reason != "cheating" || n.Rejoin {
			t.Errorf("the entry %+v", n)
		}
		r.left("p1", "kicked")
	})

	t.Run("control-api", func(t *testing.T) {
		r := start(t, 2, mockgame.Misbehaviour{IgnoreSeats: true}) // told by the control API alone
		r.until("p1 in the match", func(g *natsapi.Game) bool { return len(g.GetMatches()) == 1 && g.GetMatches()[0].GetPlayers() == 1 })
		if told, why := r.kicked("p1"); !told || why != "" {
			t.Errorf("told %v, %q", told, why)
		}
	})

	t.Run("not-heard", func(t *testing.T) { // it could read kicks and does not: refused all the same, and said so
		r := start(t, 1, mockgame.Misbehaviour{IgnoreSeats: true}, within(200*time.Millisecond))
		if told, why := r.kicked("p1"); told || why != NoAnswer {
			t.Errorf("told %v, %q, want %q", told, why, NoAnswer)
		}
		if why := r.join("p1"); why != Kicked {
			t.Errorf("p1 joins again: %q", why)
		}
		if code, _ := r.getSeats("m1", 0, 0); code != http.StatusOK { // it reads it after all
			t.Fatalf("seats: %d", code)
		}
		if told, why := r.kicked("p1"); !told {
			t.Errorf("after the game read it: %q", why)
		}
	})

	t.Run("older-contract", func(t *testing.T) { // one that would take the entry for a player joining gets none
		r := newRig(t, true)
		c, _ := agentapi.NewClientWithResponses(r.url + "/v1")
		if h, err := c.HelloWithResponse(t.Context(), agentapi.Hello{Contract: "1.5", Level: 1}); err != nil || h.JSON200 == nil {
			t.Fatalf("hello: %v %v", h, err)
		}
		_, _ = c.ReadyWithResponse(t.Context(), agentapi.Ready{})
		r.allocate(r.match("m1", 60))
		if k := r.s.State().GetKicks(); k != natsapi.Game_KICKS_NOT_TOLD {
			t.Errorf("announced %v", k)
		}
		if told, why := r.kicked("p1"); told || why != CannotTell {
			t.Errorf("told %v, %q, want %q", told, why, CannotTell)
		}
		if code, got := r.getSeats("m1", 0, 0); code != http.StatusNoContent {
			t.Errorf("seats: %d %+v, want none", code, got)
		}
		if why := r.join("p1"); why != Kicked {
			t.Errorf("p1 joins again: %q", why)
		}
	})

	t.Run("level-0", func(t *testing.T) {
		r := start(t, 0, mockgame.Misbehaviour{})
		if k := r.s.State().GetKicks(); k != natsapi.Game_KICKS_NOT_TOLD {
			t.Errorf("announced %v", k)
		}
		if told, why := r.kicked("p1"); told || why != CannotTell {
			t.Errorf("told %v, %q, want %q", told, why, CannotTell)
		}
	})

	t.Run("kept-across-restart", func(t *testing.T) {
		r := newRig(t, true)
		state := t.TempDir()
		r.s.cfg.StateDir, r.s.cfg.KickWithin = state, 100*time.Millisecond
		r.gameFor(1, mockgame.Misbehaviour{IgnoreSeats: true}, wait)
		r.allocate(r.match("m1", 60))
		if e := r.event("m1"); e.GetConfirmed() == nil {
			t.Fatalf("first event %v, want confirmed", e)
		}
		r.kicked("p1")
		again, err := New(Config{SlotID: "s1", DataDir: t.TempDir(), StateDir: state, Ports: r.s.cfg.Ports, Keys: r.s.cfg.Keys,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = again.Close() })
		if v := again.verifySeat(t.Context(), "m1", "p1", r.seat("m1", "p1")); v.Ok || *v.Reason != Kicked {
			t.Errorf("p1 after the agent's restart: %+v", v)
		}
		if v := again.verifySeat(t.Context(), "m1", "p3", r.seat("m1", "p3")); !v.Ok {
			t.Errorf("p3 after the agent's restart: %+v", v)
		}
		if n := again.matches["m1"].seats; len(n) != 1 || n[0].Kicked == nil { // the game may read it from the new agent
			t.Errorf("the entry after the restart: %+v", n)
		}
		if k := again.State().GetKicks(); k != natsapi.Game_KICKS_TOLD {
			t.Errorf("announced %v", k)
		}
	})
}
