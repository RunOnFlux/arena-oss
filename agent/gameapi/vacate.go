package gameapi

import (
	"errors"
	"io/fs"
	"path"
)

// Vacate forgets the game the slot worked for (arena plan P2.8 quick start D13): its secret, certificate, match and flag
// files, its hello and its unsent logs. The launcher has ended its processes and emptied the rest of the volume. A slot that
// holds a match refuses.
func (s *Slot) Vacate() error {
	s.mu.Lock()
	if len(s.matches) > 0 {
		s.mu.Unlock()
		return errors.New("gameapi: the slot holds a match")
	}
	err := s.emptyArena()
	if err == nil {
		s.helloed, s.level, s.level0, s.gameReady, s.awaitExit, s.gameMatches = false, 0, false, false, false, 0
		s.restart, s.tripped, s.adopting, s.pending = false, false, false, nil
		s.started = s.cfg.Now() // the next game has its whole HelloWithin
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.logs.forget()
	s.save()
	return nil
}

// emptyArena removes everything in .arena/ but the drain flag, which is the slot's, and checks it is gone. s.mu is held.
func (s *Slot) emptyArena() error {
	es, err := fs.ReadDir(s.root.FS(), arenaDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range es {
		if e.Name() == drainFile {
			continue
		}
		p := path.Join(arenaDir, e.Name())
		if err := s.root.RemoveAll(p); err != nil {
			return err
		}
		if _, err := s.root.Lstat(p); err == nil {
			return errors.New("gameapi: " + p + " is left")
		}
	}
	return nil
}

// forget drops the lines, counts and dumps not sent yet.
func (l *logs) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.pending)
	clear(l.dropped)
	clear(l.used)
	l.dumps = nil
}
