package conformance

import (
	"context"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// Harness runs the game for the suite and shows it what the agent API does not: the game's process, its sockets and
// its test clients (arena plan P2.2 D4). The checks are the same code whichever harness runs them; each check in the
// report says how it was observed (Check.Observed). Docker is the harness of `arena contract test`; Live is the agent's
// on a test node, where there is no Docker (P2.2 F15).
type Harness interface {
	// Start starts what the run needs, with o's defaults filled in, and returns the agent to steer.
	Start(ctx context.Context, o Options) (Started, error)
	// Listening looks once at the game's ports: those that do not listen on every address with each of their
	// protocols (item 1), and a description of every port. After an error the description is of the last look.
	Listening(ctx context.Context) (missing []Port, detail string, err error)
	// Unreachable describes each port the agent cannot reach over its protocol (item 9), after Listening; empty when
	// it reaches them all.
	Unreachable(ctx context.Context) []string
	// Game is the game process's state, as far as the harness sees it.
	Game(ctx context.Context) (GameState, error)
	// WaitExit waits until the game exits or deadline passes (item 9 at level 0).
	WaitExit(ctx context.Context, deadline time.Time) (Exit, error)
	// StartClients runs the build's test client for m's players (item 4) and names them; ClientsSaid describes how
	// they did, for a check that could not run.
	StartClients(ctx context.Context, m agentapi.MatchContext) ([]string, error)
	ClientsSaid(ctx context.Context, clients []string) string
	// RestartAgent restarts the agent at once, as a crash does, and returns when it answers again (item 10, contract
	// 1.1's advice; arena plan P2.3 T30). Only a harness whose Observing names AgentRestart is asked.
	RestartAgent(ctx context.Context) error
	// GameLog is the game's last log lines, for a report that did not pass.
	GameLog(ctx context.Context) string
	// Observing says how this harness observes what it shows.
	Observing() Observing
	// Close removes what Start made.
	Close()
}

// Started is what a harness started.
type Started struct {
	// Agent is the agent the suite steers.
	Agent Agent
	// At is when the game started: item 1's clock.
	At time.Time
	// GameHost is the game's address as the agent reaches it (GAME_HOST); AgentURL the agent API's address as the
	// game reaches it (AGENT_URL).
	GameHost, AgentURL string
}

// Agent is the agent the suite steers: the mock agent's driver API (mockagent.Remote), or an agent's own game side
// (Live).
type Agent interface {
	// Observed is everything the game did so far.
	Observed(ctx context.Context) (mockagent.Observations, error)
	// CertSHA256 is the slot certificate's SHA-256 (hex), which test clients pin.
	CertSHA256(ctx context.Context) (string, error)
	// Allocate hands m to the game; Seat is a seat token the agent accepts for playerID in matchID.
	Allocate(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchContext, error)
	Seat(ctx context.Context, matchID, playerID string) (string, error)
	// RequestRestart asks the game to exit with code 0: after its match, or at once with now.
	RequestRestart(ctx context.Context, now bool) error
	// AddSeats gives seats in a held match after its allocation (contract 1.2, item 11).
	AddSeats(ctx context.Context, matchID string, players []agentapi.Player, rejoin bool) error
	// Kick takes a player's seat in a held match back (contract 1.6, item 13).
	Kick(ctx context.Context, matchID, playerID, reason string) error
	// Call makes a control API call from where the agent runs, with the slot secret when req.Secret is set.
	Call(ctx context.Context, req mockagent.CallRequest) (mockagent.CallReply, error)
}

// GameState is the game process's state.
type GameState struct {
	// Known: the harness sees the game's process (Docker). On a node the agent sees only the game's ports and calls.
	Known bool
	// Running and ExitCode, when Known.
	Running  bool
	ExitCode int
}

// exited reports whether the harness saw the game's process end.
func (s GameState) exited() bool { return s.Known && !s.Running }

// Exit is how a game ended (WaitExit).
type Exit struct {
	// Exited: the game was seen to exit before the deadline.
	Exited bool
	// Clean: it exited with code 0, as a level 0 game must after a match.
	Clean bool
	// Detail says what was seen, to be followed by when: "exited with code 1" (after its match).
	Detail string
}

// Observing says how a harness observes each kind of check; the report's lines carry it (Check.Observed).
type Observing struct {
	// Harness names the harness: "docker" or "live".
	Harness string
	// Ports is how the ports are seen to listen on every address (item 1); Reach how they are seen to answer the
	// agent (item 9).
	Ports, Reach string
	// ControlPort is how the control port is kept from outside the app's network (item 1).
	ControlPort string
	// Exit is how a level 0 game's exit and its code are seen (item 9).
	Exit string
	// AgentRestart is how the agent is restarted during a match (item 10); empty when the harness cannot, as on a
	// test node, where the harness runs inside the agent.
	AgentRestart string
}

// How the checks that do not depend on the harness observe the game.
const (
	viaAgentAPI = "the game's calls to the agent API, as the agent received them"
	viaControl  = "control API calls from the agent's container"
	// notObserved is a check the harness cannot make, such as item 10 on a test node.
	notObserved = "not observed: this harness cannot make the check"
)
