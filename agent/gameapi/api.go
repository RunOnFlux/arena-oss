package gameapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// secretPath is where the game finds the slot secret (Architecture › Game server contract, Shared volume layout).
const secretPath = "/data/.arena/secret"

// server implements the agent API (contract/openapi/agent.yaml).
type server struct{ s *Slot }

func errorBody(code, msg string) agentapi.Error {
	var e agentapi.Error
	e.Error.Code, e.Error.Message = code, msg
	return e
}

// Hello accepts the highest level the game's capabilities support. A new hello is a new game process: the matches
// the previous one held are over, and a restart it was asked for is done.
func (h *server) Hello(_ context.Context, req agentapi.HelloRequestObject) (agentapi.HelloResponseObject, error) {
	s, hello := h.s, *req.Body
	major, _, _ := strings.Cut(hello.Contract, ".")
	if major != strconv.Itoa(testkit.Major) {
		return agentapi.Hello409JSONResponse(errorBody("unsupported_contract", "this agent supports contract "+testkit.Contract)), nil
	}
	var caps []string
	if hello.Capabilities != nil {
		caps = *hello.Capabilities
	}
	level := testkit.Level(hello.Level, caps)
	accepted := []string{}
	known := append(testkit.Capabilities(3), "multiroom", testkit.MatchEnd) // contract level 3 is the highest
	for _, c := range caps {
		if slices.Contains(known, c) && !slices.Contains(accepted, c) {
			accepted = append(accepted, c)
		}
	}
	s.mu.Lock()
	// The level the build's check certified caps the game's (arena plan P2.2 D5, SlotConfig.max_level): a game that
	// declares more than it passed runs at what it passed.
	if s.sc != nil && s.sc.MaxLevel != nil && level > int(s.sc.GetMaxLevel()) {
		level = int(s.sc.GetMaxLevel())
	}
	lost := s.held()
	s.helloed, s.level0, s.level, s.gameReady, s.awaitExit = true, false, level, false, false
	s.helloedAt = s.cfg.Now()
	clear(s.dropping) // the last process's
	s.restart, s.lastBeat, s.tripped = false, time.Time{}, false
	s.gameMatches = 0 // this process's own word, not the previous one's
	s.hears = hearingOf(hello, accepted)
	if hello.Matches != nil && *hello.Matches > 0 {
		s.gameMatches = *hello.Matches
	}
	limit := s.limit()
	s.adopting = false // the matches taken back after a restart end below with the rest
	heartbeat := s.tun.heartbeat
	s.mu.Unlock()
	for _, id := range lost {
		s.end(id, GameRestarted, 0, nil, "")
	}
	_ = s.flagFile(restartFile, false, "")
	s.cfg.Log.Info("the game said hello", "level", level, "matches", limit, "capabilities", accepted)
	s.changed()
	sp := secretPath
	return agentapi.Hello200JSONResponse{SlotId: s.cfg.SlotID, Contract: testkit.Contract, Level: level,
		Accepted: accepted, HeartbeatMs: int(heartbeat / time.Millisecond), SecretPath: &sp}, nil
}

// held lists the matches the slot holds. s.mu is held.
func (s *Slot) held() []string {
	ids := make([]string, 0, len(s.matches))
	for id := range s.matches {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Ready without a match makes the slot Ready; with one, it confirms that match.
func (h *server) Ready(_ context.Context, req agentapi.ReadyRequestObject) (agentapi.ReadyResponseObject, error) {
	if req.Body != nil && req.Body.MatchId != nil {
		h.s.confirm(*req.Body.MatchId)
		return agentapi.Ready204Response{}, nil
	}
	h.s.mu.Lock()
	h.s.gameReady = true
	h.s.mu.Unlock()
	h.s.changed()
	return agentapi.Ready204Response{}, nil
}

// GetAllocation hands out the next match, waiting up to ?wait= seconds (at most MaxWait) for one.
func (h *server) GetAllocation(ctx context.Context, req agentapi.GetAllocationRequestObject) (agentapi.GetAllocationResponseObject, error) {
	s := h.s
	wait := time.Duration(0)
	if req.Params.Wait != nil {
		wait = min(time.Duration(*req.Params.Wait)*time.Second, s.cfg.MaxWait)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		if len(s.pending) > 0 {
			m := s.pending[0]
			s.pending = s.pending[1:]
			if h := s.matches[m.MatchId]; h != nil {
				h.taken = true
			}
			s.mu.Unlock()
			s.save()
			return agentapi.GetAllocation200JSONResponse(m), nil
		}
		offered := s.offered
		s.mu.Unlock()
		select {
		case <-offered:
		case <-deadline.C:
			return agentapi.GetAllocation204Response{}, nil
		case <-ctx.Done():
			return agentapi.GetAllocation204Response{}, nil
		}
	}
}

// Heartbeat keeps the watchdog quiet, records each match's players, and returns the drain and restart flags. The
// first heartbeat after the agent restarted also settles the matches it took back (contract 1.1): those it does not
// list end with reason AgentRestarted.
func (h *server) Heartbeat(_ context.Context, req agentapi.HeartbeatRequestObject) (agentapi.HeartbeatResponseObject, error) {
	s := h.s
	s.mu.Lock()
	s.lastBeat, s.tripped = s.cfg.Now(), false
	listed, counts := map[string]bool{}, false
	for _, l := range req.Body.Matches {
		listed[l.MatchId] = true
		if m := s.matches[l.MatchId]; m != nil {
			m.players = l.Players
			if l.Players > 0 {
				m.emptySince = time.Time{}
				if !s.testing && !s.counted { // the check's own players are not the game's
					s.counted, counts = true, true
				}
			}
		}
	}
	adopting := s.adopting
	gone := s.adopt(listed)
	reply := agentapi.Heartbeat200JSONResponse{Drain: s.drain, Restart: s.restart}
	s.mu.Unlock()
	s.dropped(func(id string) bool { return !listed[id] })
	if counts {
		s.save()
	}
	if !adopting {
		return reply, nil
	}
	if len(gone) > 0 {
		s.cfg.Log.Info("matches the game no longer holds after the agent's restart", "matches", gone)
	}
	for _, id := range gone {
		s.end(id, AgentRestarted, 0, nil, "")
	}
	s.changed()
	return reply, nil
}

// PlayerJoined checks the player's join token offline (arena plan P1.2 D22).
func (h *server) PlayerJoined(ctx context.Context, req agentapi.PlayerJoinedRequestObject) (agentapi.PlayerJoinedResponseObject, error) {
	j := *req.Body
	v := h.s.verifySeat(ctx, j.MatchId, j.PlayerId, j.Seat)
	if !v.Ok {
		h.s.cfg.Log.Info("a seat refused", "match", j.MatchId, "player", j.PlayerId, "reason", *v.Reason)
	} else if h.s.joined(j.MatchId, j.PlayerId) {
		h.s.save()
	}
	return agentapi.PlayerJoined200JSONResponse(v), nil
}

// joined notes a player whose seat was checked for the game, and reports whether that is new.
func (s *Slot) joined(matchID, playerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.matches[matchID]
	if m == nil || s.testing || m.joined[playerID] || m.kickedOut(playerID) {
		return false
	}
	if m.joined == nil {
		m.joined = map[string]bool{}
	}
	m.joined[playerID], s.checked = true, true
	m.emptySince = time.Time{}
	return true
}

func (s *Slot) verifySeat(ctx context.Context, matchID, playerID, seat string) agentapi.JoinVerdict {
	refused := func(reason string) agentapi.JoinVerdict { return agentapi.JoinVerdict{Ok: false, Reason: &reason} }
	s.mu.Lock()
	m := s.matches[matchID]
	kicked := m != nil && m.kickedOut(playerID)
	s.mu.Unlock()
	switch {
	case m == nil:
		return refused(jointoken.WrongMatch)
	case kicked:
		return refused(Kicked)
	}
	_, err := jointoken.Verify(seat, func(kid string) (json.RawMessage, bool) { return s.cfg.Keys(ctx, kid) },
		jointoken.Want{Slot: s.cfg.SlotID, Match: matchID, Player: playerID, Now: s.cfg.Now()})
	var r *jointoken.Refused
	switch {
	case errors.As(err, &r):
		return refused(r.Reason)
	case err != nil:
		return refused(jointoken.BadSignature)
	}
	if s.KickedOut(matchID, playerID) { // while the token was checked, which may ask for a key
		return refused(Kicked)
	}
	return agentapi.JoinVerdict{Ok: true}
}

// PlayerLeft reports the player's leave as a match event, so allocator knows when the player may no longer take
// their seat back (contract 1.2, rejoin; arena plan P2.3 Q16). A match the slot does not hold reports nothing.
func (h *server) PlayerLeft(_ context.Context, req agentapi.PlayerLeftRequestObject) (agentapi.PlayerLeftResponseObject, error) {
	s, l := h.s, *req.Body
	s.cfg.Log.Debug("a player left", "match", l.MatchId, "player", l.PlayerId)
	s.mu.Lock()
	m := s.matches[l.MatchId]
	held, seated := m != nil, m != nil && m.joined[l.PlayerId]
	if seated {
		delete(m.joined, l.PlayerId)
	}
	s.mu.Unlock()
	if seated {
		s.save()
	}
	if held && l.PlayerId != "" {
		reason := ""
		if l.Reason != nil {
			reason = *l.Reason
		}
		s.emit(l.MatchId, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Left{Left: &natsapi.MatchEvent_PlayerLeft{
			PlayerId: l.PlayerId, Reason: reason}}})
	}
	return agentapi.PlayerLeft204Response{}, nil
}

// SetMatchComms keeps whom the match's voice and text reach from now on (contract 1.5; arena plan P2.4 voice D5), and has
// the agent change the match's room.
func (h *server) SetMatchComms(_ context.Context, req agentapi.SetMatchCommsRequestObject) (agentapi.SetMatchCommsResponseObject, error) {
	s, c := h.s, *req.Body
	if !c.Voice.Valid() || !c.Text.Valid() {
		return agentapi.SetMatchCommsdefaultJSONResponse{Body: errorBody(BadRequest, "voice and text are each off, team or all"), StatusCode: http.StatusBadRequest}, nil
	}
	s.mu.Lock()
	m := s.matches[c.MatchId]
	if m != nil {
		m.comms = &c
	}
	s.mu.Unlock()
	if m == nil {
		return agentapi.SetMatchComms404JSONResponse(errorBody(NoMatch, "the slot does not hold the match")), nil
	}
	s.save()
	if s.cfg.Comms != nil {
		s.cfg.Comms(c)
	}
	return agentapi.SetMatchComms204Response{}, nil
}

// Comms are whom the match's voice and text reach when its game has said so, else nil.
func (s *Slot) Comms(matchID string) *agentapi.MatchComms {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.matches[matchID]; m != nil {
		return m.comms
	}
	return nil
}

// GetSeats answers the seats given in a held match after its allocation from the after-th on, and that it is to end (contract
// 1.7), waiting up to ?wait= seconds (at most MaxWait) for one (contract 1.2). 404 when the slot does not hold the match, or stops holding it
// during the wait.
func (h *server) GetSeats(ctx context.Context, req agentapi.GetSeatsRequestObject) (agentapi.GetSeatsResponseObject, error) {
	s, p := h.s, req.Params
	after := 0
	if p.After != nil {
		after = max(*p.After, 0)
	}
	wait := time.Duration(0)
	if p.Wait != nil {
		wait = min(time.Duration(*p.Wait)*time.Second, s.cfg.MaxWait)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		m := s.matches[p.MatchId]
		if m == nil {
			s.mu.Unlock()
			return agentapi.GetSeats404JSONResponse(errorBody(NoMatch, "the slot does not hold match "+p.MatchId)), nil
		}
		if seats, end, next := m.notices(after); next > after {
			out := agentapi.GetSeats200JSONResponse{MatchId: p.MatchId, Seats: seats, End: end, Next: next}
			kicks := m.handed(out.Seats)
			s.mu.Unlock()
			if kicks {
				s.save()
			}
			return out, nil
		}
		seated := s.seated
		s.mu.Unlock()
		select {
		case <-seated:
		case <-deadline.C:
			return agentapi.GetSeats204Response{}, nil
		case <-ctx.Done():
			return agentapi.GetSeats204Response{}, nil
		}
	}
}

// MatchEnded ends the match and tells the game what to do next.
func (h *server) MatchEnded(_ context.Context, req agentapi.MatchEndedRequestObject) (agentapi.MatchEndedResponseObject, error) {
	s, e := h.s, *req.Body
	s.mu.Lock()
	next := s.next()
	if next != agentapi.Reset {
		s.gameReady = false // the process exits; its successor says hello and ready again
	}
	s.mu.Unlock()
	var results json.RawMessage
	if e.Results != nil {
		results, _ = json.Marshal(*e.Results)
	}
	duration := 0
	if e.DurationS != nil {
		duration = *e.DurationS
	}
	s.end(e.MatchId, e.Reason, duration, results, string(next))
	s.dropped(func(id string) bool { return id == e.MatchId })
	return agentapi.MatchEnded200JSONResponse{Next: next}, nil
}

// PostLogs forwards the SDK's log lines to slot.<id>.logs, within the per-match cap (arena plan P1.2 T05). Each
// line is checked before any is kept; a line's fields follow its message as JSON.
func (h *server) PostLogs(_ context.Context, req agentapi.PostLogsRequestObject) (agentapi.PostLogsResponseObject, error) {
	mark := h.s.LogMark() // the lines are this game's, however long they take
	sc := bufio.NewScanner(req.Body)
	var lines []agentapi.LogLine
	for sc.Scan() {
		var l agentapi.LogLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return agentapi.PostLogsdefaultJSONResponse{Body: errorBody("bad_log_line", err.Error()), StatusCode: http.StatusBadRequest}, nil
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		return agentapi.PostLogsdefaultJSONResponse{Body: errorBody("bad_log_line", err.Error()), StatusCode: http.StatusBadRequest}, nil
	}
	for _, l := range lines {
		text := l.Msg
		if l.Fields != nil && len(*l.Fields) > 0 {
			if b, err := json.Marshal(*l.Fields); err == nil {
				text += " " + string(b)
			}
		}
		h.s.AddLogSince(mark, l.Ts, SourceSDK, l.Level, text)
	}
	return agentapi.PostLogs204Response{}, nil
}

// GetSlot returns the slot's facts.
func (h *server) GetSlot(context.Context, agentapi.GetSlotRequestObject) (agentapi.GetSlotResponseObject, error) {
	s := h.s
	s.mu.Lock()
	draining := s.drain
	s.mu.Unlock()
	ports := []agentapi.PortMapping{}
	for _, p := range s.cfg.Ports {
		ports = append(ports, agentapi.PortMapping{Port: p.Public, ContainerPort: p.Container})
	}
	return agentapi.GetSlot200JSONResponse{SlotId: s.cfg.SlotID, Draining: draining, PublicPorts: ports}, nil
}

// GetConfig serves the game's configuration, empty until milestone 2.1 (arena plan P1.2 Q3). With since equal to
// the current version it waits, as the contract allows, and ends the wait with 204.
func (h *server) GetConfig(ctx context.Context, req agentapi.GetConfigRequestObject) (agentapi.GetConfigResponseObject, error) {
	const version = ""
	if req.Params.Since != nil && *req.Params.Since == version {
		wait := h.s.cfg.MaxWait
		if req.Params.Wait != nil {
			wait = min(time.Duration(*req.Params.Wait)*time.Second, wait)
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		return agentapi.GetConfig204Response{}, nil
	}
	return agentapi.GetConfig200JSONResponse{Version: version, Settings: map[string]any{}, Secrets: map[string]string{}}, nil
}

// PostEvents accepts custom events within the rate limit; forwarding them to ingest comes with level 2's services.
func (h *server) PostEvents(_ context.Context, req agentapi.PostEventsRequestObject) (agentapi.PostEventsResponseObject, error) {
	s, n := h.s, len(*req.Body)
	now := s.cfg.Now()
	s.mu.Lock()
	s.events = slices.DeleteFunc(s.events, func(t time.Time) bool { return now.Sub(t) >= time.Second })
	over := len(s.events)+n > s.tun.events
	if !over {
		for range n {
			s.events = append(s.events, now)
		}
	}
	s.mu.Unlock()
	if over {
		return agentapi.PostEvents429JSONResponse(errorBody("rate_limited", "over the events rate limit")), nil
	}
	return agentapi.PostEvents204Response{}, nil
}

// PostCapacity accepts a level 3 game's free rooms; announcing rooms is level 3's (Phase 6).
func (h *server) PostCapacity(context.Context, agentapi.PostCapacityRequestObject) (agentapi.PostCapacityResponseObject, error) {
	return agentapi.PostCapacity204Response{}, nil
}
