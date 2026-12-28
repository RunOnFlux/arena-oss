package gameapi

import (
	"errors"
	"fmt"
	"slices"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Ports per match (arena plan P2.11 D10): the slot's ports, in the build's order, are groups of the slot config's
// ports_per_match, and a match holds one whole group. Its context's port is the group's first and names the match's
// group; its ports are the group's (contract 1.4).

// defaultPortName is the name of a match's only port when its build gives none.
const defaultPortName = "game"

var portProtocols = map[natsapi.GamePort_Protocol]agentapi.MatchPortProtocol{
	natsapi.GamePort_PROTOCOL_UDP: agentapi.Udp, natsapi.GamePort_PROTOCOL_TCP: agentapi.Tcp,
	natsapi.GamePort_PROTOCOL_BOTH: agentapi.Both, natsapi.GamePort_PROTOCOL_WS: agentapi.Ws,
}

// portsPerMatch is how many ports each match gets: the slot config's, 1 from a fleet before it. s.mu is held.
func (s *Slot) portsPerMatch() int { return max(int(s.sc.GetPortsPerMatch()), 1) }

// groupOf is the group whose first port is p; false when p is not the slot's, not a group's first, or its group is not
// whole. s.mu is held.
func (s *Slot) groupOf(p Port) (int, bool) {
	k := s.portsPerMatch()
	i := slices.Index(s.cfg.Ports, p)
	return i / k, i >= 0 && i%k == 0 && i+k <= len(s.cfg.Ports)
}

// group is a group's ports. s.mu is held.
func (s *Slot) group(g int) []Port {
	k := s.portsPerMatch()
	return s.cfg.Ports[g*k : (g+1)*k]
}

// holder is the match on the group, or the one that ended as empty and that its game still plays (empty.go); nil for a free
// group. s.mu is held.
func (s *Slot) holder(g int) *match {
	for _, ms := range []map[string]*match{s.matches, s.dropping} {
		for _, m := range ms {
			if h, ok := s.groupOf(Port{m.ctx.Port, m.ctx.ContainerPort}); ok && h == g {
				return m
			}
		}
	}
	return nil
}

// checkPorts says why the match's ports are not one whole group of the slot's. s.mu is held.
func (s *Slot) checkPorts(c *agentapi.MatchContext) error {
	g, ok := s.groupOf(Port{c.Port, c.ContainerPort})
	if !ok {
		return fmt.Errorf("port %d:%d is not the first of a match's ports in the slot", c.Port, c.ContainerPort)
	}
	if c.Ports == nil {
		if s.portsPerMatch() > 1 {
			return errors.New("the match names one port of several: its allocator does not know of ports per match")
		}
		return nil
	}
	same := slices.EqualFunc(*c.Ports, s.group(g), func(p agentapi.MatchPort, q Port) bool {
		return p.Port == q.Public && p.ContainerPort == q.Container
	})
	if !same {
		return fmt.Errorf("the match's ports are not those of the slot from %d:%d", c.Port, c.ContainerPort)
	}
	return nil
}

// onePort lists the match's only port when an allocator before ports per match named it alone. s.mu is held.
func (s *Slot) onePort(c *agentapi.MatchContext) {
	if c.Ports != nil {
		return
	}
	p := agentapi.MatchPort{Name: defaultPortName, Port: c.Port, ContainerPort: c.ContainerPort, Protocol: agentapi.Udp}
	for _, b := range s.sc.GetPorts() {
		if int(b.GetNumber()) == c.ContainerPort {
			if proto, ok := portProtocols[b.GetProtocol()]; ok {
				p.Protocol = proto
			}
		}
	}
	c.Ports = &[]agentapi.MatchPort{p}
}

// portsOf are the match's ports as the contract has them; nil when the message names none.
func portsOf(ps []*natsapi.MatchPort) *[]agentapi.MatchPort {
	if len(ps) == 0 {
		return nil
	}
	out := make([]agentapi.MatchPort, 0, len(ps))
	for i, p := range ps {
		m := agentapi.MatchPort{Name: p.GetName(), Port: int(p.GetPort()), ContainerPort: int(p.GetContainerPort()), Protocol: agentapi.Udp}
		if proto, ok := portProtocols[p.GetProtocol()]; ok {
			m.Protocol = proto
		}
		if m.Name == "" {
			m.Name = defaultPortName
			if i > 0 {
				m.Name = fmt.Sprintf("port%d", i+1)
			}
		}
		out = append(out, m)
	}
	return &out
}

// WirePorts are the contract's ports as a match on NATS carries them.
func WirePorts(ps *[]agentapi.MatchPort) []*natsapi.MatchPort {
	if ps == nil {
		return nil
	}
	var out []*natsapi.MatchPort
	for _, p := range *ps {
		w := &natsapi.MatchPort{Name: p.Name, Port: uint32(p.Port), ContainerPort: uint32(p.ContainerPort)} //nolint:gosec // ports are 1-65535
		for n, proto := range portProtocols {
			if proto == p.Protocol {
				w.Protocol = n
			}
		}
		out = append(out, w)
	}
	return out
}
