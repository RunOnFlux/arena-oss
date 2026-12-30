package gameapi

import (
	"context"
	"net/http"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
)

// One match ended from outside (arena plan P2.3 D8, D58, T07; contract 1.7), while every other match plays on. From
// EndMatch's acceptance on the match is over within the slot's end_within, whatever its game does. How depends on the game:
//
//   - one with the capability match.end reads the request with the match's seats (GET /v1/match/seats, end);
//   - one with rooms, at level 2 or more, has its control API's room end called, again each tick until it answers;
//   - any other is started again, which ends its only match. While it holds another the request is refused (NotAlone). At
//     level 0 the match is over at once, as at its longest time; on a runtime the launcher stops the process, whose SIGTERM
//     lets it report the end; an image's game is asked by the heartbeat's flag and .arena/restart.
//
// What can go wrong:
//   - the game took the request and plays on, or never heard it: at end_within the agent ends the match. The game may still
//     play it, so the match keeps its ports (empty.go), and the game gets no new match until it lists that one no more; once
//     it holds no other it is started again;
//   - the same request again: the first one's time counts, and nothing else happens;
//   - the match ends by itself meanwhile: whoever comes first ends it; the request then finds NoMatch, or the game finds the
//     match gone;
//   - the agent restarts: the request is kept with the match, and its time starts again, as no saved time is compared with
//     the clock;
//   - a match comes to the container as its game is to start again: both are decided under s.mu, so one of the two is refused;
//   - seats given meanwhile: refused as for a match that is over (AddSeats);
//   - the container works for another game by now: it holds no match of the last one's, so NoMatch.

const (
	// EndedByRequest is the reason a match ends with that the platform asked to end, unless its game gave another.
	EndedByRequest = "ended_by_request"
	// NotAlone and NotStarted are why EndMatch refuses (agent.v1.ControlReply.Ending): the game can't end one match and holds
	// others, or it has not confirmed this one yet.
	NotAlone   = "not_alone"
	NotStarted = "not_started"
)

// ending is a request to end a match.
type ending struct {
	since time.Time // counted from: the first request, or the agent's start since
	asked time.Time // the first request
	// after is how many of the match's seat notices came before the request, for a game that reads it among them.
	after int
	// notice: the game reads the request among them. restart: it is started again for it.
	notice, restart bool
	// told: the control API took it; calling: it is being called.
	told, calling bool
}

// savedEnding is ending in the state file.
type savedEnding struct {
	Asked   time.Time `json:"asked"`
	After   int       `json:"after,omitempty"`
	Notice  bool      `json:"notice,omitempty"`
	Restart bool      `json:"restart,omitempty"`
}

// save is e as the state file keeps it, nil for none.
func (e *ending) save() *savedEnding {
	if e == nil {
		return nil
	}
	return &savedEnding{Asked: e.asked, After: e.after, Notice: e.notice, Restart: e.restart}
}

// from is the saved request again, its time counted from now on.
func (e *savedEnding) from(now time.Time) *ending {
	if e == nil {
		return nil
	}
	return &ending{since: now, asked: e.Asked, after: e.After, notice: e.Notice, restart: e.Restart}
}

// ends is what the agent announces of EndMatch. s.mu is held.
func (s *Slot) ends() natsapi.Game_Ends {
	switch {
	case !s.helloed && !s.level0:
		return natsapi.Game_ENDS_UNSPECIFIED
	case s.ways().ends():
		return natsapi.Game_ENDS_ONE
	}
	return natsapi.Game_ENDS_RESTART
}

// EndMatch has a match end and leaves the slot's others alone. It answers "" once the match is ending, or why nothing was
// done: NoMatch, NotAlone, NotStarted or BadRequest.
func (s *Slot) EndMatch(matchID string) string {
	if matchID == "" {
		return BadRequest
	}
	now := s.cfg.Now()
	s.mu.Lock()
	m, ways := s.matches[matchID], s.ways()
	one := ways.ends()
	why := ""
	switch {
	case m == nil:
		why = NoMatch
	case m.ending != nil:
		s.mu.Unlock()
		return ""
	case !m.confirmed:
		why = NotStarted
	case !one && len(s.matches) > 1:
		why = NotAlone
	}
	if why != "" {
		s.mu.Unlock()
		return why
	}
	m.ending = &ending{since: now, asked: now, after: len(m.seats), notice: ways.End, restart: !one}
	level0, tenancy, began := s.level0, s.tenancy, m.ctx.AllocatedAt
	if !one {
		s.toRestart()
	}
	s.wake()
	s.mu.Unlock()
	s.save()
	if one {
		s.endRooms()
		return ""
	}
	if err := s.tellRestart(true); err != nil {
		s.cfg.Log.Error("gameapi: restart file", "err", err)
	}
	switch {
	case level0:
		s.level0Ended(matchID, EndedByRequest, now.Sub(began), nil)
	case tenancy:
		s.cfg.Restart(now)
	}
	return ""
}

// pursue goes on with the ends asked for: it calls control APIs that have not answered yet, has the launcher start again a
// game that must be, and ends the matches whose time is up.
func (s *Slot) pursue(now time.Time) {
	type late struct {
		id      string
		took    time.Duration
		restart bool
	}
	var over []late
	var restart time.Time
	s.mu.Lock()
	within := s.tun.endWithin
	for id, m := range s.matches {
		switch e := m.ending; {
		case e == nil:
		case now.Sub(e.since) >= within:
			over = append(over, late{id, now.Sub(m.ctx.AllocatedAt), e.restart})
			m.emptySince = now
			s.dropping[id] = m
		case e.restart && s.tenancy:
			restart = e.asked
		}
	}
	s.mu.Unlock()
	for _, l := range over {
		s.cfg.Log.Warn("the game did not end a match it was asked to end: the agent ends it", "match", l.id, "within", within)
		next := agentapi.Reset
		if l.restart {
			next = agentapi.Restart
		}
		s.end(l.id, EndedByRequest, int(l.took/time.Second), nil, string(next))
	}
	if !restart.IsZero() {
		s.cfg.Restart(restart)
	}
	s.endRooms()
}

// goesOn reports whether the game still lists a match that the agent ended for it on request. s.mu is held.
func (s *Slot) goesOn() bool {
	for _, m := range s.dropping {
		if m.ending != nil {
			return true
		}
	}
	return false
}

// endRooms calls the control API's room end for the matches asked to end that it has not taken yet.
func (s *Slot) endRooms() {
	s.mu.Lock()
	defer s.mu.Unlock()
	port := s.ways().RoomsPort
	if port == 0 {
		return
	}
	for id, m := range s.matches {
		e := m.ending
		if e == nil || e.told || e.calling {
			continue
		}
		e.calling = true
		secret, within := s.secret, s.tun.endWithin // no call outlasts the match
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), within)
			defer cancel()
			err := s.controlEnd(ctx, port, secret, id)
			s.mu.Lock()
			e.told, e.calling = err == nil, false
			s.mu.Unlock()
			if err != nil {
				s.cfg.Log.Warn("the game's control API did not take a match's end", "match", id, "err", err)
			}
		}()
	}
}

// controlEnd has the game's control API end the match's room.
func (s *Slot) controlEnd(ctx context.Context, port int, secret, matchID string) error {
	room, err := s.controlRoom(ctx, port, secret, matchID)
	if err != nil {
		return err
	}
	reason := EndedByRequest
	return callControl(ctx, http.MethodPost, room+"/end", secret, controlapi.EndRoom{Reason: &reason}, http.StatusAccepted, nil)
}

// notices are what the match has for its game from the after-th on: seats given and taken back, and the request to end it.
// next is how many there are.
func (m *match) notices(after int) (seats []agentapi.SeatNotice, end *agentapi.EndNotice, next int) {
	next = len(m.seats)
	if e := m.ending; e != nil && e.notice {
		next++
		if after <= e.after {
			end = &agentapi.EndNotice{Reason: EndedByRequest, At: e.asked.UTC()}
		} else {
			after--
		}
	}
	return append([]agentapi.SeatNotice{}, m.seats[min(after, len(m.seats)):]...), end, next
}
