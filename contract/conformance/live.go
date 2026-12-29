package conformance

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// Live is the harness on a test node (arena plan P2.2 D3, D4): the agent runs the suite against the game beside it,
// which FluxOS runs as the slot's game component, before the slot first announces itself Ready. There is no Docker
// there (P2.2 F15), so what the Docker harness reads from Docker it observes from the agent's container:
//
//   - item 1's ports by each port answering over its declared protocol: a TCP connection opens, a UDP datagram is not
//     refused (ICMP port unreachable). A port bound to loopback only does not answer;
//   - item 1's control port by the slot's spec, which publishes only the build's ports (P2.2 F13);
//   - item 9's clean exit at level 0 by the game leaving (its ports go quiet) and answering again within ExitWithin,
//     since FluxOS starts a container that exited with code 0 again at once and paces one that crashed (P2.2 F7);
//     a new hello from the game counts as such a return too, since a restart quicker than the probes leaves no quiet
//     to see (arena plan P2.2 Q14, the owner's answer A, 2026-12-19, until T24 measures the gap).
//
// It sees no process: a level 1 game that exits shows as a second hello. It runs no test client (P2.2 Q1, Q13), so a
// game that admits players only when they connect reports item 4 as not run. Every report line says how it was
// observed (Check.Observed).
type Live struct {
	// Agent is the agent's game side, which the suite steers as it steers the mock agent: it hands the game the
	// suite's matches, signs their seats, asks for restarts and records the game's calls (mockagent.Recorder). Its
	// secret is the slot secret the control calls carry.
	Agent mockagent.Driven
	// GameHost is the game's address (GAME_HOST, fluxgame_<app>); AgentURL the agent API's address as the game
	// reaches it (AGENT_URL), for the report.
	GameHost, AgentURL string
	// Started is when the game started, item 1's clock (default: when the run starts).
	Started time.Time
	// Log returns the game's last log lines, for a report that did not pass (optional).
	Log func() string

	o       Options
	mu      sync.Mutex
	udpNext time.Time // when the next UDP probe may go (udpEvery)
	last    []portSeen
}

// Probing from the agent's container.
const (
	// probeWithin is how long a probe waits: a connection or a refusal on the app's network comes at once (the
	// agent's own level 0 probe, agent/gameapi, waits as long).
	probeWithin = 300 * time.Millisecond
	// udpEvery spaces the UDP probes: Linux rate-limits the ICMP errors a host sends to each peer
	// (net.ipv4.icmp_ratelimit, one a second after a burst), and a refusal lost to the limit would make a closed UDP
	// port look open.
	udpEvery = time.Second
	// backEvery is how often a game that left is looked for again, one probe each time.
	backEvery = time.Second
)

// Observing is how the live harness observes.
func (l *Live) Observing() Observing {
	return Observing{
		Harness: "live",
		Ports: "each port answering from the agent's container over its declared protocol: a TCP connection, " +
			"a UDP datagram not refused",
		Reach:       "each port answering from the agent's container over its declared protocol",
		ControlPort: "the slot's spec, which publishes only the build's ports: hello's controlPort compared with them",
		Exit: "the game's ports going quiet and answering again within the exit grace, or a new hello: FluxOS " +
			"starts a clean exit again at once and paces a crash",
	}
}

// Start checks the configuration; the game and the agent already run.
func (l *Live) Start(_ context.Context, o Options) (Started, error) {
	if l.Agent == nil || l.GameHost == "" {
		return Started{}, errors.New("conformance: the live harness needs Agent and GameHost")
	}
	l.o = o
	at := l.Started
	if at.IsZero() {
		at = time.Now()
	}
	return Started{Agent: local{l.Agent}, At: at, GameHost: l.GameHost, AgentURL: l.AgentURL}, nil
}

// Close: nothing to remove.
func (l *Live) Close() {}

// Game: the agent does not see the game's process.
func (l *Live) Game(context.Context) (GameState, error) { return GameState{}, nil }

// portSeen is how one port answered: for each protocol it needs, whether it answered.
type portSeen struct {
	port     Port
	tcp, udp bool
}

func (p portSeen) lacking() []string {
	var out []string
	if p.port.Protocol != UDP && !p.tcp {
		out = append(out, TCP)
	}
	if p.port.Protocol != TCP && !p.udp {
		out = append(out, UDP)
	}
	return out
}

// look probes every port over each of its protocols.
func (l *Live) look(ctx context.Context) []portSeen {
	seen := make([]portSeen, len(l.o.Ports))
	for i, p := range l.o.Ports {
		seen[i].port = p
		if p.Protocol != UDP {
			seen[i].tcp = probeTCP(ctx, l.GameHost, p.Number)
		}
		if p.Protocol != TCP {
			seen[i].udp = l.probeUDP(ctx, p.Number)
		}
	}
	l.last = seen
	return seen
}

// Listening: a port listens when it answers over each of its protocols from the agent's container; one bound to
// loopback only does not.
func (l *Live) Listening(ctx context.Context) ([]Port, string, error) {
	var missing []Port
	var parts []string
	for _, s := range l.look(ctx) {
		if lack := s.lacking(); len(lack) > 0 {
			missing = append(missing, s.port)
			parts = append(parts, fmt.Sprintf("%s: nothing answers over %s", s.port, strings.Join(lack, " or ")))
		} else {
			parts = append(parts, fmt.Sprintf("%s answers", s.port))
		}
	}
	return missing, strings.Join(parts, "; "), ctx.Err()
}

// Unreachable: the last look's ports that did not answer over each of their protocols.
func (l *Live) Unreachable(context.Context) []string {
	var problems []string
	for _, s := range l.last {
		if lack := s.lacking(); len(lack) > 0 {
			problems = append(problems, fmt.Sprintf("%s:%d does not answer over %s from the agent's container",
				l.GameHost, s.port.Number, strings.Join(lack, " or ")))
		}
	}
	return problems
}

// exitPort is the port a level 0 game's exit is watched on: the first with TCP, whose connections show a game
// that left at once, else the first.
func (l *Live) exitPort() Port {
	for _, p := range l.o.Ports {
		if p.Protocol != UDP {
			return p
		}
	}
	return l.o.Ports[0]
}

func (l *Live) answers(ctx context.Context, p Port) bool {
	if p.Protocol != UDP {
		return probeTCP(ctx, l.GameHost, p.Number)
	}
	return l.probeUDP(ctx, p.Number)
}

// WaitExit waits until the game leaves (its port goes quiet) or the deadline passes; a game that left is clean when it
// answers again within ExitWithin, since FluxOS starts a clean exit again at once and paces a crash (P2.2 F7). A new
// hello while the port still answers is a clean exit and start the probes missed (P2.2 Q14, answer A).
func (l *Live) WaitExit(ctx context.Context, deadline time.Time) (Exit, error) {
	p := l.exitPort()
	hellos := len(l.Agent.Observed().Hellos)
	for l.answers(ctx, p) {
		if n := len(l.Agent.Observed().Hellos); n > hellos {
			return Exit{Exited: true, Clean: true, Detail: "started again (a new hello) before its ports were seen quiet"}, nil
		}
		if time.Now().After(deadline) {
			return Exit{}, nil
		}
		if err := sleep(ctx, poll); err != nil {
			return Exit{}, err
		}
	}
	left := time.Now()
	for {
		if err := sleep(ctx, backEvery); err != nil {
			return Exit{}, err
		}
		if l.answers(ctx, p) {
			return Exit{Exited: true, Clean: true, Detail: fmt.Sprintf("left and was back in %s", round(time.Since(left)))}, nil
		}
		if time.Since(left) > l.o.ExitWithin {
			return Exit{Exited: true, Detail: fmt.Sprintf("left and was not back within %s", l.o.ExitWithin)}, nil
		}
	}
}

// StartClients: no test client on a node yet (P2.2 Q1, Q13).
func (l *Live) StartClients(context.Context, agentapi.MatchContext) ([]string, error) {
	return nil, nil
}

// ClientsSaid says why no test client joined.
func (l *Live) ClientsSaid(context.Context, []string) string {
	return "the live harness runs no test client (arena plan P2.2 Q1, Q13)"
}

// RestartAgent: the live harness runs inside the agent, which cannot restart itself; Observing names no AgentRestart,
// so item 10 is reported not run.
func (l *Live) RestartAgent(context.Context) error {
	return errors.New("conformance: the live harness cannot restart the agent")
}

// GameLog is Log's lines, if any.
func (l *Live) GameLog(context.Context) string {
	if l.Log == nil {
		return ""
	}
	return l.Log()
}

// probeTCP reports whether a TCP connection to host:port opens.
func probeTCP(ctx context.Context, host string, port int) bool {
	d := net.Dialer{Timeout: probeWithin}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// probeUDP reports whether a datagram to the game's port is not refused within probeWithin: a UDP game need not
// answer an empty datagram, but a port nothing listens on is refused with ICMP port unreachable. Probes are spaced by
// udpEvery (see there).
func (l *Live) probeUDP(ctx context.Context, port int) bool {
	l.mu.Lock()
	wait := time.Until(l.udpNext)
	l.udpNext = time.Now().Add(max(wait, 0) + udpEvery)
	l.mu.Unlock()
	if wait > 0 && sleep(ctx, wait) != nil {
		return false
	}
	d := net.Dialer{Timeout: probeWithin}
	c, err := d.DialContext(ctx, "udp", net.JoinHostPort(l.GameHost, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte{0}); err != nil {
		return false
	}
	if err := c.SetReadDeadline(time.Now().Add(probeWithin)); err != nil {
		return false
	}
	_, err = c.Read(make([]byte, 1))
	return !errors.Is(err, syscall.ECONNREFUSED)
}

// local is an agent's game side as the suite's Agent, called in the agent's own process.
type local struct{ d mockagent.Driven }

func (a local) Observed(context.Context) (mockagent.Observations, error) { return a.d.Observed(), nil }
func (a local) CertSHA256(context.Context) (string, error)               { return a.d.CertSHA256(), nil }
func (a local) Allocate(_ context.Context, m agentapi.MatchContext) (agentapi.MatchContext, error) {
	return a.d.Allocate(m)
}
func (a local) Seat(_ context.Context, matchID, playerID string) (string, error) {
	return a.d.Seat(matchID, playerID)
}
func (a local) RequestRestart(_ context.Context, now bool) error { return a.d.RequestRestart(now) }
func (a local) AddSeats(_ context.Context, matchID string, players []agentapi.Player, rejoin bool) error {
	return a.d.AddSeats(matchID, players, rejoin)
}
func (a local) Kick(_ context.Context, matchID, playerID, reason string) error {
	return a.d.Kick(matchID, playerID, reason)
}
func (a local) Call(ctx context.Context, req mockagent.CallRequest) (mockagent.CallReply, error) {
	return mockagent.Call(ctx, req, a.d.Secret()), nil
}
