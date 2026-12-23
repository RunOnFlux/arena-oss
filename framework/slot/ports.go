package slot

import (
	"errors"
	"fmt"
	"strings"

	"github.com/runonflux/arena-oss/framework/transport"
)

// Ports per match (arena plan P2.11 D10): a build may give each match several ports, such as game and query. The server
// serves every port of the build; a match is told which are its own, by name.

// Why Match.Listener answers no listener.
var (
	// ErrNoListener: Options.Listener was not set.
	ErrNoListener = errors.New("slot: Options.Listener is not set")
	// ErrNoPort: the match has no port of that name.
	ErrNoPort = errors.New("slot: the match has no such port")
	// ErrOver: the match is over, and its ports are the next one's.
	ErrOver = errors.New("slot: the match is over")
)

// PortNamed is the port the game listens on for the match's port of that name; "" is its first, and so is "game" when
// no port has that name. False when the match has none so named.
func (m *Match) PortNamed(name string) (int, bool) {
	if m.Ports != nil {
		for _, p := range *m.Ports {
			if p.Name == name {
				return p.ContainerPort, true
			}
		}
	}
	return m.ContainerPort, name == "" || name == defaultPort
}

// defaultPort is the platform's name for a port the build does not name.
const defaultPort = "game"

// Listener takes the match's port of that name for this match alone: its Accept answers only the connections that come in
// on that port while the match is played, and Options.Listener's no longer answers them. No other match gets them, and
// once the match is over it answers transport.ErrClosed. Asked again it is the same listener. A connection still has to
// show whose it is: Slot.Join checks a player's seat, on any port.
func (m *Match) Listener(name string) (*transport.Port, error) {
	if m.s.o.Listener == nil {
		return nil, ErrNoListener
	}
	number, ok := m.PortNamed(name)
	if !ok {
		var have []string
		if m.Ports != nil {
			for _, p := range *m.Ports {
				have = append(have, p.Name)
			}
		}
		return nil, fmt.Errorf("%w: %q; it has: %s", ErrNoPort, name, strings.Join(have, ", "))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.portsGone {
		return nil, ErrOver
	}
	if p := m.taken[number]; p != nil {
		return p, nil
	}
	p, err := m.s.o.Listener.Take(number)
	if err != nil {
		return nil, fmt.Errorf("port %d: %w", number, err)
	}
	if m.taken == nil {
		m.taken = map[int]*transport.Port{}
	}
	m.taken[number] = p
	return p, nil
}

// releasePorts gives the match's ports back before its end is reported: the next match on them comes after.
func (m *Match) releasePorts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.portsGone = true
	for _, p := range m.taken {
		p.Release()
	}
}
