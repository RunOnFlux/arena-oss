package gameapi

import (
	"slices"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Matches with nobody in them (arena plan P2.8 container lending D19, D20). One is ended by the agent, with the reason Empty,
// once nobody was in it for the slot config's empty_ends_after: its studio pays for nobody, and its server is free for
// somebody. Who is in a match is what its game says: the players its heartbeat counts, or, from a game that has counted none
// in any match of this tenancy, those whose seats it had checked and did not report as left. A game that has done neither is
// never judged: its matches would end with players in them.
//
// The game learns of it from GET /v1/match/seats, which answers 404 from then on, and is to drop the match. Until its
// heartbeat lists it no more the match keeps its ports, so the next one never meets the last one's players. A game that goes
// on listing it for the watchdog's time is asked to restart, once it holds no other match.

// Empty is the reason a match ends with when nobody was in it for long.
const Empty = "empty"

// hasPlayer reports whether somebody is in m. s.mu is held.
func (s *Slot) hasPlayer(m *match) bool {
	return m.players > 0 || !s.counted && len(m.joined) > 0
}

// empties ends the matches that nobody was in for too long.
func (s *Slot) empties(now time.Time) {
	type ended struct {
		id   string
		took time.Duration
	}
	var over []ended
	s.mu.Lock()
	after := s.sc.GetEmptyEndsAfter().AsDuration()
	judged := after > 0 && !s.level0 && !s.testing && (s.counted || s.checked)
	for id, m := range s.matches {
		switch {
		case !judged || !m.confirmed || s.hasPlayer(m):
			m.emptySince = time.Time{}
		case m.emptySince.IsZero():
			m.emptySince = now
		case now.Sub(m.emptySince) >= after:
			over = append(over, ended{id, now.Sub(m.ctx.AllocatedAt)})
			m.emptySince = now
			s.dropping[id] = m
		}
	}
	s.mu.Unlock()
	for _, e := range over {
		s.cfg.Log.Info("nobody is in a match: it is ended", "match", e.id, "for", after)
		s.end(e.id, Empty, int(e.took/time.Second), nil, string(agentapi.Reset))
	}
}

// dropped frees the ports of the matches ended as empty that the game no longer lists.
func (s *Slot) dropped(gone func(id string) bool) {
	s.mu.Lock()
	n := len(s.dropping)
	for id := range s.dropping {
		if gone(id) {
			delete(s.dropping, id)
		}
	}
	freed := len(s.dropping) < n
	s.mu.Unlock()
	if freed {
		s.changed()
	}
}

// undropped asks a game to restart that goes on with a match that is over, once it holds none that is not.
func (s *Slot) undropped(now time.Time) {
	s.mu.Lock()
	var ids []string
	for id, m := range s.dropping {
		if now.Sub(m.emptySince) >= s.tun.watchdog {
			ids = append(ids, id)
		}
	}
	alone := len(ids) > 0 && len(s.matches) == 0
	ask, stop := alone && !s.restart, alone && s.tenancy && s.goesOn()
	from := s.awaitFrom
	s.mu.Unlock()
	if stop && !ask { // it was asked, and somebody may still play: its launcher ends it
		s.cfg.Restart(from)
	}
	if !ask {
		return
	}
	slices.Sort(ids)
	s.cfg.Log.Warn("the game goes on with matches that are over: it is asked to restart", "matches", ids)
	if err := s.RequestRestart(true); err != nil {
		s.cfg.Log.Error("gameapi: restart file", "err", err)
	}
}
