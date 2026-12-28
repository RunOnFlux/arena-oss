// Package launcher is the entrypoint of FluxArena's runtime images (arena plan P2.8 D10–D12, T04): the container's
// first process, as root, beside the agent in its own container. It takes the desired state from the agent, starts
// the studio's code under the sandbox (package sandbox), restarts it when it exits or crashes, stops it, ends every
// process of its user, reaps what is left to it, and hands the game's output to the agent as log lines, so nothing
// studio code prints reaches Docker's log (D19). It keeps the game running when the agent is gone (P2.8 N6).
//
// It talks to the agent through the Agent interface; launcherapi.Client is the real one, over /launcher/v1/ on
// AGENT_URL with LAUNCHER_KEY (D12, launcher/api/launcher.yaml), and launcher/cmd/launcher runs it in the images.
// The types here are launcherapi's, what that wire carries.
package launcher

import (
	"fmt"

	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// The wire's types and constants (launcherapi).
type (
	Action   = launcherapi.Action
	Settings = launcherapi.Settings
	Limits   = launcherapi.Limits
	Desired  = launcherapi.Desired
	State    = launcherapi.State
	Exit     = launcherapi.Exit
	Actual   = launcherapi.Actual
	LogLine  = launcherapi.LogLine
)

// The actions, states, reasons and log sources of the wire.
const (
	ActionRun       = launcherapi.ActionRun
	ActionStop      = launcherapi.ActionStop
	ActionClean     = launcherapi.ActionClean
	StateIdle       = launcherapi.StateIdle
	StateRunning    = launcherapi.StateRunning
	StateBackoff    = launcherapi.StateBackoff
	StateStopping   = launcherapi.StateStopping
	StateFailed     = launcherapi.StateFailed
	StateClean      = launcherapi.StateClean
	ReasonBadState  = launcherapi.ReasonBadState
	ReasonBadEntry  = launcherapi.ReasonBadEntry
	ReasonSandbox   = launcherapi.ReasonSandbox
	ReasonCrashLoop = launcherapi.ReasonCrashLoop
	ReasonVolume    = launcherapi.ReasonVolume
	ReasonKill      = launcherapi.ReasonKill
	ReasonNotClean  = launcherapi.ReasonNotClean
	SourceStdout    = launcherapi.SourceStdout
	SourceStderr    = launcherapi.SourceStderr
	SourceLauncher  = launcherapi.SourceLauncher
)

// ReservedPrefixes are the starts of names a build's own variable may not have (D7).
var ReservedPrefixes = launcherapi.ReservedPrefixes

// sameRun reports whether two run states start the same game, so a new generation of it (an agent that restarted
// and sent its state again, P2.8 L9) leaves the game running.
func sameRun(a, b Desired) bool {
	a.Generation, b.Generation = 0, 0
	a.ReportEvery, b.ReportEvery = 0, 0 // nothing of the game's
	return a.Action == ActionRun && b.Action == ActionRun && fmt.Sprint(a) == fmt.Sprint(b)
}
