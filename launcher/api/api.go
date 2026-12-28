// Package launcherapi is the wire between the agent and the launcher of a runtime image (arena plan P2.8 D12, D28,
// T01): launcher.yaml in this folder describes it. The launcher calls the agent at AGENT_URL under /launcher/v1 with
// Authorization: Bearer <LAUNCHER_KEY>: it waits for the desired state, reports the actual state and hands over log
// lines. The agent serves it with Handler; the launcher calls it with Client. The types here are what it carries,
// and Desired.Validate is the launcher's check of what it is told (TM26).
package launcherapi

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// Prefix is the paths' prefix on AGENT_URL.
const Prefix = "/launcher/v1"

// KeyEnv is the variable the launcher finds its key in: 32 bytes as 64 lower-case hex characters.
const KeyEnv = "LAUNCHER_KEY"

// KeyBytes is the key's length.
const KeyBytes = 32

// Action is what the agent wants of the game.
type Action string

// The actions. ActionClean ends a tenancy (arena plan P2.8 quick start D13): the game stopped, every process of UID ended,
// and the volume emptied but for the agent's folder. A launcher from before it refuses it as bad_state.
const (
	ActionRun   Action = "run"
	ActionStop  Action = "stop"
	ActionClean Action = "clean"
)

// Limits are the game's resource limits (D11 (4)).
type Limits struct {
	// Processes is RLIMIT_NPROC: the most processes and threads the tenancy's user may have.
	Processes uint64 `json:"processes"`
	// OpenFiles is RLIMIT_NOFILE per process.
	OpenFiles uint64 `json:"openFiles"`
}

// Settings are the launcher's tunables (D10, D11, D28). They arrive in the desired state, from fleet's settings
// through the agent, so staff change them without a new image; the launcher holds none of its own. On the wire the
// durations are Go duration strings (launcher.yaml, Duration).
type Settings struct {
	// UserFirst and UserLast bound the users and groups drawn for tenancies (launcher.userRange).
	UserFirst int
	UserLast  int
	// StopGrace is how long a game has between SIGTERM and SIGKILL (launcher.stopGrace).
	StopGrace time.Duration
	// BackoffFirst and BackoffMax pace restarts after a crash, doubling (launcher.backoff.*).
	BackoffFirst time.Duration
	BackoffMax   time.Duration
	// CrashLoopCount crashes within CrashLoopWindow fail the game (launcher.crashLoop).
	CrashLoopCount  int
	CrashLoopWindow time.Duration
	// Limits are the sandbox's (launcher.limits.*).
	Limits Limits
	// KillEvery is how often the launcher looks again for processes of the user while it ends them.
	KillEvery time.Duration
	// LogLineBytes caps one log line; LogQueueLines is how many lines wait for the agent before more are dropped
	// (launcher.logs.*).
	LogLineBytes  int
	LogQueueLines int
}

type settingsJSON struct {
	UserFirst       int    `json:"userFirst"`
	UserLast        int    `json:"userLast"`
	StopGrace       string `json:"stopGrace"`
	BackoffFirst    string `json:"backoffFirst"`
	BackoffMax      string `json:"backoffMax"`
	CrashLoopCount  int    `json:"crashLoopCount"`
	CrashLoopWindow string `json:"crashLoopWindow"`
	Limits          Limits `json:"limits"`
	KillEvery       string `json:"killEvery"`
	LogLineBytes    int    `json:"logLineBytes"`
	LogQueueLines   int    `json:"logQueueLines"`
}

// MarshalJSON writes the durations as Go duration strings.
func (s Settings) MarshalJSON() ([]byte, error) {
	return json.Marshal(settingsJSON{UserFirst: s.UserFirst, UserLast: s.UserLast, StopGrace: s.StopGrace.String(),
		BackoffFirst: s.BackoffFirst.String(), BackoffMax: s.BackoffMax.String(), CrashLoopCount: s.CrashLoopCount,
		CrashLoopWindow: s.CrashLoopWindow.String(), Limits: s.Limits, KillEvery: s.KillEvery.String(),
		LogLineBytes: s.LogLineBytes, LogQueueLines: s.LogQueueLines})
}

// UnmarshalJSON reads the durations as Go duration strings.
func (s *Settings) UnmarshalJSON(b []byte) error {
	var j settingsJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	out := Settings{UserFirst: j.UserFirst, UserLast: j.UserLast, CrashLoopCount: j.CrashLoopCount, Limits: j.Limits,
		LogLineBytes: j.LogLineBytes, LogQueueLines: j.LogQueueLines}
	for _, d := range []struct {
		to   *time.Duration
		from string
		name string
	}{{&out.StopGrace, j.StopGrace, "stopGrace"}, {&out.BackoffFirst, j.BackoffFirst, "backoffFirst"},
		{&out.BackoffMax, j.BackoffMax, "backoffMax"}, {&out.CrashLoopWindow, j.CrashLoopWindow, "crashLoopWindow"},
		{&out.KillEvery, j.KillEvery, "killEvery"}} {
		if d.from == "" {
			continue // zero: Validate refuses it
		}
		v, err := time.ParseDuration(d.from)
		if err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
		*d.to = v
	}
	*s = out
	return nil
}

// Duration is a Go duration string on the wire.
type Duration time.Duration

// MarshalText writes it as Go does.
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// UnmarshalText reads it.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	*d = Duration(v)
	return err
}

// Desired is the state the agent wants (D12): a generation, the tenancy, the code and how to start it.
type Desired struct {
	Generation uint64 `json:"generation"`
	Action     Action `json:"action"`
	// UID and GID are the tenancy's, drawn from Settings' range.
	UID int `json:"uid,omitempty"`
	GID int `json:"gid,omitempty"`
	// Version is the code version's SHA-256 (hex); the agent copied it to .arena/code/<version>/.
	Version string `json:"version,omitempty"`
	// Runtime is the bundle's: go, ts or native.
	Runtime string `json:"runtime,omitempty"`
	// Entry and Args are the bundle manifest's, which the agent has checked.
	Entry string   `json:"entry,omitempty"`
	Args  []string `json:"args,omitempty"`
	// Env are the build's own variables, KEY=VALUE (D7).
	Env []string `json:"env,omitempty"`
	// Ports are the ports the game listens on, given to it as ARENA_PORTS (D10).
	Ports []int `json:"ports,omitempty"`
	// AgentURL and AppName are given to the game as AGENT_URL and FLUX_APP_NAME; empty, the launcher's own.
	AgentURL string `json:"agentUrl,omitempty"`
	AppName  string `json:"appName,omitempty"`
	// TCPPorts, when any, are the only TCP ports the game may listen on (arena plan P2.8 container lending T36): the agent
	// names them where the server's other container works for another game, which this one's network reaches. A launcher
	// from before it confines nothing.
	TCPPorts []int `json:"tcpPorts,omitempty"`
	// ReportEvery is how often the launcher reports though nothing but the traffic changed; 0: only changes.
	ReportEvery Duration `json:"reportEvery,omitempty"`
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
	StateClean    State = "clean"    // nothing of the user is left (ActionClean)
	StateFailed   State = "failed"   // not running, and not started again until a new desired state
)

// The reasons of a failed state.
const (
	ReasonBadState  = "bad_state"  // the desired state broke a rule
	ReasonBadEntry  = "bad_entry"  // the entry is missing, not ours, not executable or not a static linux/amd64 binary
	ReasonSandbox   = "sandbox"    // a part of the sandbox could not be made (D11): code never runs without it
	ReasonCrashLoop = "crash_loop" // Settings.CrashLoopCount crashes within its window
	ReasonVolume    = "volume"     // the volume could not be prepared
	ReasonNotClean  = "not_clean"  // something of the user was left (ActionClean)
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
	// CPUSeconds and MemoryBytes are the container's, from its cgroup, when readable.
	CPUSeconds  float64 `json:"cpuSeconds,omitempty"`
	MemoryBytes int64   `json:"memoryBytes,omitempty"`
	// TCPConfined: the game may listen on no TCP port but Desired.TCPPorts, as the node's Landlock is of ABI 4 or later.
	TCPConfined bool `json:"tcpConfined,omitempty"`
	// SentBytes and ReceivedBytes are what the container's network interfaces carried since it was made, but for loopback.
	SentBytes     uint64 `json:"sentBytes,omitempty"`
	ReceivedBytes uint64 `json:"receivedBytes,omitempty"`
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

// LogBatch is the body of POST /logs.
type LogBatch struct {
	Lines []LogLine `json:"lines"`
}

// Error is the body of every refusal.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Limits of a log batch (launcher.yaml, LogBatch): format bounds, not tunables.
const (
	MaxBatchLines = 1000
	MaxBatchBytes = 1 << 20
)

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

// LauncherSet are the variables the launcher sets itself, which a build may not replace (D28).
var LauncherSet = []string{"HOME", "TMPDIR", "PATH", "GAME_LOG_DIR", "GAME_DUMP_DIR"}

// CheckEnvName refuses a build variable's name that is reserved (D7, D28); nil for one a build may set.
func CheckEnvName(k string) error {
	if !envKeyRe.MatchString(k) {
		return fmt.Errorf("%q is not a variable name", truncate(k))
	}
	if slices.Contains(LauncherSet, k) {
		return fmt.Errorf("variable %s is the launcher's", k)
	}
	for _, p := range ReservedPrefixes {
		if strings.HasPrefix(k, p) {
			return fmt.Errorf("variable %s starts with the reserved %s", k, p)
		}
	}
	return nil
}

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
	case ActionRun, ActionClean:
	default:
		return bad("action %q", truncate(string(d.Action)))
	}
	if d.UID < s.UserFirst || d.UID > s.UserLast || d.GID < s.UserFirst || d.GID > s.UserLast {
		return bad("user %d and group %d outside %d–%d", d.UID, d.GID, s.UserFirst, s.UserLast)
	}
	if d.Action == ActionClean {
		return nil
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
		if err := CheckEnvName(k); err != nil {
			return bad("%v", err)
		}
	}
	if len(d.Ports) < 1 || len(d.Ports) > maxPorts {
		return bad("%d ports", len(d.Ports))
	}
	if len(d.TCPPorts) > maxPorts+1 { // the game's and its control API's
		return bad("%d TCP ports", len(d.TCPPorts))
	}
	for _, p := range slices.Concat(d.Ports, d.TCPPorts) {
		if p < 1 || p > 65535 {
			return bad("port %d", p)
		}
	}
	if d.ReportEvery < 0 {
		return bad("reports every %s", time.Duration(d.ReportEvery))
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
