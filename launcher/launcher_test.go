//go:build linux

package launcher

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/internal/rootrun"
	"github.com/runonflux/arena-oss/launcher/native"
	"github.com/runonflux/arena-oss/launcher/native/nativetest"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

const pkg = "github.com/runonflux/arena-oss/launcher"

func TestMain(m *testing.M) {
	sandbox.Init()
	os.Exit(rootrun.Main(m))
}

const version = "4f0c3b1e9d8a7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a291807f6e5d4c3b2a19080"

func testSettings() Settings {
	return Settings{UserFirst: 210000, UserLast: 219999, StopGrace: time.Second, BackoffFirst: 100 * time.Millisecond,
		BackoffMax: time.Second, CrashLoopCount: 5, CrashLoopWindow: time.Minute, Limits: Limits{Processes: 256, OpenFiles: 1024},
		KillEvery: 10 * time.Millisecond, LogLineBytes: 4096, LogQueueLines: 10000}
}

func desired(gen uint64, args ...string) Desired {
	return Desired{Generation: gen, Action: ActionRun, UID: 210001, GID: 210001, Version: version, Runtime: "go",
		Entry: "server", Args: args, Ports: []int{7001, 7002}, AgentURL: "http://fluxagent_game:7070", AppName: "game_1",
		GoMemLimit: "100MiB", GoMaxProcs: 1, Settings: testSettings()}
}

// standIn is the agent's side for the tests: it hands over the desired states the test pushes and keeps every
// report and line; down makes every call fail, as an agent that is gone.
type standIn struct {
	desired chan Desired
	down    atomic.Bool
	slowLog time.Duration

	mu      sync.Mutex
	reports []Actual
	lines   []LogLine
}

func newStandIn() *standIn { return &standIn{desired: make(chan Desired, 16)} }

var errDown = errors.New("the agent is down")

func (s *standIn) Desired(ctx context.Context, _ uint64) (Desired, error) {
	for {
		if s.down.Load() {
			return Desired{}, errDown
		}
		select {
		case d := <-s.desired:
			return d, nil
		case <-ctx.Done():
			return Desired{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *standIn) Report(_ context.Context, a Actual) error {
	if s.down.Load() {
		return errDown
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, a)
	return nil
}

func (s *standIn) Logs(_ context.Context, lines []LogLine) error {
	if s.down.Load() {
		return errDown
	}
	time.Sleep(s.slowLog)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, lines...)
	return nil
}

// waitReport waits for a report that ok accepts and returns it.
func (s *standIn) waitReport(t *testing.T, what string, ok func(Actual) bool) Actual {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, a := range s.reports {
			if ok(a) {
				s.mu.Unlock()
				return a
			}
		}
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := s.lines
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	t.Fatalf("no report %s; reports %+v; last lines %v", what, s.reports, lines)
	return Actual{}
}

func (s *standIn) last() Actual {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reports) == 0 {
		return Actual{}
	}
	return s.reports[len(s.reports)-1]
}

// stdout waits for the first line the game printed on stdout.
func (s *standIn) stdout(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, l := range s.lines {
			if l.Source == SourceStdout {
				s.mu.Unlock()
				return l.Text
			}
		}
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the game printed nothing")
	return ""
}

// setup puts the hostile program where the agent puts a version, starts a launcher on /data with a stand-in agent,
// and returns both.
func setup(t *testing.T) *standIn {
	t.Helper()
	dir := filepath.Join("/data", sandbox.ArenaDir, "code", version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(rootrun.Hostile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	a := newStandIn()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = New(a, "/data").Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return a
}

func running(a Actual) bool { return a.State == StateRunning && a.PID > 0 }

func procsOf(t *testing.T, uid int) []sandbox.Process {
	t.Helper()
	p, err := sandbox.Processes(uid)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// zombiesOf lists the parents of the zombies whose user is uid.
func zombiesOf(uid int) []int {
	var parents []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		s := string(b)
		if strings.Contains(s, "\nState:\tZ") && strings.Contains(s, "\nUid:\t"+strconv.Itoa(uid)+"\t") {
			_, rest, _ := strings.Cut(s, "\nPPid:\t")
			ppid, _ := strconv.Atoi(strings.SplitN(rest, "\n", 2)[0])
			parents = append(parents, ppid)
		}
	}
	return parents
}

// TestLauncher is the process's life under the launcher (arena plan P2.8 T04, D10, D19, L1–L10), against a
// stand-in agent, as root in a container.
func TestLauncher(t *testing.T) {
	run := func(t *testing.T) bool { return rootrun.Run(t, pkg, rootrun.Options{}) }

	t.Run("start-stop", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "sleep")
		r := a.waitReport(t, "running", running)
		if r.Version != version || r.Generation != 1 {
			t.Errorf("%+v", r)
		}
		if len(procsOf(t, 210001)) == 0 {
			t.Fatal("no process of the tenancy's user")
		}
		if l := a.stdout(t); l != "ready" {
			t.Fatalf("first line %q", l)
		}
		stop := desired(2)
		stop.Action = ActionStop
		a.desired <- stop
		r = a.waitReport(t, "idle after the stop", func(a Actual) bool { return a.Generation == 2 && a.State == StateIdle })
		if r.LastExit == nil || r.LastExit.Code != 0 {
			t.Errorf("the game did not end on SIGTERM with code 0: %+v", r.LastExit)
		}
		if p := procsOf(t, 210001); len(p) != 0 {
			t.Errorf("left %v", p)
		}
	})

	// What the container's interfaces carried is reported while nothing else changes (arena plan P2.8 container lending T36).
	t.Run("traffic", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{Network: "bridge"}) {
			return
		}
		a := setup(t)
		const bytes = 200_000
		d := desired(1, "traffic", strconv.Itoa(bytes))
		d.ReportEvery = launcherapi.Duration(100 * time.Millisecond)
		a.desired <- d
		a.waitReport(t, "the bytes sent", func(a Actual) bool { return running(a) && a.SentBytes >= bytes && a.SentBytes < 2*bytes })
		// A new interval alone does not start the game again.
		d.Generation, d.ReportEvery = 2, launcherapi.Duration(time.Second)
		a.desired <- d
		if r := a.waitReport(t, "the next generation", func(a Actual) bool { return a.Generation == 2 }); r.State != StateRunning || r.LastExit != nil {
			t.Errorf("%+v", r)
		}
	})

	// L2: exit code 0 is the exit-and-restart recycle: started again at once, never failed.
	t.Run("exit0-restarts", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "exit", "0")
		a.waitReport(t, "three restarts", func(a Actual) bool { return a.Restarts >= 3 })
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, r := range a.reports {
			if r.State == StateFailed || r.State == StateBackoff {
				t.Fatalf("an exit 0 was paced or failed: %+v", r)
			}
		}
	})

	// L3: a crash is started again after a backoff that doubles.
	t.Run("crash-backoff", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		d := desired(1, "exit", "3")
		d.Settings.CrashLoopCount = 10
		start := time.Now()
		a.desired <- d
		a.waitReport(t, "backoff", func(a Actual) bool { return a.State == StateBackoff && a.LastExit != nil && a.LastExit.Code == 3 })
		a.waitReport(t, "the third restart", func(a Actual) bool { return a.Restarts >= 3 })
		// 100 + 200 + 400 ms of backoff before the third restart's start, and more.
		if since := time.Since(start); since < 700*time.Millisecond {
			t.Errorf("three restarts in %s: no backoff", since)
		}
	})

	// L3: CrashLoopCount crashes within the window: failed, and not started again.
	t.Run("crash-loop-reported", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		d := desired(1, "exit", "3")
		d.Settings.CrashLoopCount = 3
		a.desired <- d
		r := a.waitReport(t, "crash loop", func(a Actual) bool { return a.State == StateFailed })
		if r.Reason != ReasonCrashLoop || r.Restarts != 2 { // three starts, three crashes
			t.Errorf("%+v", r)
		}
		time.Sleep(time.Second)
		if l := a.last(); l.State != StateFailed || l.Restarts != 2 {
			t.Errorf("started again after a crash loop: %+v", l)
		}
	})

	// L4, TM16: a game that ignores SIGTERM and leaves a detached process: every process of its user is killed.
	t.Run("kills-every-descendant", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "daemon")
		a.waitReport(t, "running", running)
		var daemon struct{ Daemon int }
		if err := json.Unmarshal([]byte(a.stdout(t)), &daemon); err != nil || daemon.Daemon == 0 {
			t.Fatalf("%v %+v", err, daemon)
		}
		if len(procsOf(t, 210001)) < 2 {
			t.Fatal("the daemon is not running")
		}
		stop := desired(2)
		stop.Action = ActionStop
		a.desired <- stop
		r := a.waitReport(t, "idle", func(a Actual) bool { return a.Generation == 2 && a.State == StateIdle })
		if r.LastExit == nil || r.LastExit.Signal != "SIGKILL" {
			t.Errorf("%+v", r.LastExit)
		}
		if p := procsOf(t, 210001); len(p) != 0 {
			t.Errorf("left %v", p)
		}
	})

	// The end of a tenancy (arena plan P2.8 quick start D13): the game, its detached process and every kind of file it can
	// leave go, the agent's folder stays, and a second game starts as another user in an empty volume.
	t.Run("clean", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "daemon")
		a.waitReport(t, "running", running)
		a.stdout(t)
		var outside string
		for _, dir := range []string{"/data/home/deep/er", "/dev/shm/theirs"} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		outside = filepath.Join("/data", sandbox.ArenaDir, "kept")
		for _, err := range []error{os.WriteFile("/data/home/deep/er/f", []byte("x"), 0o000), os.WriteFile(outside, nil, 0o600),
			os.Symlink(outside, "/data/link"), unix.Mkfifo("/data/tmp/fifo", 0o600), os.WriteFile("/data/.hidden", nil, 0o600),
			os.Lchown("/dev/shm/theirs", 210001, 210001)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		clean := desired(2)
		clean.Action = ActionClean
		a.desired <- clean
		r := a.waitReport(t, "clean", func(a Actual) bool { return a.Generation == 2 && a.State != StateStopping && a.State != StateIdle })
		if r.State != StateClean || r.LastExit != nil || r.Version != "" {
			t.Fatalf("%+v", r)
		}
		if p := procsOf(t, 210001); len(p) != 0 {
			t.Errorf("left %v", p)
		}
		es, err := os.ReadDir("/data")
		if err != nil || len(es) != 1 || es[0].Name() != sandbox.ArenaDir {
			t.Errorf("the volume holds %v %v", es, err)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("the agent's own file went with a link to it: %v", err)
		}
		if _, err := os.Lstat("/dev/shm/theirs"); err == nil {
			t.Error("the user's shared memory folder is left")
		}
		next := desired(3, "whoami")
		next.UID, next.GID = 210002, 210002
		a.desired <- next
		a.waitReport(t, "the next game", func(a Actual) bool { return a.Generation == 3 && a.State == StateRunning })
	})
	// What cannot be removed is reported, never passed over.
	t.Run("not-clean", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{Docker: []string{"--tmpfs", "/data/busy"}}) { // a mount: it cannot go
			return
		}
		a := setup(t)
		a.desired <- desired(1, "sleep")
		a.waitReport(t, "running", running)
		clean := desired(2)
		clean.Action = ActionClean
		a.desired <- clean
		r := a.waitReport(t, "not clean", func(a Actual) bool { return a.Generation == 2 && a.State == StateFailed })
		if r.Reason != ReasonNotClean || r.Detail == "" {
			t.Fatalf("%+v", r)
		}
	})

	// The launcher reaps the orphans reparented to it, and the game's own zombies once the game is gone.
	t.Run("zombies-reaped", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "zombies")
		a.waitReport(t, "running", running)
		a.stdout(t)
		time.Sleep(2500 * time.Millisecond) // the orphan holds for 1 s, then exits as the launcher's child
		// The game's own children are its zombies, which it never waits for; the orphan, reparented to the
		// launcher, is reaped.
		if z := zombiesOf(210001); slices.Contains(z, os.Getpid()) || len(z) == 0 {
			t.Errorf("zombies' parents %v; the launcher is %d", z, os.Getpid())
		}
		stop := desired(2)
		stop.Action = ActionStop
		a.desired <- stop
		a.waitReport(t, "idle", func(a Actual) bool { return a.Generation == 2 && a.State == StateIdle })
		time.Sleep(1500 * time.Millisecond)
		if z := zombiesOf(210001); len(z) != 0 {
			t.Errorf("zombies after the game ended, with parents %v", z)
		}
	})

	// TM17, D10: the game's environment is exactly the process contract's; nothing of the launcher's.
	t.Run("env-scrubbed", func(t *testing.T) {
		if !run(t) {
			return
		}
		if os.Getenv("LAUNCHER_KEY") == "" {
			t.Fatal("the launcher has no key: the case proves nothing")
		}
		a := setup(t)
		d := desired(1, "env")
		d.Env = []string{"MY_SETTING=1", "GOMAXPROCS=3"}
		a.desired <- d
		var env []string
		if err := json.Unmarshal([]byte(a.stdout(t)), &env); err != nil {
			t.Fatal(err)
		}
		slices.Sort(env)
		want := []string{"AGENT_URL=http://fluxagent_game:7070", "ARENA_DATA_DIR=/data/home", "ARENA_PORTS=7001,7002",
			"FLUX_APP_NAME=game_1", "GAME_DUMP_DIR=/data/crash", "GAME_LOG_DIR=/data/logs", "GOMAXPROCS=3", "GOMEMLIMIT=100MiB",
			"HOME=/data/home", "MY_SETTING=1", "PATH=" + PATH, "TMPDIR=/data/tmp"}
		if !slices.Equal(env, want) {
			t.Errorf("env\n%v\nwant\n%v", env, want)
		}
	})

	// L10: a game that prints without end: lines are cut at the cap, those the agent cannot take are dropped and
	// counted, and the launcher still stops the game at once.
	t.Run("log-flood", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.slowLog = 5 * time.Millisecond
		d := desired(1, "flood", "300000")
		d.Settings.LogQueueLines, d.Settings.LogLineBytes = 100, 64
		a.desired <- d
		a.waitReport(t, "lines dropped", func(a Actual) bool { return a.DroppedLines > 1000 })
		stop := desired(2)
		stop.Action = ActionStop
		stop.Settings = d.Settings
		began := time.Now()
		a.desired <- stop
		a.waitReport(t, "idle", func(a Actual) bool { return a.Generation == 2 && a.State == StateIdle })
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("the stop took %s", took)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, l := range a.lines {
			if l.Source == SourceStdout && len(l.Text) > 64 {
				t.Fatalf("a line of %d bytes", len(l.Text))
			}
		}
	})

	// TM26: a desired state that breaks a rule is refused with the reason, and a running game is left as it is.
	t.Run("bad-state", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		bad := desired(1, "sleep")
		bad.Env = []string{"LD_PRELOAD=/data/home/x.so"}
		a.desired <- bad
		a.waitReport(t, "refused", func(a Actual) bool { return a.Generation == 1 && a.Reason == ReasonBadState })
		a.desired <- desired(2, "sleep")
		r := a.waitReport(t, "running", func(a Actual) bool { return a.Generation == 2 && running(a) })
		worse := desired(3, "sleep")
		worse.UID = 0
		a.desired <- worse
		r3 := a.waitReport(t, "refused", func(a Actual) bool { return a.Generation == 3 && a.Reason == ReasonBadState })
		if r3.State != StateRunning || r3.PID != r.PID {
			t.Errorf("the running game was touched: %+v, before %+v", r3, r)
		}
		if p := procsOf(t, 0); len(p) == 0 {
			t.Error("cannot see root's processes")
		}
	})

	// L1: the entry is missing, not executable, writable by others, a link, or not a static linux/amd64 binary.
	t.Run("bad-entry", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		dir := filepath.Join("/data", sandbox.ArenaDir, "code", version)
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(os.WriteFile(filepath.Join(dir, "script"), []byte("#!/bin/sh\necho hi\n"), 0o755))
		must(os.WriteFile(filepath.Join(dir, "noexec"), must2(os.ReadFile(rootrun.Hostile)), 0o644))
		must(os.WriteFile(filepath.Join(dir, "open"), must2(os.ReadFile(rootrun.Hostile)), 0o755))
		must(os.Chmod(filepath.Join(dir, "open"), 0o777))
		must(os.Symlink("server", filepath.Join(dir, "link")))
		must(os.WriteFile(filepath.Join(dir, "arm"), armELF(), 0o755))
		for i, entry := range []string{"missing", "script", "noexec", "open", "link", "arm"} {
			d := desired(uint64(i+1), "sleep")
			d.Entry = entry
			a.desired <- d
			r := a.waitReport(t, entry, func(a Actual) bool { return a.Generation == uint64(i+1) && a.State == StateFailed })
			if r.Reason != ReasonBadEntry {
				t.Errorf("%s: %+v", entry, r)
			}
		}
		if p := procsOf(t, 210001); len(p) != 0 {
			t.Errorf("something ran: %v", p)
		}
	})

	// Arena plan P2.8 container lending D25: on native an entry may be static, or ask for the image's own loader; what the
	// image could not start is refused with the reason, and never run. The files are headers only: running one of them
	// would fail as `sandbox`, not as bad_entry. (A dynamic server that runs: images/runtime's TestRuntimeImage.)
	t.Run("native-entry", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		refusesNative(t, a, 1, "script", []byte("#!/bin/sh\nexec ./server\n"), "not a script")
		refusesNative(t, a, 2, "arm", nativetest.Program{Machine: elf.EM_AARCH64}.ELF(), "not a linux/amd64 executable")
		refusesNative(t, a, 3, "musl", nativetest.Program{Loader: "/lib/ld-musl-x86_64.so.1"}.ELF(), "/lib/ld-musl-x86_64.so.1")
		refusesNative(t, a, 4, "library", nativetest.Program{Loader: native.Loader, Needed: []string{"libudev.so.1"}}.ELF(), "libudev.so.1")
		if p := procsOf(t, 210001); len(p) != 0 {
			t.Errorf("something ran: %v", p)
		}
		d := desired(5, "env")
		d.Runtime = "native"
		a.desired <- d
		var env []string
		if err := json.Unmarshal([]byte(a.stdout(t)), &env); err != nil {
			t.Fatal(err)
		}
		slices.Sort(env)
		want := []string{"AGENT_URL=http://fluxagent_game:7070", "ARENA_DATA_DIR=/data/home", "ARENA_PORTS=7001,7002",
			"FLUX_APP_NAME=game_1", "GAME_DUMP_DIR=/data/crash", "GAME_LOG_DIR=/data/logs", "HOME=/data/home",
			"LD_LIBRARY_PATH=/data/.arena/code/" + version, "PATH=" + PATH, "TMPDIR=/data/tmp"}
		if !slices.Equal(env, want) {
			t.Errorf("env\n%v\nwant\n%v", env, want)
		}
	})
	t.Run("glibc-too-new", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		refusesNative(t, a, 1, "new", nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6"},
			Versions: map[string][]string{"libc.so.6": {"GLIBC_2.2.5", "GLIBC_2.99"}}}.ELF(), "GLIBC_2.99")
	})

	// P2.8 N6, L9: with the agent gone the game runs on, a crash is started again, and when the agent is back the
	// same state in a new generation leaves the game running.
	t.Run("keeps-running-without-agent", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := setup(t)
		a.desired <- desired(1, "sleep")
		first := a.waitReport(t, "running", running)
		a.down.Store(true)
		if err := unix.Kill(first.PID, unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		var again []sandbox.Process
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if again = procsOf(t, 210001); len(again) > 0 && again[0].PID != first.PID {
				break
			}
		}
		if len(again) == 0 || again[0].PID == first.PID {
			t.Fatalf("not started again while the agent was down: %v", again)
		}
		a.down.Store(false)
		r := a.waitReport(t, "running again", func(a Actual) bool { return running(a) && a.Restarts == 1 })
		a.desired <- desired(2, "sleep")
		r2 := a.waitReport(t, "generation 2", func(a Actual) bool { return a.Generation == 2 })
		if r2.PID != r.PID || r2.State != StateRunning {
			t.Errorf("the same state in a new generation restarted the game: %+v, before %+v", r2, r)
		}
	})
}

// refusesNative writes an entry of the version and expects it refused as bad_entry, with want in the reason.
func refusesNative(t *testing.T, a *standIn, gen uint64, name string, file []byte, want string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join("/data", sandbox.ArenaDir, "code", version, name), file, 0o755); err != nil {
		t.Fatal(err)
	}
	d := desired(gen)
	d.Runtime, d.Entry = "native", name
	a.desired <- d
	r := a.waitReport(t, name, func(a Actual) bool { return a.Generation == gen && a.State == StateFailed })
	if r.Reason != ReasonBadEntry || !strings.Contains(r.Detail, want) {
		t.Errorf("%s: %+v, want bad_entry with %q", name, r, want)
	}
}

func must2(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// armELF is the header of a static linux/arm64 executable: right format, wrong machine.
func armELF() []byte {
	h := make([]byte, 64)
	copy(h, "\x7fELF")
	h[4], h[5], h[6] = 2, 1, 1 // 64-bit, little-endian, version 1
	h[16] = 2                  // ET_EXEC
	h[18] = 183                // EM_AARCH64
	h[20] = 1
	h[52] = 64 // e_ehsize
	return h
}
