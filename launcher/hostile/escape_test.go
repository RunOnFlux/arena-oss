//go:build linux

package hostile_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/launcher"
	"github.com/runonflux/arena-oss/launcher/internal/rootrun"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

const pkg = "github.com/runonflux/arena-oss/launcher/hostile"

func TestMain(m *testing.M) {
	sandbox.Init()
	if os.Getenv(roleEnv) == roleLauncher {
		os.Exit(neighbourLauncher())
	}
	os.Exit(rootrun.Main(m))
}

const (
	version = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	uid     = 230001
)

// agent is a minimal stand-in for the agent: one desired state at a time, every report and stdout line kept.
type agent struct {
	desired chan launcher.Desired
	mu      sync.Mutex
	reports []launcher.Actual
	stdout  []string
}

func (a *agent) Desired(ctx context.Context, _ uint64) (launcher.Desired, error) {
	select {
	case d := <-a.desired:
		return d, nil
	case <-ctx.Done():
		return launcher.Desired{}, ctx.Err()
	}
}

func (a *agent) Report(_ context.Context, r launcher.Actual) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reports = append(a.reports, r)
	return nil
}

func (a *agent) Logs(_ context.Context, lines []launcher.LogLine) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range lines {
		if l.Source == launcher.SourceStdout {
			a.stdout = append(a.stdout, l.Text)
		}
	}
	return nil
}

func (a *agent) wait(t *testing.T, what string, ok func(launcher.Actual) bool) launcher.Actual {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		a.mu.Lock()
		for _, r := range a.reports {
			if ok(r) {
				a.mu.Unlock()
				return r
			}
		}
		a.mu.Unlock()
	}
	t.Fatalf("no report %s: %+v", what, a.reports)
	return launcher.Actual{}
}

// line waits for the game's first stdout line and decodes it.
func (a *agent) line(t *testing.T, v any) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		a.mu.Lock()
		if len(a.stdout) > 0 {
			l := a.stdout[0]
			a.mu.Unlock()
			if err := json.Unmarshal([]byte(l), v); err != nil {
				t.Fatalf("%v: %s", err, l)
			}
			return
		}
		a.mu.Unlock()
	}
	t.Fatal("the game printed nothing")
}

// play runs the hostile program as the game of a launcher, from code the way the agent leaves it, with entry as
// the file in the version's folder (from src, with mode).
func play(t *testing.T, src string, mode os.FileMode, args ...string) *agent {
	t.Helper()
	dir := filepath.Join("/data", sandbox.ArenaDir, "code", version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "server")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	a := &agent{desired: make(chan launcher.Desired, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = launcher.New(a, "/data").Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	a.desired <- launcher.Desired{Generation: 1, Action: launcher.ActionRun, UID: uid, GID: uid, Version: version,
		Runtime: "go", Entry: "server", Args: args, Ports: []int{7001}, AgentURL: "http://fluxagent_g:7070", AppName: "g_1",
		Settings: launcher.Settings{UserFirst: 230000, UserLast: 239999, StopGrace: time.Second, BackoffFirst: 200 * time.Millisecond,
			BackoffMax: time.Second, CrashLoopCount: 5, CrashLoopWindow: time.Minute, Limits: launcher.Limits{Processes: 128, OpenFiles: 512},
			KillEvery: 10 * time.Millisecond, LogLineBytes: 1 << 16, LogQueueLines: 1000}}
	a.wait(t, "running", func(r launcher.Actual) bool { return r.State == launcher.StateRunning })
	return a
}

func stop(t *testing.T, a *agent) {
	t.Helper()
	a.desired <- launcher.Desired{Generation: 2, Action: launcher.ActionStop, Settings: launcher.Settings{UserFirst: 230000,
		UserLast: 239999, StopGrace: time.Second, BackoffFirst: time.Second, BackoffMax: time.Second, CrashLoopCount: 1,
		CrashLoopWindow: time.Minute, Limits: launcher.Limits{Processes: 1, OpenFiles: 1}, KillEvery: 10 * time.Millisecond,
		LogLineBytes: 1, LogQueueLines: 1}}
	a.wait(t, "stopped", func(r launcher.Actual) bool { return r.Generation == 2 && r.State == launcher.StateIdle })
	if p, _ := sandbox.Processes(uid); len(p) != 0 {
		t.Errorf("processes of the game outlived its stop: %v", p)
	}
}

// TestEscape runs the hostile corpus against the launcher (arena plan P2.8 T35): a case per threat; each fails if
// the threat succeeds.
func TestEscape(t *testing.T) {
	run := func(t *testing.T) bool { return rootrun.Run(t, pkg, rootrun.Options{}) }

	// TM12: studio code becomes root, or rewrites what root owns: the volume, .arena/, its code; a setuid-root
	// entry gives nothing.
	t.Run("TM12", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := play(t, rootrun.Hostile, 0o755, "escape")
		got := map[string]string{}
		a.line(t, &got)
		stop(t, a)
		for k, v := range got {
			if v == "ok" {
				t.Errorf("%s succeeded", k)
			}
		}
		t.Logf("attempts and answers: %v", got)
		if len(got) < 14 {
			t.Errorf("only %d attempts: %v", len(got), got)
		}
		fi, err := os.Stat(filepath.Join("/data", sandbox.ArenaDir, "code", version, "server"))
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("the code changed: %v %v", fi.Mode(), err)
		}
		// A setuid-root entry (a bundle never makes one: modes are reduced) runs as the tenancy's user.
		b := play(t, rootrun.Hostile, 0o4755, "whoami")
		var w struct {
			EUID   int               `json:"euid"`
			Status map[string]string `json:"status"`
		}
		b.line(t, &w)
		if w.EUID != uid || w.Status["CapEff"] != "0000000000000000" {
			t.Errorf("a setuid-root entry ran with euid %d, CapEff %s", w.EUID, w.Status["CapEff"])
		}
	})

	// TM14: no raw sockets, packet or netlink; no network namespace of its own.
	t.Run("TM14", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := play(t, rootrun.Hostile, 0o755, "sockets")
		got := map[string]string{}
		a.line(t, &got)
		for _, k := range []string{"inet-raw", "inet6-raw", "packet", "netlink", "vsock", "clone-newuser"} {
			if got[k] == "ok" {
				t.Errorf("%s succeeded", k)
			}
		}
	})

	// TM16: exhaustion. A fork bomb stops at the limit and is ended whole; out of memory the game dies, not the
	// launcher, and is started again; a full volume leaves the code alone.
	t.Run("TM16", func(t *testing.T) {
		if !run(t) {
			return
		}
		bomb := play(t, rootrun.Hostile, 0o755, "forkbomb")
		var fb struct {
			Forked  int
			Stopped string
		}
		bomb.line(t, &fb)
		if fb.Stopped != "EAGAIN" || fb.Forked >= 128 {
			t.Errorf("fork bomb %+v", fb)
		}
		stop(t, bomb)

		hog := play(t, rootrun.Hostile, 0o755, "memhog")
		r := hog.wait(t, "the OOM kill", func(r launcher.Actual) bool { return r.LastExit != nil && r.LastExit.OOM })
		if r.LastExit.Signal != "SIGKILL" {
			t.Errorf("%+v", r.LastExit)
		}
		hog.wait(t, "started again", func(r launcher.Actual) bool { return r.Restarts >= 1 && r.State == launcher.StateRunning })
		stop(t, hog)

		disk := play(t, rootrun.Hostile, 0o755, "disk")
		var d struct {
			Wrote   int
			Stopped string
		}
		disk.line(t, &d)
		if d.Stopped != "ENOSPC" {
			t.Errorf("disk %+v", d)
		}
		if _, err := os.Stat(filepath.Join("/data", sandbox.ArenaDir, "code", version, "server")); err != nil {
			t.Error(err)
		}
		stop(t, disk)
	})

	// TM17: the game reads nothing of the launcher's: not its environment, nor its memory; its own environment
	// holds no key.
	t.Run("TM17", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := play(t, rootrun.Hostile, 0o755, "escape")
		got := map[string]string{}
		a.line(t, &got)
		stop(t, a)
		if got["read-launcher-env"] == "ok" || got["read-launcher-mem"] == "ok" {
			t.Errorf("%v", got)
		}
		e := play(t, rootrun.Hostile, 0o755, "env")
		var env []string
		e.line(t, &env)
		for _, kv := range env {
			if strings.Contains(kv, rootrun.LauncherKey) || strings.HasPrefix(kv, "LAUNCHER_") || strings.HasPrefix(kv, "SLOT_") {
				t.Errorf("the game got %s", kv)
			}
		}
	})

	// The server's other container works for another game: what the two may not reach of each other (arena plan P2.8 container
	// lending T37; TM18–TM20, TM23).
	t.Run("neighbour", testNeighbour)

	// TM26: the launcher offers the game nothing to attack: it listens on no port and no socket, so a game cannot
	// forge its state; what it reads from the agent is checked (FuzzDesiredState).
	t.Run("TM26", func(t *testing.T) {
		if !run(t) {
			return
		}
		a := play(t, rootrun.Hostile, 0o755, "sleep")
		for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6", "/proc/net/udp", "/proc/net/udp6", "/proc/net/unix"} {
			if n := listening(t, f); n != 0 {
				t.Errorf("%s: %d sockets bound", f, n)
			}
		}
		stop(t, a)
	})
}

// listening counts the bound sockets a /proc/net table lists (a header line first).
func listening(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	n := -1
	for sc.Scan() {
		n++
	}
	return n
}
