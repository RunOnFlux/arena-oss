package conformance

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// These checks read what the mock agent observed; they do not touch Docker.

// checkHeartbeats is item 3's first half: at least min heartbeats, each every ± slack after the one before.
func checkHeartbeats(beats []mockagent.Timed[agentapi.Heartbeat], every, slack time.Duration, minBeats int) (Status, string) {
	for i := 1; i < len(beats); i++ {
		if d := beats[i].At.Sub(beats[i-1].At); d < every-slack || d > every+slack {
			return Fail, fmt.Sprintf("heartbeat %d came %s after the one before; expected %s ± %s", i+1, round(d), every, slack)
		}
	}
	if len(beats) < minBeats {
		return Fail, fmt.Sprintf("%d heartbeat(s) arrived; at least %d expected, every %s", len(beats), minBeats, every)
	}
	return Pass, fmt.Sprintf("%d heartbeats, every %s ± %s", len(beats), every, slack)
}

// checkSeat is item 4: after the agent refused refused's seat in matchID, the game's heartbeats for the match no
// longer count that player. It reads the last heartbeat for the match after the refusal and before the match ended. A
// player whose leave was reported before the heartbeat ahead of that one is not counted as admitted: item 13 has a player
// kicked, whose place a refused one would else take unseen.
func checkSeat(o mockagent.Observations, matchID, refused string) (Status, string) {
	var refusedAt time.Time
	admitted, joined := 0, map[string]time.Time{}
	for _, j := range o.Joins {
		if j.Body.Request.MatchId != matchID {
			continue
		}
		if j.Body.Verdict.Ok {
			admitted++
			joined[j.Body.Request.PlayerId] = j.At
		} else if j.Body.Request.PlayerId == refused {
			refusedAt = j.At
		}
	}
	if refusedAt.IsZero() {
		return NotRun, fmt.Sprintf("the game sent no players/joined for player %s, whose seat is bad, so the check could not run", refused)
	}
	end := time.Time{}
	for _, e := range o.Ended {
		if e.Body.MatchId == matchID {
			end = e.At
		}
	}
	last := -1
	var at, before time.Time // of that heartbeat and the one ahead of it
	for _, b := range o.Heartbeats {
		if b.At.Before(refusedAt) || (!end.IsZero() && b.At.After(end)) {
			continue
		}
		if n, ok := testkit.Players(b.Body, matchID); ok {
			last, before, at = n, at, b.At
		}
	}
	if last < 0 {
		return NotRun, "no heartbeat for the match came after the agent refused the seat, so the check could not run"
	}
	for _, l := range o.Lefts {
		if in, ok := joined[l.Body.PlayerId]; ok && l.Body.MatchId == matchID && l.At.After(in) && l.At.Before(before) {
			admitted--
			delete(joined, l.Body.PlayerId)
		}
	}
	if last > admitted {
		return Fail, fmt.Sprintf("after the agent refused %s, the game still counts %d player(s) in the match; the agent admitted %d", refused, last, admitted)
	}
	return Pass, fmt.Sprintf("refused %s; the game counts %d player(s), as admitted", refused, last)
}

// unauthenticated is how a control call without the slot secret went: item 2 when nothing serves the endpoint
// (connection refused, 405, 501, or 404 where the spec gives none), item 5 when it is answered with anything but 401
// or not answered in time.
func unauthenticated(e Endpoint, r mockagent.CallReply, within time.Duration) (item int, problem string) {
	call := e.Method + " /v1" + e.Path
	switch {
	case r.TimedOut:
		return 5, fmt.Sprintf("%s: no answer within %s", call, within)
	case r.Error != "":
		return 2, fmt.Sprintf("%s (%s): nothing serves it: %s", call, e.Capability, r.Error)
	case r.Status == http.StatusUnauthorized:
		return 0, ""
	case (r.Status == http.StatusNotFound && !e.Answers404) || r.Status == http.StatusMethodNotAllowed || r.Status == http.StatusNotImplemented:
		return 2, fmt.Sprintf("%s (%s): nothing serves it: %d", call, e.Capability, r.Status)
	}
	return 5, fmt.Sprintf("%s: answered %d without the slot secret; expected 401", call, r.Status)
}

// checkKept judges what a restarted agent observed of matchID (item 10, advice): no hello, a heartbeat, every heartbeat
// before match/ended listing the match, and match/ended itself.
func checkKept(o mockagent.Observations, matchID string) (Status, string) {
	end := slices.IndexFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == matchID })
	switch {
	case len(o.Hellos) > 0:
		return Fail, "the game said hello again after the agent restarted: a hello is a new process, and the agent ends its matches"
	case len(o.Heartbeats) == 0:
		return Fail, "no heartbeat reached the restarted agent"
	case end < 0:
		return Fail, fmt.Sprintf("match/ended for %s never reached the restarted agent: retry a call the agent did not answer", matchID)
	}
	for _, h := range o.Heartbeats {
		if _, listed := testkit.Players(h.Body, matchID); !listed && h.At.Before(o.Ended[end].At) {
			return Fail, fmt.Sprintf("a heartbeat before match/ended did not list %s: the restarted agent ends it as agent_restarted", matchID)
		}
	}
	return Pass, fmt.Sprintf("kept %s: %d heartbeat(s) and match/ended reached the restarted agent", matchID, len(o.Heartbeats))
}
