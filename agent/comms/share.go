package comms

import (
	"maps"
	"sync"
	"time"
)

// Share is what several rooms may use together: those of one game container, whose neighbour's rooms run on the same CPU
// (arena plan P2.8 container lending T34). The zero value is ready.
type Share struct {
	mu      sync.Mutex
	talking map[talk]time.Time // when each voice was last heard
}

// talk is one voice of one room.
type talk struct {
	r       *Room
	channel string
	n       int
}

// hear counts the voice as talking now; false when so many others do that it is not to be heard. voices is the most, 0 for
// no limit, and one that was quiet for longer than quiet talks no more.
func (s *Share) hear(t talk, voices int, quiet time.Duration, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, on := s.talking[t]; !on && voices > 0 && len(s.talking) >= voices {
		maps.DeleteFunc(s.talking, func(_ talk, at time.Time) bool { return now.Sub(at) > quiet })
		if len(s.talking) >= voices {
			return false
		}
	}
	if s.talking == nil {
		s.talking = map[talk]time.Time{}
	}
	s.talking[t] = now
	return true
}

// leave forgets a room's voices.
func (s *Share) leave(r *Room) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.talking, func(t talk, _ time.Time) bool { return t.r == r })
}
