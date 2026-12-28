//go:build linux

package sandbox_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher/internal/rootrun"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

const pkg = "github.com/runonflux/arena-oss/launcher/sandbox"

func TestMain(m *testing.M) {
	sandbox.Init()
	os.Exit(rootrun.Main(m))
}

// The tenancy of these tests: a user no other process on the machine has, since RLIMIT_NPROC counts the user's
// processes on the whole kernel (Docker shares it).
const uid, gid = 210001, 210001

var limits = sandbox.Limits{Processes: 256, OpenFiles: 1024}

// game is one run of the hostile program as a game under the sandbox.
type game struct {
	pid    int
	rep    sandbox.Report
	stdout *bufio.Reader
	r      *os.File
}

// code puts the hostile program where the agent puts a version: root-owned, under .arena/code.
func code(t *testing.T) string {
	t.Helper()
	dir := "/data/.arena/code/v1"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(rootrun.Hostile)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "server")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func start(t *testing.T, path string, args ...string) *game {
	t.Helper()
	return startOn(t, nil, path, args...)
}

// startOn is start for a game kept to those TCP ports.
func startOn(t *testing.T, tcp []int, path string, args ...string) *game {
	t.Helper()
	writable, err := sandbox.PrepareVolume("/data", uid, gid)
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	pid, rep, err := sandbox.Start(sandbox.Spec{UID: uid, GID: gid, Path: path, Args: append([]string{"server"}, args...),
		Env: []string{"HOME=/data/home", "PATH=/usr/bin:/bin"}, Dir: "/data/home", Limits: limits, Writable: writable, TCPPorts: tcp}, w, os.Stderr)
	_ = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	g := &game{pid: pid, rep: rep, stdout: bufio.NewReader(r), r: r}
	t.Cleanup(func() {
		_, _ = sandbox.KillUser(uid, 5*time.Second, 10*time.Millisecond)
		reap()
		_ = r.Close()
	})
	return g
}

// reap collects every exited child: the test is the container's first process, so orphans come to it.
func reap() {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
	}
}

func (g *game) read(t *testing.T, v any) {
	t.Helper()
	line, err := g.stdout.ReadBytes('\n')
	if err != nil {
		t.Fatalf("the game printed nothing: %v", err)
	}
	if err := json.Unmarshal(line, v); err != nil {
		t.Fatalf("%v: %s", err, line)
	}
}

func (g *game) wait(t *testing.T) unix.WaitStatus {
	t.Helper()
	var ws unix.WaitStatus
	if _, err := unix.Wait4(g.pid, &ws, 0, nil); err != nil {
		t.Fatal(err)
	}
	return ws
}

type who struct {
	Status     map[string]string `json:"status"`
	NProc      uint64            `json:"nproc"`
	NoFile     uint64            `json:"nofile"`
	Core       uint64            `json:"core"`
	OOMScore   string            `json:"oomScoreAdj"`
	LowerOOM   string            `json:"lowerOomScoreAdj"`
	Cwd        string            `json:"cwd"`
	EUID       int               `json:"euid"`
	Executable string            `json:"executable"`
}

func whoami(t *testing.T, path string) who {
	t.Helper()
	g := start(t, path, "whoami")
	var w who
	g.read(t, &w)
	g.wait(t)
	return w
}

// TestSandbox proves each part of D11 on a container as Docker makes it, as root (arena plan P2.8 T04). Each case
// names the threat it holds.
func TestSandbox(t *testing.T) {
	// TM12: the game is the tenancy's user, with no other group and no capability in any set.
	t.Run("user-and-capabilities", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		w := whoami(t, code(t))
		id := strconv.Itoa(uid)
		if w.Status["Uid"] != strings.Repeat(id+"\t", 3)+id || w.Status["Gid"] != strings.Repeat(id+"\t", 3)+id {
			t.Errorf("uid %q gid %q", w.Status["Uid"], w.Status["Gid"])
		}
		if w.Status["Groups"] != "" {
			t.Errorf("groups %q", w.Status["Groups"])
		}
		for _, c := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
			if w.Status[c] != "0000000000000000" {
				t.Errorf("%s %s", c, w.Status[c])
			}
		}
		if w.Cwd != "/data/home" {
			t.Errorf("cwd %s", w.Cwd)
		}
	})

	// A game beside a neighbour of another tenancy listens on its own TCP ports alone (arena plan P2.8 container lending
	// T36), and says so where the kernel cannot keep it to them.
	t.Run("tcp-bind", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		got := map[string]string{}
		g := startOn(t, []int{7001, 7071}, code(t), "bind", "7001,7071,7002,0")
		g.read(t, &got)
		g.wait(t)
		if g.rep.TCPConfined != (g.rep.Landlock >= 4) {
			t.Errorf("Landlock %d and TCP confined %v", g.rep.Landlock, g.rep.TCPConfined)
		}
		for _, k := range []string{"tcp 7001", "go 7001", "tcp 7071", "go 7071", "udp"} {
			if got[k] != "ok" {
				t.Errorf("%s: %s, want ok", k, got[k])
			}
		}
		if g.rep.TCPConfined {
			for _, k := range []string{"tcp 7002", "tcp 0", "mptcp 7002", "mptcp 0", "go 7002", "go 0"} {
				if got[k] == "ok" {
					t.Errorf("%s: a port that is not the game's was bound", k)
				}
			}
		} else {
			t.Log("this kernel's Landlock does not confine TCP: only the report is tested")
		}
		// With no neighbour nothing is confined.
		got = map[string]string{}
		g = start(t, code(t), "bind", "7002")
		g.read(t, &got)
		g.wait(t)
		if g.rep.TCPConfined || got["tcp 7002"] != "ok" || got["go 7002"] != "ok" {
			t.Errorf("without ports to keep to: %+v %v", g.rep, got)
		}
	})

	// TM12: no new privileges, so a setuid-root file gives the game nothing.
	t.Run("no-new-privileges", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		if w := whoami(t, code(t)); w.Status["NoNewPrivs"] != "1" {
			t.Errorf("NoNewPrivs %q", w.Status["NoNewPrivs"])
		}
		w := whoami(t, rootrun.HostileSetuid)
		if w.EUID != uid || w.Status["CapEff"] != "0000000000000000" {
			t.Errorf("a setuid-root program ran with euid %d, CapEff %s", w.EUID, w.Status["CapEff"])
		}
	})

	// TM12, TM14, TM18: every call of the filter's list is refused, one case per call; our filter is installed on
	// top of Docker's.
	t.Run("calls-refused", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		w := whoami(t, code(t))
		if w.Status["Seccomp"] != "2" {
			t.Fatalf("Seccomp %q", w.Status["Seccomp"])
		}
		mine, _ := os.ReadFile("/proc/self/status")
		if n := regexp.MustCompile(`Seccomp_filters:\s+(\d+)`).FindStringSubmatch(string(mine)); n != nil {
			before, _ := strconv.Atoi(n[1])
			if w.Status["Seccomp_filters"] != strconv.Itoa(before+1) {
				t.Errorf("the game has %s filters, the launcher %d: ours is not on top", w.Status["Seccomp_filters"], before)
			}
		}
		g := start(t, code(t), "calls")
		got := map[string]string{}
		g.read(t, &got)
		g.wait(t)
		for _, r := range sandbox.RefusedCalls() {
			t.Run(r.Name, func(t *testing.T) {
				if want := unix.ErrnoName(r.Errno); got[r.Name] != want {
					t.Errorf("%s answered %s, want %s (%s)", r.Name, got[r.Name], want, r.Why)
				}
			})
		}
	})

	// TM14: no raw sockets, no packet, netlink or other families; no new user namespace by clone. The game's own
	// IPv4, IPv6 and Unix sockets work.
	t.Run("raw-socket", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		g := start(t, code(t), "sockets")
		got := map[string]string{}
		g.read(t, &got)
		g.wait(t)
		for k, want := range map[string]string{"inet-raw": "EPERM", "inet6-raw": "EPERM", "packet": "EAFNOSUPPORT",
			"netlink": "EAFNOSUPPORT", "vsock": "EAFNOSUPPORT", "clone-newuser": "EPERM",
			"inet-udp": "ok", "inet6-tcp": "ok", "unix-stream": "ok"} {
			if got[k] != want {
				t.Errorf("%s: %s, want %s", k, got[k], want)
			}
		}
	})

	// TM16: the process and open-file limits, no core files, the game first for the OOM killer.
	t.Run("limits", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		g := start(t, code(t), "whoami")
		var w who
		g.read(t, &w)
		g.wait(t)
		if w.NProc != limits.Processes || w.NoFile != limits.OpenFiles || w.Core != 0 || w.OOMScore != "1000" {
			t.Errorf("nproc %d nofile %d core %d oom %s", w.NProc, w.NoFile, w.Core, w.OOMScore)
		}
		if g.rep.Landlock > 0 && w.LowerOOM == "ok" {
			t.Error("under Landlock the game lowered its OOM score")
		}
		t.Logf("lowering its OOM score: %s (Landlock %d)", w.LowerOOM, g.rep.Landlock)
		f := start(t, code(t), "fds")
		var fds struct {
			Opened  int
			Stopped string
		}
		f.read(t, &fds)
		f.wait(t)
		if fds.Stopped != "EMFILE" || fds.Opened >= int(limits.OpenFiles) {
			t.Errorf("open files: %+v", fds)
		}
	})

	// TM16, L5: a fork bomb stops at the process limit; the launcher, root, is not limited and ends it.
	t.Run("fork-bomb", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		g := start(t, code(t), "forkbomb")
		var res struct {
			Forked  int
			Stopped string
		}
		g.read(t, &res)
		if res.Stopped != "EAGAIN" || res.Forked >= int(limits.Processes) {
			t.Errorf("fork bomb: %+v", res)
		}
		left, err := sandbox.KillUser(uid, 10*time.Second, 10*time.Millisecond)
		if err != nil || len(left) != 0 {
			t.Fatalf("left %v, %v", left, err)
		}
		reap()
		// The launcher still starts processes.
		if w := whoami(t, code(t)); w.EUID != uid {
			t.Errorf("after the bomb: %+v", w)
		}
	})

	// TM12, L11: the game can make files only in its four folders (and, without Landlock, Docker's /dev/shm and
	// /dev/mqueue); not in the volume's root, .arena/, its code or the image.
	t.Run("writable-paths", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		g := start(t, code(t), "writable")
		var got []string
		g.read(t, &got)
		g.wait(t)
		want := []string{"/data/crash", "/data/home", "/data/logs", "/data/tmp"}
		allowed := slices.Clone(want)
		if g.rep.Landlock == 0 {
			allowed = append(allowed, "/dev/shm", "/dev/mqueue")
		}
		for _, w := range want {
			if !slices.Contains(got, w) {
				t.Errorf("%s is not writable", w)
			}
		}
		for _, p := range got {
			if !slices.Contains(allowed, p) {
				t.Errorf("%s is writable", p)
			}
		}
		t.Logf("writable: %v (Landlock %d)", got, g.rep.Landlock)
	})

	// TM17: the launcher's environment (LAUNCHER_KEY) is not the game's to read, nor its memory.
	t.Run("cannot-read-launcher-env", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		if !strings.Contains(string(must(os.ReadFile("/proc/1/environ"))), rootrun.LauncherKey) {
			t.Fatal("the launcher's environment lacks the key: the case proves nothing")
		}
		got := escape(t)
		for _, k := range []string{"read-launcher-env", "read-launcher-mem"} {
			if got[k] != "EACCES" && got[k] != "EPERM" {
				t.Errorf("%s: %s", k, got[k])
			}
		}
	})

	// TM12, TM13: the game cannot signal or trace the launcher.
	t.Run("cannot-signal-launcher", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		got := escape(t)
		for _, k := range []string{"signal-launcher", "ptrace-launcher"} {
			if got[k] != "EPERM" {
				t.Errorf("%s: %s", k, got[k])
			}
		}
	})

	// TM16, L6: out of memory, the kernel kills the game, not the launcher, though the launcher holds more memory
	// than the game when the container's limit is reached.
	t.Run("oom-kills-game-not-launcher", func(t *testing.T) {
		if !rootrun.Run(t, pkg, rootrun.Options{}) {
			return
		}
		ballast := make([]byte, 300<<20) // of the container's 512 MiB
		for i := 0; i < len(ballast); i += 4096 {
			ballast[i] = 1
		}
		g := start(t, code(t), "memhog")
		ws := g.wait(t)
		if !ws.Signaled() || ws.Signal() != unix.SIGKILL {
			t.Errorf("the game ended with %v", ws)
		}
		ev, _ := os.ReadFile("/sys/fs/cgroup/memory.events")
		if !regexp.MustCompile(`oom_kill [1-9]`).Match(ev) {
			t.Errorf("no OOM kill counted: %s", ev)
		}
		ballast[len(ballast)-1] = 2
	})

	// D11, D24: the launcher refuses to run code when any part cannot be made; nothing of the game runs.
	t.Run("refuses-without-sandbox", func(t *testing.T) {
		for _, c := range []struct {
			name, part string
			docker     []string
		}{
			{"not-root", "drop the bounding set", []string{"--user", "1000:1000"}},
			{"no-setpcap", "drop the bounding set", []string{"--cap-drop", "SETPCAP"}},
			{"no-setuid", "user", []string{"--cap-drop", "SETUID"}},
			{"no-setgid", "group", []string{"--cap-drop", "SETGID"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				if !rootrun.Run(t, pkg, rootrun.Options{Docker: c.docker}) {
					return
				}
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				_, _, err = sandbox.Start(sandbox.Spec{UID: uid, GID: gid, Path: rootrun.Hostile, Args: []string{"server", "whoami"},
					Dir: "/", Limits: limits}, w, os.Stderr)
				_ = w.Close()
				if !errors.Is(err, sandbox.ErrSandbox) || !strings.Contains(err.Error(), c.part) {
					t.Errorf("Start: %v, want a refusal at %q", err, c.part)
				}
				if out, _ := io.ReadAll(r); len(out) != 0 {
					t.Errorf("the game ran: %s", out)
				}
				reap()
			})
		}
	})
}

func escape(t *testing.T) map[string]string {
	t.Helper()
	g := start(t, code(t), "escape")
	got := map[string]string{}
	g.read(t, &got)
	g.wait(t)
	return got
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}
