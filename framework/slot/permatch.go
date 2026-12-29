package slot

import (
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// DefaultPerMatch is Options.Matches of a game made with NewPerMatch, one for each port a container may have. The server
// is given fewer when its build says so or has fewer ports.
const DefaultPerMatch = 5

// Crashed is why a match ended whose game panicked.
const Crashed = "crashed"

// MatchHandler is one match of a game made with NewPerMatch: it holds that match's state and nothing of another's.
type MatchHandler interface {
	// Ended comes once the match is over, for any reason: tell its players and hang up on them. The match is reported
	// to the agent after it returns.
	Ended(reason string)
}

// MatchSeatHandler is a MatchHandler that wants to hear of players given a seat after the start (SeatHandler).
type MatchSeatHandler interface {
	SeatGiven(p agentapi.Player, rejoin bool)
}

// MatchKickHandler is a MatchHandler that removes a player kicked from its match (KickHandler). Set Options.Kicks with it:
// the hello says so before there is a match to look at.
type MatchKickHandler interface {
	PlayerKicked(playerID, reason string)
}

// MatchEndWarner is a MatchHandler told that its match is about to reach its longest time (EndWarner).
type MatchEndWarner interface {
	Ending(in time.Duration)
}

// NewPerMatch prepares a slot for a game that holds several matches at once (DefaultPerMatch, unless Options.Matches says
// otherwise). start makes the value that is one match, and players can join once it returns. After Join, the player's
// match is Match.Handler: give the player's messages to it.
//
// A panic in start, in a method of the value or in Match.Do ends that match as Crashed, and the others play on. A panic
// in a goroutine the game starts itself ends the process and every match with it, as Go has it: start such goroutines
// with Match.Do. Unlock with defer, or a crashed match's Ended waits for a lock nobody frees and is given up on.
func NewPerMatch(o Options, start func(*Match) MatchHandler) *Slot {
	def(&o.Matches, DefaultPerMatch)
	return New(o, perMatch{start})
}

// perMatch is the Handler that passes each match's calls to its own value.
type perMatch struct{ start func(*Match) MatchHandler }

func (g perMatch) MatchStarted(m *Match) {
	m.Do(func() { m.h = g.start(m) })
	if _, ok := m.h.(MatchKickHandler); ok != m.s.o.Kicks && m.h != nil {
		m.Log().Warn("kicked players stay in the match: slot.Options.Kicks and the match's PlayerKicked go together", "kicks", m.s.o.Kicks, "playerKicked", ok)
	}
}

func (g perMatch) MatchEnded(m *Match, reason string) {
	if m.h == nil { // it crashed as it started
		return
	}
	told := make(chan struct{})
	go func() {
		defer close(told)
		m.Do(func() { m.h.Ended(reason) })
	}()
	if reason != Crashed {
		<-told
		return
	}
	select { // what crashed may hold the lock Ended wants
	case <-told:
	case <-time.After(m.s.o.ShutdownWait):
		m.Log().Error("the crashed match's Ended did not return: it is reported without it")
	}
}

func (g perMatch) SeatGiven(m *Match, p agentapi.Player, rejoin bool) {
	if h, ok := m.h.(MatchSeatHandler); ok {
		m.Do(func() { h.SeatGiven(p, rejoin) })
	}
}

func (g perMatch) PlayerKicked(m *Match, playerID, reason string) {
	if h, ok := m.h.(MatchKickHandler); ok {
		m.Do(func() { h.PlayerKicked(playerID, reason) })
	}
}

func (g perMatch) MatchEnding(m *Match, in time.Duration) {
	if h, ok := m.h.(MatchEndWarner); ok {
		m.Do(func() { h.Ending(in) })
	}
}

// Handler is the match's own value, as start made it; nil in a game made with New.
func (m *Match) Handler() MatchHandler { return m.h }

// Do runs f, which is about this match only: a panic in it ends this match as Crashed, not the process.
func (m *Match) Do(f func()) {
	defer func() {
		if p := recover(); p != nil {
			m.Log().Error("the match's game panicked", "panic", p, "stack", string(debug.Stack()))
			m.End(Crashed, nil)
		}
	}()
	f()
}

// Log writes lines that name the match: with several at once, the platform can't tell whose a line is otherwise.
func (m *Match) Log() *slog.Logger { return m.s.o.Log.With("match", m.MatchId) }
