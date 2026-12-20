// Package launcher is the entrypoint of FluxArena's runtime images (arena plan P2.8 D10–D12, T04): the container's
// first process, as root, beside the agent in its own container. It takes the desired state from the agent, starts
// the studio's code under the sandbox (package sandbox), restarts it when it exits or crashes, stops it, ends every
// process of its user, reaps what is left to it, and hands the game's output to the agent as log lines, so nothing
// studio code prints reaches Docker's log (D19). It keeps the game running when the agent is gone (P2.8 N6).
//
// BASELINE (T04 before T01): the launcher talks to the agent through the Agent interface. The wire between them,
// `/launcher/v1/` on AGENT_URL with LAUNCHER_KEY (D12, arena-oss/launcher/api/launcher.yaml), and the command that
// runs in the images (launcher/cmd/launcher) come with T01's contracts; the types here are what that wire carries.
package launcher

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

// Action is what the agent wants of the game.
type Action string

// The actions of the baseline. `clean`, the end of a tenancy on a shared server (D21), is T30's.
const (
	ActionRun  Action = "run"
	ActionStop Action = "stop"
)

// Settings are the launcher's tunables (D10, D11). They arrive in the desired state, from `fleet`'s settings
// through the agent, so staff change them without a new image; the launcher holds none of its own.
type Settings struct {
	// UserFirst and UserLast bound the users and groups drawn for tenancies (launcher.userRange).
	UserFirst int `json:"userFirst"`
	UserLast  int `json:"userLast"`
	// StopGrace is how long a game has between SIGTERM and SIGKILL (launcher.stopGrace).
	StopGrace time.Duration `json:"stopGrace"`
	// BackoffFirst and BackoffMax pace restarts after a crash, doubling (launcher.backoff.*).
	BackoffFirst time.Duration `json:"backoffFirst"`
	BackoffMax   time.Duration `json:"backoffMax"`
	// CrashLoopCount crashes within CrashLoopWindow fail the game (launcher.crashLoop).
	CrashLoopCount  int           `json:"crashLoopCount"`
	CrashLoopWindow time.Duration `json:"crashLoopWindow"`
	// Limits are the sandbox's (launcher.limits.*).
	Limits sandbox.Limits `json:"limits"`
	// KillEvery is how often the launcher looks again for processes of the user while it ends them.
	KillEvery time.Duration `json:"killEvery"`
	// LogLineBytes caps one log line; LogQueueLines is how many lines wait for the agent before more are dropped
	// (launcher.logs.*).
	LogLineBytes  int `json:"logLineBytes"`
	LogQueueLines int `json:"logQueueLines"`
}

// Desired is the state the agent wants (D12): a generation, the tenancy, the code and how to start it.
type Desired struct {
	Generation uint64 `json:"generation"`
	Action     Action `json:"action"`
	// UID and GID are the tenancy's, drawn from Settings' range.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// Version is the code version's SHA-256 (hex); the agent copied it to .arena/code/<version>/.
	Version string `json:"version"`
	// Runtime is the bundle's: go, ts or native.
	Runtime string `json:"runtime"`
	// Entry and Args are the bundle manifest's, which the agent has checked.
	Entry string   `json:"entry"`
	Args  []string `json:"args,omitempty"`
	// Env are the build's own variables, KEY=VALUE (D7).
	Env []string `json:"env,omitempty"`
	// Ports are the ports the game listens on, given to it as ARENA_PORTS (D10).
	Ports []int `json:"ports"`
	// AgentURL and AppName are given to the game as AGENT_URL and FLUX_APP_NAME.
	AgentURL string `json:"agentUrl"`
	AppName  string `json:"appName"`
	// GoMemLimit and GoMaxProcs come from the slot's size, for runtime go, unless the build sets them (D10).
	GoMemLimit string   `json:"goMemLimit,omitempty"`
	GoMaxProcs int      `json:"goMaxProcs,omitempty"`
	Settings   Settings `json:"settings"`
}

// State is what the launcher reports of the game.
type State string

// The states of Actual.
const (
	StateIdle     State = "idle"     // no desired state yet, or stopped
	StateRunning  State = "running"  // the game's program is executing under the sandbox
	StateBackoff  State = "backoff"  // waiting to start it again after a crash
	StateStopping State = "stopping" // SIGTERM sent, waiting for the grace
	StateFailed   State = "failed"   // not running, and not started again until a new desired state
)

// The reasons of a failed state.
const (
	ReasonBadState  = "bad_state"  // the desired state broke a rule
	ReasonBadEntry  = "bad_entry"  // the entry is missing, not ours, not executable or not a static linux/amd64 binary
	ReasonSandbox   = "sandbox"    // a part of the sandbox could not be made (D11): code never runs without it
	ReasonCrashLoop = "crash_loop" // Settings.CrashLoopCount crashes within its window
	ReasonVolume    = "volume"     // the volume could not be prepared
	ReasonKill      = "kill"       // processes of the user survived SIGKILL past the grace
)

// Exit is how the game's program last ended.
type Exit struct {
	Code   int       `json:"code"`
	Signal string    `json:"signal,omitempty"`
	OOM    bool      `json:"oom,omitempty"`
	At     time.Time `json:"at"`
}

// Actual is what the launcher reports (D12).
type Actual struct {
	Generation uint64 `json:"generation"`
	State      State  `json:"state"`
	Version    string `json:"version,omitempty"`
	PID        int    `json:"pid,omitempty"`
	// Restarts counts starts after the first, for this desired state.
	Restarts int    `json:"restarts"`
	LastExit *Exit  `json:"lastExit,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// Landlock is the Landlock ABI in force on the game, 0 for none.
	Landlock int `json:"landlock"`
	// DroppedLines counts log lines dropped because the agent was not taking them fast enough.
	DroppedLines uint64 `json:"droppedLines"`
}

// The sources of log lines (D19).
const (
	SourceStdout   = "stdout"
	SourceStderr   = "stderr"
	SourceLauncher = "launcher"
)

// LogLine is one line of output, or one of the launcher's own events.
type LogLine struct {
	Source string    `json:"source"`
	At     time.Time `json:"at"`
	Text   string    `json:"text"`
}

// Format limits of the desired state (D28): bounds on what the agent may hand over, not tunables.
const (
	maxEnv        = 64
	maxEnvValue   = 4096
	maxPorts      = 32
	maxURLBytes   = 2048
	maxAppName    = 128
	maxUserNumber = 1<<31 - 2
)

var (
	envKeyRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	versionRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	appNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	goMemRe   = regexp.MustCompile(`^[0-9]{1,15}(B|KiB|MiB|GiB|TiB)?$`)
)

// ReservedPrefixes are the starts of names a build's own variable may not have (D7).
var ReservedPrefixes = []string{"ARENA_", "AGENT_", "FLUX_", "SLOT_", "LAUNCHER_", "LD_"}

// launcherSet are the variables the launcher sets itself, which a build may not replace (D28).
var launcherSet = []string{"HOME", "TMPDIR", "PATH", "GAME_LOG_DIR", "GAME_DUMP_DIR"}

// Validate checks a desired state before anything of it is used (TM26): what the agent sends is ours, but a
// launcher that trusted it blindly would make any flaw of the agent's a way past the sandbox.
func (d *Desired) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s", ReasonBadState, fmt.Sprintf(format, a...))
	}
	s := d.Settings
	if s.UserFirst <= 0 || s.UserLast < s.UserFirst || s.UserLast > maxUserNumber {
		return bad("user range %d–%d", s.UserFirst, s.UserLast)
	}
	if s.StopGrace <= 0 || s.BackoffFirst <= 0 || s.BackoffMax < s.BackoffFirst || s.CrashLoopCount < 1 ||
		s.CrashLoopWindow <= 0 || s.Limits.Processes < 1 || s.Limits.OpenFiles < 1 || s.KillEvery <= 0 ||
		s.LogLineBytes < 1 || s.LogQueueLines < 1 {
		return bad("settings %+v", s)
	}
	if d.Generation == 0 {
		return bad("generation 0")
	}
	switch d.Action {
	case ActionStop:
		return nil
	case ActionRun:
	default:
		return bad("action %q", truncate(string(d.Action)))
	}
	if d.UID < s.UserFirst || d.UID > s.UserLast || d.GID < s.UserFirst || d.GID > s.UserLast {
		return bad("user %d and group %d outside %d–%d", d.UID, d.GID, s.UserFirst, s.UserLast)
	}
	if !versionRe.MatchString(d.Version) {
		return bad("version %q is not a SHA-256", truncate(d.Version))
	}
	if d.Runtime != bundle.RuntimeGo && d.Runtime != bundle.RuntimeTS && d.Runtime != bundle.RuntimeNative {
		return bad("runtime %q", truncate(d.Runtime))
	}
	m := bundle.Manifest{Format: bundle.FormatVersion, Runtime: d.Runtime, RuntimeAPI: 1, Entry: d.Entry, Args: d.Args, Files: 1,
		Tool: bundle.Tool{Name: "launcher", Version: "1"}}
	if err := m.Validate(); err != nil {
		return bad("entry or args: %v", err)
	}
	if len(d.Env) > maxEnv {
		return bad("%d variables, at most %d", len(d.Env), maxEnv)
	}
	seen := map[string]bool{}
	for _, kv := range d.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !envKeyRe.MatchString(k) || len(v) > maxEnvValue || strings.ContainsRune(v, 0) {
			return bad("variable %q", truncate(kv))
		}
		if seen[k] {
			return bad("variable %s twice", k)
		}
		seen[k] = true
		if slices.Contains(launcherSet, k) {
			return bad("variable %s is the launcher's", k)
		}
		for _, p := range ReservedPrefixes {
			if strings.HasPrefix(k, p) {
				return bad("variable %s starts with the reserved %s", k, p)
			}
		}
	}
	if len(d.Ports) < 1 || len(d.Ports) > maxPorts {
		return bad("%d ports", len(d.Ports))
	}
	for _, p := range d.Ports {
		if p < 1 || p > 65535 {
			return bad("port %d", p)
		}
	}
	if len(d.AgentURL) > maxURLBytes || !strings.HasPrefix(d.AgentURL, "http") || strings.ContainsAny(d.AgentURL, "\x00\n\r") {
		return bad("agent URL %q", truncate(d.AgentURL))
	}
	if len(d.AppName) > maxAppName || !appNameRe.MatchString(d.AppName) {
		return bad("app name %q", truncate(d.AppName))
	}
	if d.GoMemLimit != "" && !goMemRe.MatchString(d.GoMemLimit) {
		return bad("GOMEMLIMIT %q", truncate(d.GoMemLimit))
	}
	if d.GoMaxProcs < 0 || d.GoMaxProcs > 1024 {
		return bad("GOMAXPROCS %d", d.GoMaxProcs)
	}
	return nil
}

func truncate(s string) string {
	if len(s) > 32 {
		return s[:32] + "…"
	}
	return s
}

// sameRun reports whether two run states start the same game, so a new generation of it (an agent that restarted
// and sent its state again, P2.8 L9) leaves the game running.
func sameRun(a, b Desired) bool {
	a.Generation, b.Generation = 0, 0
	return a.Action == ActionRun && b.Action == ActionRun && fmt.Sprint(a) == fmt.Sprint(b)
}
