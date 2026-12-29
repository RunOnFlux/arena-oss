package conformance

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// Item 12 (arena plan P2.11 T07, D8): a build with several matches per server is given that many at once. What it sends
// its players is not seen here (framework/slottest is a game's own test of that).

const (
	severalName = "several matches"
	severalWhat = "the game plays its build's matches at once and keeps them apart"
	// endApart is how far apart the matches' longest times are, and onTime how near its longest time a match that
	// reached it ends: less than half of it, so an end is one match's time and no other's.
	endApart = 2 * time.Second
	onTime   = 900 * time.Millisecond
	// maxProblems is how many of the things that went wrong the report names.
	maxProblems = 6
)

// several is item 12 as it runs: the matches at once, in the order of their ends.
type several struct {
	matches []agentapi.MatchContext
	ends    []time.Time // when each is over at the latest
}

// checkSeveral gives the game as many matches at once as it may hold, each on ports of its own, each with players, a map and a
// length of its own, and one match more once they are over.
func (s *session) checkSeveral(ctx context.Context, h agentapi.Hello, hellos int) error {
	n := min(s.o.Matches, len(s.o.Ports)/s.o.PortsPerMatch)
	if h.Matches != nil {
		n = min(n, *h.Matches)
	}
	if n < 2 { //nolint:mnd // several
		s.advise(12, severalName, severalWhat, viaAgentAPI, NotRun, "the build asks for %d matches per server and the game holds %d: it is given one at a time", s.o.Matches, max(n, 1))
		return nil
	}
	fail := func(problems ...string) error {
		if more := len(problems) - maxProblems; more > 0 {
			problems = append(problems[:maxProblems:maxProblems], fmt.Sprintf("and %d more", more))
		}
		s.add(12, severalName, severalWhat, viaAgentAPI, Fail, "%s", strings.Join(problems, "; "))
		return nil
	}
	// The match before must be over: its port holds one match at a time.
	if _, over, err := s.waitFor(ctx, s.last.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin), endedOnce(s.last.MatchId)); err != nil {
		return err
	} else if !over {
		s.add(12, severalName, severalWhat, viaAgentAPI, NotRun, "%s did not end by its maxDurationS, so no match could follow it", s.last.MatchId)
		return nil
	}

	// Long enough that a heartbeat falls when all are held.
	length := (s.o.MatchLength + 2*(s.o.Heartbeat+s.o.HeartbeatSlack)).Round(time.Second) + time.Second
	var g several
	for i := range n {
		m, err := s.severalMatch(ctx, i, length+time.Duration(i)*endApart)
		if err != nil {
			return fail(fmt.Sprintf("match %d of %d at once was not taken: %v", i+1, n, err))
		}
		g.matches = append(g.matches, m)
		g.ends = append(g.ends, m.AllocatedAt.Add(time.Duration(m.MaxDurationS)*time.Second))
	}
	first, last := g.matches[0], g.matches[n-1]

	o, ok, err := s.waitFor(ctx, last.AllocatedAt.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool { return len(g.confirmed(o)) == n })
	if err != nil {
		return err
	}
	if !ok {
		return fail(fmt.Sprintf("%d of %d matches given at once were confirmed within %s", len(g.confirmed(o)), n, s.o.ConfirmWithin))
	}
	seat, err := s.agent.Seat(ctx, first.MatchId, latePlayer)
	if err != nil {
		return err
	}
	// Whether it is read is item 11's; here, that it is taken for no other match. An agent before contract 1.2 gives none.
	if err := s.agent.AddSeats(ctx, first.MatchId, []agentapi.Player{{PlayerId: latePlayer, Seat: seat}}, false); err != nil {
		s.logf("no late seat in %s: %v", first.MatchId, err)
	}

	o, _, err = s.waitFor(ctx, g.ends[n-1].Add(s.o.ExitWithin), func(o mockagent.Observations) bool {
		return !slices.ContainsFunc(g.matches, func(m agentapi.MatchContext) bool { return !endedOnce(m.MatchId)(o) })
	})
	if err != nil {
		return err
	}
	if problems := g.apart(o, s.o); len(problems) > 0 {
		return fail(problems...)
	}

	next, err := s.matchOn(ctx, fmt.Sprintf("m_%s_next", s.o.App), last.ContainerPort, s.o.MatchLength, goodPlayer, badPlayer, nil)
	if err != nil {
		return fail(fmt.Sprintf("once they were over, the next match was not taken: %v", err))
	}
	s.last = next
	o, ok, err = s.waitFor(ctx, next.AllocatedAt.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Taken, func(t mockagent.Timed[string]) bool { return t.Body == next.MatchId })
	})
	switch {
	case err != nil:
		return err
	case len(o.Hellos) > hellos:
		return fail("the game said hello again: it did not play them in one process")
	case !ok:
		return fail(fmt.Sprintf("once they were over, the next match was not taken within %s", s.o.ConfirmWithin))
	}
	missing, detail, err := s.stillListening(ctx)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fail("after them a port no longer answers: " + detail)
	}
	s.add(12, severalName, severalWhat, viaAgentAPI, Pass, "%d matches at once on %d ports, each ended under its own ID, then %s with the same process", n, n*s.o.PortsPerMatch, next.MatchId)
	return nil
}

// stillListening asks the ports again for ConfirmWithin while one does not answer: a look has only a moment for each, in
// which a busy machine may not answer.
func (s *session) stillListening(ctx context.Context) (missing []Port, detail string, err error) {
	for until := time.Now().Add(s.o.ConfirmWithin); ; {
		if missing, detail, err = s.h.Listening(ctx); err != nil || len(missing) == 0 || time.Now().After(until) {
			return missing, detail, err
		}
		if err := sleep(ctx, poll); err != nil {
			return nil, "", err
		}
	}
}

func (s *session) severalMatch(ctx context.Context, i int, length time.Duration) (agentapi.MatchContext, error) {
	mapName := fmt.Sprintf("conformance-%d", i+1)
	return s.matchOn(ctx, fmt.Sprintf("m_%s_at_once_%d", s.o.App, i+1), s.o.Ports[i*s.o.PortsPerMatch].Number, length,
		fmt.Sprintf("%s_%d", goodPlayer, i+1), fmt.Sprintf("%s_%d", badPlayer, i+1), &mapName)
}

func endedOnce(id string) func(mockagent.Observations) bool {
	return func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == id })
	}
}

// confirmed is when each match was confirmed, for those that were.
func (g *several) confirmed(o mockagent.Observations) map[string]time.Time {
	at := map[string]time.Time{}
	for _, r := range o.Readies {
		if r.Body.MatchId == nil || !slices.ContainsFunc(g.matches, func(m agentapi.MatchContext) bool { return m.MatchId == *r.Body.MatchId }) {
			continue
		}
		if _, twice := at[*r.Body.MatchId]; !twice {
			at[*r.Body.MatchId] = r.At
		}
	}
	return at
}

// apart is what the agent saw of the matches that shows them mixed up; none is what a game that keeps them apart shows.
func (g *several) apart(o mockagent.Observations, opt Options) []string {
	var problems []string
	problem := func(format string, args ...any) { // each once, the ends first: they say most
		if p := fmt.Sprintf(format, args...); !slices.Contains(problems, p) {
			problems = append(problems, p)
		}
	}
	confirmed := g.confirmed(o)
	over := map[string]time.Time{}
	for i, m := range g.matches {
		n := 0
		for _, e := range o.Ended {
			if e.Body.MatchId == m.MatchId {
				if n++; n == 1 {
					over[m.MatchId] = e.At
				}
			}
		}
		if n == 0 {
			problem("%s was not reported ended by its maxDurationS (%d s) plus %s", m.MatchId, m.MaxDurationS, opt.ExitWithin)
			continue
		}
		if n > 1 {
			problem("%s was reported ended %d times", m.MatchId, n)
		}
		if end := over[m.MatchId]; end.Before(g.ends[i].Add(-onTime)) {
			// Over early is the game's right, all of them at once too, as when it gives up on empty matches. But at the
			// very time another's longest time is up, it was that match's end.
			for j, other := range g.matches[:i] {
				if d := end.Sub(g.ends[j]); d.Abs() < onTime {
					problem("%s was reported ended as %s's time was up, %s before its own", m.MatchId, other.MatchId, round(g.ends[i].Sub(end)))
				}
			}
		}
	}

	together := false
	for _, b := range o.Heartbeats {
		listed := 0
		for _, m := range g.matches {
			players, ok := testkit.Players(b.Body, m.MatchId)
			if ok {
				listed++
				if admitted := admittedTo(o, m.MatchId); players > admitted {
					problem("a heartbeat counts %d players in %s; the agent admitted %d", players, m.MatchId, admitted)
				}
				continue
			}
			// One sent before the confirmation may come after it.
			end, ended := over[m.MatchId]
			if b.At.After(confirmed[m.MatchId].Add(opt.HeartbeatSlack)) && (!ended || b.At.Before(end)) {
				problem("a heartbeat did not list %s while it was played", m.MatchId)
			}
		}
		together = together || listed == len(g.matches)
	}
	if !together {
		problem("no heartbeat listed all %d matches", len(g.matches))
	}

	for _, j := range o.Joins {
		for i, m := range g.matches {
			theirs := []string{fmt.Sprintf("%s_%d", goodPlayer, i+1), fmt.Sprintf("%s_%d", badPlayer, i+1)}
			if i == 0 {
				theirs = append(theirs, latePlayer)
			}
			if j.Body.Request.MatchId == m.MatchId && !slices.Contains(theirs, j.Body.Request.PlayerId) {
				problem("%s was joined to %s, which is not their match", j.Body.Request.PlayerId, m.MatchId)
			}
		}
	}
	return problems
}

// admittedTo counts the players the agent admitted to the match.
func admittedTo(o mockagent.Observations, matchID string) int {
	in := map[string]bool{}
	for _, j := range o.Joins {
		if j.Body.Request.MatchId == matchID && j.Body.Verdict.Ok {
			in[j.Body.Request.PlayerId] = true
		}
	}
	return len(in)
}
