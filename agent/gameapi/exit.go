package gameapi

import "time"

// The end of a game's process, as the launcher of a runtime image reports it (arena plan P2.8 container lending D29). An
// image's game is seen only through its ports and its hello.

// Exited is the reason a level 0 game's match ends with when its process ended.
const Exited = "exited"

// ProcessExited takes the time the game's process last ended. It may be told of the same end again. A level 0 game plays one
// match a process, so its confirmed match is over; the launcher starts it again for the next one. A game that said hello and
// holds no match is waited for anew: its next process says hello, or, being a version of level 0, does not. One that holds a
// match is the watchdog's and the next hello's, as on an image.
func (s *Slot) ProcessExited(at time.Time) {
	now := s.cfg.Now()
	var over *match
	changed := false
	s.mu.Lock()
	switch {
	case s.level0:
		for _, m := range s.matches {
			if m.confirmed && at.After(m.confirmedAt) {
				over = m
			}
		}
		if waited := (s.awaitExit || s.restart) && at.After(s.awaitFrom); waited || over != nil {
			s.awaitExit, s.restart, s.gameReady, changed = false, false, false, true
		}
	case s.helloed && len(s.matches) == 0 && !s.helloedAt.IsZero() && at.After(s.helloedAt): // zero: an older agent's state
		s.helloed, s.gameReady, s.restart, s.started, changed = false, false, false, now, true
	}
	s.mu.Unlock()
	if !changed {
		return
	}
	if err := s.flagFile(restartFile, false, ""); err != nil {
		s.cfg.Log.Error("gameapi: restart file", "err", err)
	}
	if over != nil {
		s.end(over.ctx.MatchId, Exited, int(now.Sub(over.ctx.AllocatedAt)/time.Second), nil, "")
	}
	s.changed()
}

// buildPorts are the ports the game listens on. On a runtime they are the build's, the first of the server's, which the
// launcher gives it as ARENA_PORTS; an image's game listens on all. s.mu is held.
func (s *Slot) buildPorts() []Port {
	n := len(s.sc.GetPorts())
	if !s.tenancy || n == 0 || n > len(s.cfg.Ports) {
		return s.cfg.Ports
	}
	return s.cfg.Ports[:n]
}
