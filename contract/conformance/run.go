package conformance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// The agent's driver address inside its container, and the contract's ports (contract/testkit/cmd/mockagent).
const (
	driverAddr  = "127.0.0.1:7090"
	agentPort   = 7070 // the agent API (plan P1.2 D1)
	controlPort = 7071 // the control API's default (plan P1.2 D1)
)

// poll is how often the suite looks at the agent's observations and the game container.
const poll = 250 * time.Millisecond

// cleanupWithin bounds removing the containers, network and volume at the end of a run.
const cleanupWithin = 30 * time.Second

// The two players of every match the suite hands out: one with a seat the agent accepts, one with a bad seat.
const (
	goodPlayer = "p_admitted"
	badPlayer  = "p_badseat"
	badSeat    = "not-a-seat-token"
	// latePlayer is given a seat in the first match after it started (item 11, contract 1.2), and then kicked from it (item
	// 13, contract 1.6).
	latePlayer = "p_late"
)

// Run checks the game image o.Image with the Docker harness, as `arena contract test` does, and returns the report.
// An error means the suite itself could not run (Docker, an image that cannot be pulled); a game that breaks the
// contract is a report with failed checks.
func Run(ctx context.Context, o Options) (*Report, error) { return RunWith(ctx, &Docker{}, o) }

// RunWith checks a game through harness h (arena plan P2.2 D4): Docker locally, Live on a test node. The checks are
// the same; each says how h observed it. A harness serves one run.
func RunWith(ctx context.Context, h Harness, o Options) (*Report, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	how := h.Observing()
	s := &session{o: o, h: h, how: how, report: &Report{Image: o.Image, Harness: how.Harness, Level: -1}}
	defer h.Close()
	st, err := h.Start(ctx, o)
	if err != nil {
		return nil, err
	}
	s.agent, s.started, s.game, s.agentURL = st.Agent, st.At, st.GameHost, st.AgentURL
	if err := s.play(ctx); err != nil {
		return nil, err
	}
	if s.report.Passed() {
		s.report.Level = min(s.report.Accepted, MaxLevel)
	} else {
		s.report.GameLog = h.GameLog(context.WithoutCancel(ctx))
	}
	return s.report, nil
}

type session struct {
	o      Options
	h      Harness
	how    Observing
	report *Report
	agent  Agent

	started        time.Time             // when the game started
	game, agentURL string                // the game's host as the agent reaches it; AGENT_URL
	last           agentapi.MatchContext // the last match handed out
}

func (s *session) logf(format string, args ...any) { logf(s.o.Log, format, args...) }

func logf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, "conformance: "+format+"\n", args...)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// waitFor polls the observations until cond holds (true), the deadline passes or the game is seen to exit (false).
func (s *session) waitFor(ctx context.Context, deadline time.Time, cond func(mockagent.Observations) bool) (mockagent.Observations, bool, error) {
	for {
		o, err := s.agent.Observed(ctx)
		if err != nil {
			return o, false, err
		}
		if cond(o) {
			return o, true, nil
		}
		st, err := s.h.Game(ctx)
		if err != nil {
			return o, false, err
		}
		if st.exited() || time.Now().After(deadline) {
			o, err := s.agent.Observed(ctx) // what arrived meanwhile
			return o, err == nil && cond(o), err
		}
		if err := sleep(ctx, poll); err != nil {
			return o, false, err
		}
	}
}

// play runs the checks in order: ports, then hello decides the level 0 or level 1 path.
func (s *session) play(ctx context.Context) error {
	if err := s.checkPorts(ctx); err != nil {
		return err
	}
	o, said, err := s.waitFor(ctx, s.started.Add(s.o.HelloWithin), func(o mockagent.Observations) bool { return len(o.Hellos) > 0 })
	if err != nil {
		return err
	}
	if said {
		s.report.Declared, s.report.Accepted = o.Hellos[0].Body.Level, o.Level
		if n := o.Hellos[0].Body.Matches; n != nil {
			s.report.Matches = *n
		}
		s.logf("hello: level %d declared, %d accepted", s.report.Declared, s.report.Accepted)
		if !s.checkHello(o) {
			if s.o.Quick {
				return s.quickLevel0(ctx)
			}
			return s.level0(ctx)
		}
	} else {
		s.logf("no hello within %s: the game runs at level 0", s.o.HelloWithin)
	}
	if !said || s.report.Accepted == 0 {
		if s.o.Quick {
			return s.quickLevel0(ctx)
		}
		return s.level0(ctx)
	}
	return s.level1(ctx, o.Hellos[0].Body)
}

// checkPorts is items 1 and 9's ports: every declared port listens on every address with its declared protocol
// within PortsWithin of the start, and answers the agent, as the harness sees them (Docker: the sockets in the game's
// network namespace; live: each port answering from the agent's container).
func (s *session) checkPorts(ctx context.Context) error {
	deadline := s.started.Add(s.o.PortsWithin)
	var missing []Port
	var detail string
	var openAt time.Time
	for {
		m, d, err := s.h.Listening(ctx)
		missing, detail = m, d
		if err == nil && len(missing) == 0 {
			openAt = time.Now()
			break
		}
		st, serr := s.h.Game(ctx)
		if serr != nil {
			return serr
		}
		if st.exited() || time.Now().After(deadline) {
			break
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
	const what = "the game's ports listen on 0.0.0.0 within "
	if len(missing) == 0 {
		s.add(1, "ports", what+s.o.PortsWithin.String(), s.how.Ports, Pass, "%s, %s after the start", detail, round(openAt.Sub(s.started)))
	} else {
		s.add(1, "ports", what+s.o.PortsWithin.String(), s.how.Ports, Fail, "%s", detail)
	}
	const reachWhat = "the game listens on its build's ports, reachable from the agent"
	if problems := s.h.Unreachable(ctx); len(problems) == 0 {
		s.add(9, "ports", reachWhat, s.how.Reach, Pass, "%s answers on %v", s.game, s.o.Ports)
	} else {
		s.add(9, "ports", reachWhat, s.how.Reach, Fail, "%s", strings.Join(problems, "; "))
	}
	return nil
}

// checkHello is item 2's hello: valid against the schema, with a contract major the agent supports. It returns
// false when the agent refused the hello (409), so the game must carry on at level 0; an invalid hello the agent
// still accepted fails the check and the game is checked at the level accepted.
func (s *session) checkHello(o mockagent.Observations) bool {
	const what = "hello is valid against the contract's schema"
	h := o.Hellos[0].Body
	if major, _, _ := strings.Cut(h.Contract, "."); major != strconv.Itoa(testkit.Major) {
		s.add(2, "hello", what, viaAgentAPI, Fail, "contract %s; the agent supports %s and answered 409, so the game should run at level 0", h.Contract, testkit.Contract)
		return false
	}
	switch {
	case len(o.HelloRaw) == 0:
		s.add(2, "hello", what, viaAgentAPI, Fail, "the hello body was not recorded")
	default:
		if err := validate("agent", "Hello", o.HelloRaw[0]); err != nil {
			s.add(2, "hello", what, viaAgentAPI, Fail, "%v", err)
		} else {
			s.add(2, "hello", what, viaAgentAPI, Pass, "contract %s, level %d, capabilities %v", h.Contract, h.Level, caps(h))
		}
	}
	return true
}

func caps(h agentapi.Hello) []string {
	if h.Capabilities == nil {
		return nil
	}
	return *h.Capabilities
}

// match hands out match n: two players, one whose seat the agent accepts and one whose seat it refuses.
func (s *session) match(ctx context.Context, n int) (agentapi.MatchContext, error) {
	return s.matchFor(ctx, n, s.o.MatchLength)
}

// matchFor is match with a maxDurationS of length.
func (s *session) matchFor(ctx context.Context, n int, length time.Duration) (agentapi.MatchContext, error) {
	m, err := s.matchOn(ctx, fmt.Sprintf("m_%s_%d", s.o.App, n), s.o.Ports[0].Number, length, goodPlayer, badPlayer, nil)
	if err == nil {
		s.last = m
	}
	return m, err
}

// matchOn hands out match id on a port, to a player whose seat the agent accepts and one whose seat it refuses.
func (s *session) matchOn(ctx context.Context, id string, port int, length time.Duration, good, bad string, mapName *string) (agentapi.MatchContext, error) {
	seat, err := s.agent.Seat(ctx, id, good)
	if err != nil {
		return agentapi.MatchContext{}, err
	}
	m, err := s.agent.Allocate(ctx, agentapi.MatchContext{
		MatchId: id, MatchToken: "conformance", Port: port, ContainerPort: port, Ports: s.o.groupFrom(port), Map: mapName,
		MaxDurationS: int(length / time.Second),
		Players:      []agentapi.Player{{PlayerId: good, Seat: seat}, {PlayerId: bad, Seat: badSeat}},
	})
	if err == nil {
		s.logf("match %s handed out", id)
	}
	return m, err
}

// level0 is item 9's exit: the game plays the match from match.json and exits with code 0. A game that has not
// ended the match by its maxDurationS (plus ExitWithin) gets `restart` with "now", which it must also exit 0 on.
func (s *session) level0(ctx context.Context) error {
	const what = "a level 0 game exits with code 0 after a match"
	st, err := s.h.Game(ctx)
	if err != nil {
		return err
	}
	if st.exited() {
		s.add(9, "exit", what, s.how.Exit, Fail, "the game exited with code %d before a match", st.ExitCode)
		return nil
	}
	m, err := s.match(ctx, 1)
	if err != nil {
		return err
	}
	ex, err := s.h.WaitExit(ctx, m.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin))
	if err != nil {
		return err
	}
	how := "after its match"
	if !ex.Exited {
		s.logf("the game is still running after maxDurationS; writing restart now")
		if err := s.agent.RequestRestart(ctx, true); err != nil {
			return err
		}
		how = "on restart \"now\", since it had not ended its match by maxDurationS"
		if ex, err = s.h.WaitExit(ctx, time.Now().Add(s.o.ExitWithin)); err != nil {
			return err
		}
	}
	switch {
	case !ex.Exited:
		s.add(9, "exit", what, s.how.Exit, Fail, "the game did not exit within %s of restart \"now\"", s.o.ExitWithin)
	case !ex.Clean:
		s.add(9, "exit", what, s.how.Exit, Fail, "the game %s %s", ex.Detail, how)
	default:
		s.add(9, "exit", what, s.how.Exit, Pass, "%s %s", ex.Detail, how)
	}
	return nil
}

// quickLevel0 is the quick check of a level 0 game, whose ports answered: it runs still. What it does with a match, only a
// match played out shows.
func (s *session) quickLevel0(ctx context.Context) error {
	const what = "a level 0 game runs and waits for its match"
	st, err := s.h.Game(ctx)
	if err != nil {
		return err
	}
	if st.exited() {
		s.add(9, "exit", what, s.how.Exit, Fail, "the game exited with code %d before a match", st.ExitCode)
		return nil
	}
	s.add(9, "exit", what, s.how.Exit, Pass, "it runs")
	return nil
}

// level1 is items 1 (control port), 2, 3, 4, 5 and 8 for a game that said hello, then item 10's advice.
func (s *session) level1(ctx context.Context, h agentapi.Hello) error {
	s.add(9, "agent", "the game reaches the agent at AGENT_URL", viaAgentAPI, Pass, "hello reached %s", s.agentURL)
	endpoints, err := ControlEndpoints(h.Level, caps(h))
	if err != nil {
		return err
	}
	port := controlPort
	if h.ControlPort != nil {
		port = *h.ControlPort
	}
	if len(endpoints) > 0 {
		const what = "the control port is not one of the game's published ports"
		if slices.Contains(numbers(s.o.Ports), port) {
			s.add(1, "control port", what, s.how.ControlPort, Fail, "controlPort %d is one of the build's ports %v", port, s.o.Ports)
		} else {
			s.add(1, "control port", what, s.how.ControlPort, Pass, "controlPort %d", port)
		}
	}

	m1, err := s.match(ctx, 1)
	if err != nil {
		return err
	}
	clients, err := s.h.StartClients(ctx, m1)
	if err != nil {
		return err
	}
	confirmed := func(id string) func(mockagent.Observations) bool {
		return func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
				return r.Body.MatchId != nil && *r.Body.MatchId == id
			})
		}
	}
	const confirmWhat = "an allocation is confirmed within "
	if o, ok, err := s.waitFor(ctx, m1.AllocatedAt.Add(s.o.ConfirmWithin), confirmed(m1.MatchId)); err != nil {
		return err
	} else if ok {
		at := o.Readies[slices.IndexFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
			return r.Body.MatchId != nil && *r.Body.MatchId == m1.MatchId
		})].At
		s.add(3, "confirm", confirmWhat+s.o.ConfirmWithin.String(), viaAgentAPI, Pass, "confirmed after %s", round(at.Sub(m1.AllocatedAt)))
	} else {
		s.add(3, "confirm", confirmWhat+s.o.ConfirmWithin.String(), viaAgentAPI, Fail, "%s not confirmed within %s", m1.MatchId, s.o.ConfirmWithin)
	}
	if s.o.Quick { // the match is dropped with the restart that follows a check
		if len(endpoints) > 0 {
			return s.checkControl(ctx, h, port, endpoints)
		}
		return nil
	}
	if err := s.checkSeats(ctx, m1); err != nil {
		return err
	}
	if err := s.checkKick(ctx, m1, h.Contract); err != nil {
		return err
	}

	ended := func(id string) func(mockagent.Observations) bool {
		return func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == id })
		}
	}
	o, over, err := s.waitFor(ctx, m1.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin), ended(m1.MatchId))
	if err != nil {
		return err
	}
	status, detail := checkSeat(o, m1.MatchId, badPlayer)
	if status == NotRun {
		detail += "; " + s.h.ClientsSaid(ctx, clients)
	}
	s.add(4, "seat", "a player whose seat the agent refuses is not admitted", viaAgentAPI, status, "%s", detail)

	if err := s.checkReset(ctx, over, len(o.Hellos)); err != nil {
		return err
	}
	// Give the heartbeats time to reach MinHeartbeats: that many intervals, each at its latest, after hello.
	enough := o.Hellos[0].At.Add(time.Duration(s.o.MinHeartbeats+1) * (s.o.Heartbeat + s.o.HeartbeatSlack))
	o, _, err = s.waitFor(ctx, enough, func(o mockagent.Observations) bool { return len(o.Heartbeats) > s.o.MinHeartbeats })
	if err != nil {
		return err
	}
	beats := o.Heartbeats
	if st, err := s.h.Game(ctx); err != nil {
		return err
	} else if !st.Known {
		beats = firstRun(o)
	}
	status, detail = checkHeartbeats(beats, s.o.Heartbeat, s.o.HeartbeatSlack, s.o.MinHeartbeats)
	s.add(3, "heartbeats", fmt.Sprintf("heartbeats every %s ± %s", s.o.Heartbeat, s.o.HeartbeatSlack), viaAgentAPI, status, "%s", detail)

	if s.o.Matches > 1 {
		if err := s.checkSeveral(ctx, h, len(o.Hellos)); err != nil {
			return err
		}
	}

	if len(endpoints) > 0 { // a game that ignores the secret may act on these calls
		if err := s.checkControl(ctx, h, port, endpoints); err != nil {
			return err
		}
	}
	return s.checkAgentRestart(ctx) // last: the agent forgets what it observed
}

// checkAgentRestart is item 10, contract 1.1's advice (agent.yaml, Agent restarts): the suite restarts the agent's
// container at once, as a crash does, while the game plays a match, and the game keeps it: it does not exit or say
// hello again, its heartbeats reach the restarted agent and list the match until match/ended, and match/ended reaches
// the restarted agent.
func (s *session) checkAgentRestart(ctx context.Context) error {
	const what = "the game keeps its match through an agent restart"
	if st, err := s.h.Game(ctx); err != nil {
		return err
	} else if st.exited() {
		s.advise(10, "agent restart", what, s.how.AgentRestart, NotRun, "the game exited before (code %d)", st.ExitCode)
		return nil
	}
	if s.how.AgentRestart == "" {
		s.advise(10, "agent restart", what, notObserved, NotRun, "the %s harness cannot restart the agent", s.how.Harness)
		return nil
	}
	// The match before must be over: a slot's port holds one match at a time.
	prev := s.last
	_, over, err := s.waitFor(ctx, prev.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == prev.MatchId })
	})
	if err != nil {
		return err
	}
	if !over {
		s.advise(10, "agent restart", what, s.how.AgentRestart, NotRun, "%s did not end by its maxDurationS, so no match could follow it", prev.MatchId)
		return nil
	}
	// Long enough that the restart, which takes a few seconds, falls within the match.
	length := s.o.MatchLength + s.o.ExitWithin
	m, err := s.matchFor(ctx, 3, length)
	if err != nil {
		return err
	}
	_, ok, err := s.waitFor(ctx, m.AllocatedAt.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
			return r.Body.MatchId != nil && *r.Body.MatchId == m.MatchId
		})
	})
	if err != nil {
		return err
	}
	if !ok {
		s.advise(10, "agent restart", what, s.how.AgentRestart, NotRun, "%s was not confirmed within %s", m.MatchId, s.o.ConfirmWithin)
		return nil
	}
	s.logf("restarting the agent during %s", m.MatchId)
	if err := s.h.RestartAgent(ctx); err != nil {
		return err
	}
	back := time.Now()
	ended := func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == m.MatchId })
	}
	beat := back.Add(2 * (s.o.Heartbeat + s.o.HeartbeatSlack)) // a heartbeat is due by then
	deadline := m.AllocatedAt.Add(length + s.o.ExitWithin)
	if deadline.Before(beat) {
		deadline = beat
	}
	o, _, err := s.waitFor(ctx, deadline, func(o mockagent.Observations) bool { return ended(o) && len(o.Heartbeats) > 0 })
	if err != nil {
		return err
	}
	st, err := s.h.Game(ctx)
	if err != nil {
		return err
	}
	status, detail := checkKept(o, m.MatchId)
	if st.exited() {
		status, detail = Fail, fmt.Sprintf("the game exited with code %d after the agent restarted: its match is lost", st.ExitCode)
	}
	s.advise(10, "agent restart", what, s.how.AgentRestart, status, "%s", detail)
	return nil
}

// checkSeats is item 11, contract 1.2's advice (agent.yaml, Seats after the start): a seat given in the running match
// after its start reaches the game, which reads it through GET /v1/match/seats within ConfirmWithin. A game that does
// not still admits such a player by their seat, so no level depends on it.
func (s *session) checkSeats(ctx context.Context, m agentapi.MatchContext) error {
	const what = "the game reads a seat given in its running match"
	o, err := s.agent.Observed(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
		return r.Body.MatchId != nil && *r.Body.MatchId == m.MatchId
	}) {
		s.advise(11, "late seat", what, viaAgentAPI, NotRun, "%s was not confirmed", m.MatchId)
		return nil
	}
	seat, err := s.agent.Seat(ctx, m.MatchId, latePlayer)
	if err != nil {
		return err
	}
	team := 1
	attrs := map[string]any{"conformance": true}
	given := time.Now()
	if err := s.agent.AddSeats(ctx, m.MatchId, []agentapi.Player{{PlayerId: latePlayer, Seat: seat, Team: &team, Attrs: &attrs}}, false); err != nil {
		if strings.Contains(err.Error(), "404") {
			s.advise(11, "late seat", what, viaAgentAPI, NotRun, "the agent gives no seats after the start (before contract 1.2)")
			return nil
		}
		return err
	}
	read := func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.SeatReads, func(r mockagent.Timed[mockagent.SeatRead]) bool {
			return r.Body.MatchID == m.MatchId && slices.ContainsFunc(r.Body.Seats, func(n agentapi.SeatNotice) bool {
				return n.Player.PlayerId == latePlayer
			})
		})
	}
	o, ok, err := s.waitFor(ctx, given.Add(s.o.ConfirmWithin), read)
	if err != nil {
		return err
	}
	if !ok {
		s.advise(11, "late seat", what, viaAgentAPI, Fail, "%s's seat in %s was not read within %s: the game learns nothing of a late player's team, party or attributes, though it still admits them by their seat",
			latePlayer, m.MatchId, s.o.ConfirmWithin)
		return nil
	}
	at := o.SeatReads[slices.IndexFunc(o.SeatReads, func(r mockagent.Timed[mockagent.SeatRead]) bool {
		return r.Body.MatchID == m.MatchId
	})].At
	s.advise(11, "late seat", what, viaAgentAPI, Pass, "read %s's seat %s after it was given", latePlayer, round(at.Sub(given)))
	return nil
}

// checkKick is item 13, contract 1.6's advice (agent.yaml, Kicked players): a kick in the running match reaches the game,
// which reads it through GET /v1/match/seats within ConfirmWithin. Whether it then removes the player is seen only where
// one was in the match, which the suite's late player is in a game that needs no client. A game from before 1.6 is told
// nothing, and the kicked player is still refused, so no level depends on it.
func (s *session) checkKick(ctx context.Context, m agentapi.MatchContext, contract string) error {
	const item, name, what = 13, "kick", "the game reads that a player was kicked from its running match, and removes them"
	_, minor, _ := strings.Cut(contract, ".")
	if n, err := strconv.Atoi(minor); err != nil || n < kicksSince {
		s.advise(item, name, what, viaAgentAPI, NotRun, "the game speaks contract %s, which knows no kicks: a kicked player who is connected stays until they leave", contract)
		return nil
	}
	o, err := s.agent.Observed(ctx)
	if err != nil {
		return err
	}
	switch {
	case !slices.ContainsFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
		return r.Body.MatchId != nil && *r.Body.MatchId == m.MatchId
	}):
		s.advise(item, name, what, viaAgentAPI, NotRun, "%s was not confirmed", m.MatchId)
		return nil
	case !slices.ContainsFunc(o.SeatReads, func(r mockagent.Timed[mockagent.SeatRead]) bool { return r.Body.MatchID == m.MatchId }):
		s.advise(item, name, what, viaAgentAPI, Fail, "the game did not read the match's seats (item 11), which kicks come with")
		return nil
	}
	in := slices.ContainsFunc(o.Joins, func(j mockagent.Timed[mockagent.Join]) bool {
		return j.Body.Request.MatchId == m.MatchId && j.Body.Request.PlayerId == latePlayer && j.Body.Verdict.Ok
	})
	kicked := time.Now()
	if err := s.agent.Kick(ctx, m.MatchId, latePlayer, "conformance"); err != nil {
		if strings.Contains(err.Error(), "404") {
			s.advise(item, name, what, viaAgentAPI, NotRun, "the agent kicks nobody (before contract 1.6)")
			return nil
		}
		s.advise(item, name, what, viaAgentAPI, NotRun, "%s", err) // the match is over, or never was
		return nil
	}
	isKick := func(r mockagent.Timed[mockagent.SeatRead]) bool {
		return r.Body.MatchID == m.MatchId && slices.ContainsFunc(r.Body.Seats, func(n agentapi.SeatNotice) bool {
			return n.Player.PlayerId == latePlayer && n.Kicked != nil && *n.Kicked
		})
	}
	left := func(l mockagent.Timed[agentapi.PlayerLeft]) bool {
		return l.Body.MatchId == m.MatchId && l.Body.PlayerId == latePlayer
	}
	o, ok, err := s.waitFor(ctx, kicked.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.SeatReads, isKick) && (!in || slices.ContainsFunc(o.Lefts, left))
	})
	if err != nil {
		return err
	}
	i := slices.IndexFunc(o.SeatReads, isKick)
	switch {
	case i < 0:
		s.advise(item, name, what, viaAgentAPI, Fail, "the kick was not read within %s: a kicked player who is connected stays until they leave", s.o.ConfirmWithin)
	case !ok:
		s.advise(item, name, what, viaAgentAPI, Fail, "the kick was read, and players/left did not follow within %s: the player seems to be in the match still", s.o.ConfirmWithin)
	default:
		s.advise(item, name, what, viaAgentAPI, Pass, "read %s after it", round(o.SeatReads[i].At.Sub(kicked)))
	}
	return nil
}

// kicksSince is the minor version of contract 1 whose games read kicks among a match's seats.
const kicksSince = 6

// checkReset is item 8: after match/ended answered `reset` (the mock agent's answer), the game takes the next match
// without exiting or saying hello again.
func (s *session) checkReset(ctx context.Context, ended bool, hellos int) error {
	const what = "after match/ended says reset, the game takes the next match without a restart"
	if !ended {
		st, err := s.h.Game(ctx)
		if err != nil {
			return err
		}
		if st.exited() {
			s.add(8, "reset", what, viaAgentAPI, Fail, "the game exited with code %d during its match", st.ExitCode)
		} else {
			s.add(8, "reset", what, viaAgentAPI, Fail, "the game did not end its match by maxDurationS (%s after the allocation, plus %s) with match/ended", s.o.MatchLength, s.o.ExitWithin)
		}
		return nil
	}
	m2, err := s.match(ctx, 2)
	if err != nil {
		return err
	}
	o, taken, err := s.waitFor(ctx, m2.AllocatedAt.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Taken, func(t mockagent.Timed[string]) bool { return t.Body == m2.MatchId })
	})
	if err != nil {
		return err
	}
	st, err := s.h.Game(ctx)
	if err != nil {
		return err
	}
	switch {
	case st.exited():
		s.add(8, "reset", what, viaAgentAPI, Fail, "the game exited with code %d after match/ended said reset", st.ExitCode)
	case len(o.Hellos) > hellos:
		s.add(8, "reset", what, viaAgentAPI, Fail, "the game said hello again after match/ended said reset")
	case !taken:
		s.add(8, "reset", what, viaAgentAPI, Fail, "the game did not take the next match within %s", s.o.ConfirmWithin)
	default:
		s.add(8, "reset", what, viaAgentAPI, Pass, "took %s with the same process", m2.MatchId)
	}
	return nil
}

// checkControl is items 2 and 5 for a game that declares a control API: with level 2 declared, `health` answers
// with the secret within ControlWithin and matches its schema; then every endpoint of a declared capability is called
// without the secret, at once, and must answer 401 (item 5), not be missing (item 2). Calls with the secret to the
// other endpoints, which change the game's state, come with level 2's checks (D12).
func (s *session) checkControl(ctx context.Context, h agentapi.Hello, port int, endpoints []Endpoint) error {
	base := fmt.Sprintf("http://%s:%d/v1", s.game, port)
	timeout := int(s.o.ControlWithin.Milliseconds())
	if h.Level >= 2 {
		const what = "health answers with the slot secret within "
		r, err := s.agent.Call(ctx, mockagent.CallRequest{Method: "GET", URL: base + "/health", Secret: true, TimeoutMs: timeout})
		if err != nil {
			return err
		}
		switch {
		case r.TimedOut:
			s.add(5, "answers", what+s.o.ControlWithin.String(), viaControl, Fail, "no answer within %s", s.o.ControlWithin)
		case r.Error != "":
			s.add(5, "answers", what+s.o.ControlWithin.String(), viaControl, Fail, "%s", r.Error)
		case r.Status != 200:
			s.add(5, "answers", what+s.o.ControlWithin.String(), viaControl, Fail, "status %d", r.Status)
		default:
			if err := validate("control", "Health", []byte(r.Body)); err != nil {
				s.add(5, "answers", what+s.o.ControlWithin.String(), viaControl, Fail, "the answer does not match the schema: %v", err)
			} else {
				s.add(5, "answers", what+s.o.ControlWithin.String(), viaControl, Pass, "answered in %d ms: %s", r.Ms, strings.TrimSpace(r.Body))
			}
		}
	}
	replies := make([]mockagent.CallReply, len(endpoints))
	errs := make([]error, len(endpoints))
	call := func(i int) {
		e := endpoints[i]
		req := mockagent.CallRequest{Method: e.Method, URL: base + e.Path, TimeoutMs: timeout}
		if e.Method == "POST" || e.Method == "PUT" {
			req.Body = "{}"
		}
		replies[i], errs[i] = s.agent.Call(ctx, req)
	}
	// All at once, except restart: a game that answers it without the secret exits, and the calls after it would
	// find nothing listening. It goes alone, last.
	var wg sync.WaitGroup
	last := -1
	for i, e := range endpoints {
		if e.Capability == "restart" {
			last = i
			continue
		}
		wg.Go(func() { call(i) })
	}
	wg.Wait()
	if last >= 0 {
		call(last)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	st, err := s.h.Game(ctx)
	if err != nil {
		return err
	}
	var missing, open []string
	for i, e := range endpoints {
		switch item, problem := unauthenticated(e, replies[i], s.o.ControlWithin); item {
		case 2:
			missing = append(missing, problem)
		case 5:
			open = append(open, problem)
		}
	}
	if st.exited() && len(open) > 0 {
		missing = nil // the game exited on a call it should have refused: a missing answer proves nothing more
	}
	const servedWhat = "every declared capability is served"
	if len(missing) == 0 {
		s.add(2, "capabilities", servedWhat, viaControl, Pass, "%d control endpoint(s) served", len(endpoints))
	} else {
		s.add(2, "capabilities", servedWhat, viaControl, Fail, "%s", strings.Join(missing, "; "))
	}
	const secretWhat = "control calls without the slot secret get 401"
	switch {
	case len(missing) == len(endpoints) && len(open) == 0: // nothing answered: item 2 says so
	case len(open) == 0:
		s.add(5, "secret", secretWhat, viaControl, Pass, "%d endpoint(s) refused the call", len(endpoints)-len(missing))
	default:
		s.add(5, "secret", secretWhat, viaControl, Fail, "%s", strings.Join(open, "; "))
	}
	return nil
}

// add records a check and how it was observed.
func (s *session) add(item int, name, what, observed string, st Status, detail string, args ...any) {
	s.report.Checks = append(s.report.Checks, Check{Item: item, Name: name, What: what, Observed: observed, Status: st,
		Detail: fmt.Sprintf(detail, args...)})
}

// advise adds a check of advice (Check.Advice).
func (s *session) advise(item int, name, what, observed string, st Status, detail string, args ...any) {
	s.add(item, name, what, observed, st, detail, args...)
	s.report.Checks[len(s.report.Checks)-1].Advice = true
}

// firstRun is the heartbeats of the game's first run, for a harness that does not see the game's process: on a node
// a game that exits is started again by FluxOS and says hello again, and the gap between its runs is item 8's
// failure (checkReset), not item 3's. Nor are the heartbeats before its first hello its own: they are of the process
// the agent had restart so the suite sees the game from its start. The Docker harness sees an exit and starts no game again.
func firstRun(o mockagent.Observations) []mockagent.Timed[agentapi.Heartbeat] {
	if len(o.Hellos) == 0 {
		return o.Heartbeats
	}
	var out []mockagent.Timed[agentapi.Heartbeat]
	for _, b := range o.Heartbeats {
		if !b.At.Before(o.Hellos[0].At) && (len(o.Hellos) == 1 || b.At.Before(o.Hellos[1].At)) {
			out = append(out, b)
		}
	}
	return out
}
