// Package conformance is the Arena Contract's conformance suite for levels 0 and 1 (FluxArena Architecture ›
// Conformance and certification, items 1–5, 8 and 9; arena plan P1.2 T02, D11–D13), item 10, contract 1.1's
// advice that a game keeps its matches through an agent restart (arena plan P2.3 T30), checked by restarting the
// agent during a match, and item 11, contract 1.2's advice that a game reads the seats given in a running match
// (arena plan P2.3 T06, Q16), checked by giving one during the first match. For a build with several matches per server
// it also checks item 12 (arena plan P2.11 T07): that they are played at once and kept apart. Item 13 is contract 1.6's advice
// that a game reads who was kicked from a running match and removes them (arena plan P2.6 T17). The suite steers an agent, plays matches, and reports each check, how it was observed, and the
// level the game is certified for.
//
// It runs behind a Harness (arena plan P2.2 D4), which runs the game and shows the suite what the agent API does not.
// Run uses the Docker harness, as `arena contract test` does: it starts a game image the way a Flux slot runs it, as
// container flux<component>_<app> on the app's own network fluxDockerNetwork_<app>, beside a mock agent in its own
// container fluxagent_<app> (contract/testkit/mockagent, image images/mockagent), sharing one volume (/data for the
// game, /game for the agent), and steers the mock agent through `docker exec`. RunWith with the Live harness is the
// agent's on a test node: the same checks against the game beside it, observed from the agent's container.
package conformance

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// MaxLevel is the highest level this suite certifies: levels 2 and 3 also need items 6 and 7, which arrive with the
// control API's levels (Phase 4 and 6).
const MaxLevel = 1

// Options configures a run. The Docker harness needs Image and AgentImage, and alone uses the fields marked as its;
// zero values take the defaults named on each field.
// The times are the contract's (Architecture › Game server contract) unless marked as the suite's own (D12).
type Options struct {
	// Image is the game image to check (the Docker harness's; on a node, the build's image, for the report).
	Image string
	// Ports are the container ports its build declares, each with its protocol (default 7001/udp: Architecture ›
	// Build settings, plan P1.2 D1).
	Ports []Port
	// Env is the build's own environment variables, KEY=VALUE (Architecture › Game configuration and secrets).
	Env []string
	// AgentImage (Docker harness) is the agent's image: the mock agent's (images/mockagent), or the agent's own,
	// which runs the same commands in its driver mode (arena plan P1.2 T04).
	AgentImage string
	// AgentBinary is the path of the command in AgentImage (default "/mockagent"; "/agent" in the agent's image).
	AgentBinary string
	// Bundle (Docker harness) is a code bundle (.arenabundle), with Image a runtime image (arena plan P2.8 D39): the
	// agent's own image serves it to the runtime's launcher, as on a runtime slot, under a launcher key the harness
	// makes and gives both containers. It needs the agent's image (AgentBinary "/agent"); the mock agent has no code.
	Bundle string
	// ClientImage (Docker harness) is the build's test client (plan P1.2 D14): an image that joins the game as a
	// player. The suite runs it twice per match on the app's network, once with a good seat and once with a bad one,
	// with GAME_HOST, GAME_PORT, MATCH_ID, PLAYER_ID, SEAT and SLOT_CERT_SHA256 set. Without it, item 4 runs only for
	// a game that admits players by itself.
	ClientImage string
	// ClientEnv is more of the test client's environment, KEY=VALUE.
	ClientEnv []string
	// Docker (Docker harness) is the docker command (default "docker").
	Docker string
	// App is the app name the containers and network are named after (default "ct" and 8 random hex digits).
	App string
	// Log receives a line per step (default: discarded).
	Log io.Writer

	// Matches is the build's matches per server (default 1). With more, a game at level 1 must also pass item 12: as
	// many matches at once as the build, its hello and its ports allow, kept apart.
	Matches int
	// PortsPerMatch is the build's ports per match (default 1; arena plan P2.11 D10): Ports in their order, that many to
	// each match.
	PortsPerMatch int

	// Quick waits for no match's end (arena plan P2.8 quick start D1): the ports, hello, the control API and one match
	// confirmed are checked, in seconds. What needs a match played out is left to the whole suite.
	Quick bool

	// PortsWithin is how soon after starting every port must listen on 0.0.0.0 (default 60 s, item 1).
	PortsWithin time.Duration
	// HelloWithin is how long the suite waits for hello before running the game at level 0 (default 60 s).
	HelloWithin time.Duration
	// Heartbeat is the interval the mock agent asks for, HeartbeatSlack how far off a heartbeat may be (default 5 s
	// and 1 s, item 3), and MinHeartbeats how many must arrive (default 3, the suite's own).
	Heartbeat      time.Duration
	HeartbeatSlack time.Duration
	MinHeartbeats  int
	// ConfirmWithin is how soon a game must confirm an allocation (default 30 s, item 3); the suite also gives a
	// game this long to take its next match after a reset (item 8).
	ConfirmWithin time.Duration
	// ControlWithin is how soon a control call must be answered (default 5 s, item 5); port probes get as long.
	ControlWithin time.Duration
	// MatchLength is the maxDurationS of each match the suite hands out (default 30 s, the suite's own).
	MatchLength time.Duration
	// ExitWithin is the grace after a deadline: how late a match may end after its maxDurationS (item 8) and how soon
	// a level 0 game must exit after its match, or after `restart` with "now" (default 30 s, the suite's own).
	ExitWithin time.Duration
}

// The protocols of a build's port (Architecture › Build settings).
const (
	UDP  = "udp"
	TCP  = "tcp"
	Both = "both"
)

// Port is a container port of the build and its protocol.
type Port struct {
	Number   int
	Protocol string // UDP, TCP or Both
	Name     string // the build's name for it, or empty
}

// String is the port as `arena contract test --ports` takes it: 7001/udp.
func (p Port) String() string { return fmt.Sprintf("%d/%s", p.Number, p.Protocol) }

// ParsePort reads "7001", "7001/udp", "7001/tcp" or "7001/both", each with ":<name>" or without; without a protocol, UDP
// (the build setting's default).
func ParsePort(s string) (Port, error) {
	port, name, _ := strings.Cut(strings.TrimSpace(s), ":")
	num, proto, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 || n > 65535 {
		return Port{}, fmt.Errorf("%q is not a port", s)
	}
	if proto == "" {
		proto = UDP
	}
	if proto != UDP && proto != TCP && proto != Both {
		return Port{}, fmt.Errorf("%q: the protocol is udp, tcp or both", s)
	}
	return Port{n, proto, name}, nil
}

// groupFrom are the ports of the match whose first port is port, as its context lists them.
func (o *Options) groupFrom(port int) *[]agentapi.MatchPort {
	i := slices.IndexFunc(o.Ports, func(p Port) bool { return p.Number == port })
	if i < 0 || i+o.PortsPerMatch > len(o.Ports) {
		return nil
	}
	var out []agentapi.MatchPort
	for n, p := range o.Ports[i : i+o.PortsPerMatch] {
		// The names the platform gives where the build gives none.
		if p.Name == "" && n == 0 {
			p.Name = "game"
		} else if p.Name == "" {
			p.Name = fmt.Sprintf("port%d", n+1)
		}
		out = append(out, agentapi.MatchPort{Name: p.Name, Port: p.Number, ContainerPort: p.Number, Protocol: agentapi.MatchPortProtocol(p.Protocol)})
	}
	return &out
}

// numbers returns the ports' numbers.
func numbers(ports []Port) []int {
	out := make([]int, len(ports))
	for i, p := range ports {
		out[i] = p.Number
	}
	return out
}

func (o *Options) defaults() error {
	if len(o.Ports) == 0 {
		o.Ports = []Port{{Number: 7001, Protocol: UDP}}
	}
	o.PortsPerMatch = max(o.PortsPerMatch, 1)
	if len(o.Ports)%o.PortsPerMatch != 0 {
		return fmt.Errorf("conformance: %d ports are not whole groups of %d per match", len(o.Ports), o.PortsPerMatch)
	}
	if o.Docker == "" {
		o.Docker = "docker"
	}
	if o.Bundle != "" && (o.AgentBinary == "" || o.AgentBinary == "/mockagent") {
		return errors.New("conformance: a bundle needs the agent's own image (AgentBinary /agent): the mock agent serves no code")
	}
	if o.AgentBinary == "" {
		o.AgentBinary = "/mockagent"
	}
	if o.App == "" {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		o.App = "ct" + hex.EncodeToString(b)
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.PortsWithin, 60*time.Second)
	def(&o.HelloWithin, 60*time.Second)
	def(&o.Heartbeat, 5*time.Second)
	def(&o.HeartbeatSlack, time.Second)
	def(&o.ConfirmWithin, 30*time.Second)
	def(&o.ControlWithin, 5*time.Second)
	def(&o.MatchLength, 30*time.Second)
	def(&o.ExitWithin, 30*time.Second)
	if o.MinHeartbeats == 0 {
		o.MinHeartbeats = 3
	}
	if o.MatchLength < time.Second {
		return errors.New("conformance: MatchLength is sent as whole seconds and must be at least 1 s")
	}
	return nil
}

// Status is a check's outcome.
type Status string

// A check passes, fails, or is not run because the game never gave the suite what it needs to observe (D13).
const (
	Pass   Status = "pass"
	Fail   Status = "fail"
	NotRun Status = "not run"
)

// Check is one check of a conformance item.
type Check struct {
	Item     int    `json:"item"`     // the item of Architecture › Conformance and certification
	Name     string `json:"name"`     // short, unique in a report
	What     string `json:"what"`     // what it checks
	Observed string `json:"observed"` // how the suite observed it, which depends on the harness (arena plan P2.2 D4)
	Status   Status `json:"status"`   // its outcome
	Detail   string `json:"detail"`   // what the suite saw
	// Advice marks a check of what the contract advises rather than requires: reported, but no level depends on it,
	// since a minor version of the contract adds no requirement (Architecture › Handshake, capabilities and
	// versioning). Item 10, matches kept through an agent restart, is advice in contract 1.1; item 11, seats read after
	// a match starts, in contract 1.2; item 13, a kicked player removed, in contract 1.6.
	Advice bool `json:"advice,omitempty"`
}

// Report is the outcome of a run.
type Report struct {
	Image    string  `json:"image"`
	Harness  string  `json:"harness"`  // the harness that ran it: "docker" or "live"
	Declared int     `json:"declared"` // the level in hello; 0 without one
	Matches  int     `json:"matches"`  // the most matches at once in hello (contract 1.3); 0 when it says none
	Accepted int     `json:"accepted"` // the level the agent accepted from hello
	Level    int     `json:"level"`    // the certified level: Accepted, at most MaxLevel, when every check passed; else -1
	Checks   []Check `json:"checks"`
	GameLog  string  `json:"gameLog,omitempty"` // the game's last log lines, when a check did not pass
}

// Passed reports whether every check passed, advice aside.
func (r *Report) Passed() bool {
	for _, c := range r.Checks {
		if c.Status != Pass && !c.Advice {
			return false
		}
	}
	return true
}

// String is the report as text, one line per check, each ending with how it was observed.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: hello level %d, accepted level %d (%s harness)\n", r.Image, r.Declared, r.Accepted, r.Harness)
	for _, c := range r.Checks {
		what := c.What
		if c.Advice {
			what += " (advice: no level depends on it)"
		}
		fmt.Fprintf(&b, "  %-7s item %d %-14s %s: %s [observed: %s]\n", c.Status, c.Item, c.Name, what, c.Detail, c.Observed)
	}
	switch {
	case r.Level >= 0 && r.Accepted > MaxLevel:
		fmt.Fprintf(&b, "passes level %d (this suite certifies up to level %d)\n", r.Level, MaxLevel)
	case r.Level >= 0:
		fmt.Fprintf(&b, "passes level %d\n", r.Level)
	default:
		fmt.Fprintf(&b, "does not pass: %d check(s) failed or could not run\n", r.required()-r.passed())
	}
	if r.GameLog != "" {
		fmt.Fprintf(&b, "the game's last log lines:\n%s\n", r.GameLog)
	}
	return b.String()
}

// passed counts the required checks that passed, required those that are not advice.
func (r *Report) passed() int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == Pass && !c.Advice {
			n++
		}
	}
	return n
}

func (r *Report) required() int {
	n := 0
	for _, c := range r.Checks {
		if !c.Advice {
			n++
		}
	}
	return n
}

func round(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }
