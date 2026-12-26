package gameapi

import (
	"context"
	"strconv"
)

// Seated checks a player's join token for a match the slot holds, as players/joined does, and answers the player's team, ""
// for none; or why not: NoMatch, or jointoken's reason. The match's voice and text ask it (arena plan P2.4 voice D4).
func (s *Slot) Seated(ctx context.Context, matchID, playerID, seat string) (team, reason string) {
	if !s.Holds(matchID) {
		return "", NoMatch
	}
	if v := s.verifySeat(ctx, matchID, playerID, seat); !v.Ok {
		return "", *v.Reason
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.matches[matchID]
	if m == nil {
		return "", NoMatch
	}
	ps := m.ctx.Players
	for _, n := range m.seats {
		ps = append(ps[:len(ps):len(ps)], n.Player)
	}
	for _, p := range ps { // the last says it: a seat given again
		if p.PlayerId == playerID {
			team = ""
			if p.Team != nil {
				team = strconv.Itoa(*p.Team)
			}
		}
	}
	return team, ""
}

// Holds reports whether the slot holds the match.
func (s *Slot) Holds(matchID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matches[matchID] != nil
}
