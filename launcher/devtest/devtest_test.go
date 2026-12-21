//go:build linux && devlauncher

// Package devtest tests the launcher built with the tag devlauncher (arena plan P2.8 D24): arena-dev's, which runs
// code without the sandbox and without root. Run it with go test -tags devlauncher ./launcher/devtest/.
package devtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

const version = "4f0c3b1e9d8a7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a291807f6e5d4c3b2a19080"

// game prints its ports and folder, starts a child that outlives nothing, and waits.
const game = `package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "child" {
		time.Sleep(time.Hour)
		return
	}
	c := exec.Command(os.Args[0], "child")
	_ = c.Start()
	wd, _ := os.Getwd()
	fmt.Println("ports=" + os.Getenv("ARENA_PORTS") + " dir=" + wd + " child=" + strconv.Itoa(c.Process.Pid))
	time.Sleep(time.Hour)
}
`

type standIn struct {
	desired chan launcher.Desired
	mu      sync.Mutex
	reports []launcher.Actual
	lines   []launcher.LogLine
}

func (s *standIn) Desired(ctx context.Context, _ uint64) (launcher.Desired, error) {
	select {
	case d := <-s.desired:
		return d, nil
	case <-ctx.Done():
		return launcher.Desired{}, ctx.Err()
	}
}

func (s *standIn) Report(_ context.Context, a launcher.Actual) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, a)
	return nil
}

func (s *standIn) Logs(_ context.Context, lines []launcher.LogLine) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, lines...)
	return nil
}

func (s *standIn) wait(t *testing.T, what string, ok func([]launcher.Actual, []launcher.LogLine) bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		done := ok(s.reports, s.lines)
		s.mu.Unlock()
		if done {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("no %s; reports %+v; lines %+v", what, s.reports, s.lines)
}

// TestDevLauncher: as a user other than root, the dev launcher starts the version the agent wrote with the process
// contract's ports and folder, and stopping it ends the game and the processes it started.
func TestDevLauncher(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the dev launcher is for a developer's machine, not root")
	}
	data := t.TempDir()
	codeDir := filepath.Join(data, sandbox.ArenaDir, "code", version)
	if err := os.MkdirAll(codeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(game), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(codeDir, "server"), "main.go")
	build.Dir = src
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GO111MODULE=off", "GOOS=linux", "GOARCH=amd64")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Chmod(filepath.Join(codeDir, "server"), 0o755); err != nil { // as the agent writes it, whatever the umask
		t.Fatal(err)
	}

	a := &standIn{desired: make(chan launcher.Desired, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = launcher.New(a, data).Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	s := launcher.Settings{UserFirst: 210000, UserLast: 219999, StopGrace: time.Second, BackoffFirst: 100 * time.Millisecond,
		BackoffMax: time.Second, CrashLoopCount: 5, CrashLoopWindow: time.Minute, Limits: launcher.Limits{Processes: 256, OpenFiles: 1024},
		KillEvery: 10 * time.Millisecond, LogLineBytes: 4096, LogQueueLines: 10000}
	d := launcher.Desired{Generation: 1, Action: launcher.ActionRun, UID: 210001, GID: 210001, Version: version, Runtime: "go",
		Entry: "server", Ports: []int{7001, 7002}, AgentURL: "http://127.0.0.1:1", AppName: "game_1", Settings: s}
	a.desired <- d
	var line string
	a.wait(t, "line from the game", func(_ []launcher.Actual, ls []launcher.LogLine) bool {
		for _, l := range ls {
			if l.Source == launcher.SourceStdout {
				line = l.Text
				return true
			}
		}
		return false
	})
	if want := "ports=7001,7002 dir=" + filepath.Join(data, "home"); !strings.HasPrefix(line, want) {
		t.Fatalf("the game printed %q, not %q...", line, want)
	}
	var child int
	if i := strings.Index(line, "child="); i >= 0 {
		child = atoi(line[i+len("child="):])
	}
	if child == 0 || unix.Kill(child, 0) != nil {
		t.Fatalf("no child running: %q", line)
	}

	d.Generation, d.Action = 2, launcher.ActionStop
	a.desired <- d
	a.wait(t, "idle report", func(rs []launcher.Actual, _ []launcher.LogLine) bool {
		return len(rs) > 0 && rs[len(rs)-1].State == launcher.StateIdle && rs[len(rs)-1].LastExit != nil
	})
	for deadline := time.Now().Add(5 * time.Second); unix.Kill(child, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the game's child %d outlived the stop", child)
		}
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}
