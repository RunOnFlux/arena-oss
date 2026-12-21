// Package runtimego tests the Go runtime image (arena plan P2.8 T05): its launcher, from the image's entrypoint, takes
// a desired state from an agent over /launcher/v1/ with LAUNCHER_KEY and runs a Go program under the sandbox, as
// Docker runs a container on a Flux node; the program can write only the game's folders; and a game sent as a code
// bundle passes the Arena Contract's suite on it.
package runtimego

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/conformance"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

// fakeAgentEnv makes this test binary the agent in its own container.
const fakeAgentEnv = "RUNTIME_GO_FAKE_AGENT"

const key = "6c61756e636865722d6b65792d666f722d7468652d696d6167652d746573742e" // 32 bytes in hex

// version stands for the code version's SHA-256: the launcher runs /data/.arena/code/<version>/<entry>, where the
// agent copies it.
const version = "5e7a6b1d2c3f4e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f90"

// fakeAgentMode is the hostile program's mode the fake agent asks for (whoami by default).
const fakeAgentMode = "RUNTIME_GO_MODE"

// TestFakeAgent is the agent's side, run in its container: it serves one desired state (the hostile program at
// /data/.arena/code/<version>/server, in the mode RUNTIME_GO_MODE names), prints every report and log line it receives,
// and ends once the game's first line of output, its one JSON answer, arrives.
func TestFakeAgent(t *testing.T) {
	if os.Getenv(fakeAgentEnv) != "1" {
		t.Skip("runs in the agent's container of TestRuntimeImage")
	}
	done := make(chan struct{})
	mode := os.Getenv(fakeAgentMode)
	if mode == "" {
		mode = "whoami"
	}
	b := &fakeBackend{done: done, mode: mode}
	k, _ := hex.DecodeString(key)
	srv := &http.Server{Addr: ":7070", Handler: launcherapi.Handler(func() []byte { return k }, b, time.Second),
		ReadHeaderTimeout: time.Second}
	go func() { _ = srv.ListenAndServe() }()
	select {
	case <-done:
		time.Sleep(500 * time.Millisecond)
	case <-time.After(90 * time.Second):
		t.Errorf("no %s answer from the game", mode)
	}
	_ = srv.Close()
}

type fakeBackend struct {
	done   chan struct{}
	mode   string
	closed bool
}

func (f *fakeBackend) Desired(ctx context.Context, after uint64) (launcherapi.Desired, bool) {
	if after >= 1 {
		<-ctx.Done()
		return launcherapi.Desired{}, false
	}
	return launcherapi.Desired{Generation: 1, Action: launcherapi.ActionRun, UID: 210001, GID: 210001, Version: version,
		Runtime: "go", Entry: "server", Args: []string{f.mode}, Ports: []int{7001}, GoMemLimit: "64MiB", GoMaxProcs: 1,
		Settings: launcherapi.Settings{UserFirst: 210000, UserLast: 219999, StopGrace: time.Second,
			BackoffFirst: time.Second, BackoffMax: 5 * time.Second, CrashLoopCount: 1000, CrashLoopWindow: time.Minute,
			Limits: launcherapi.Limits{Processes: 256, OpenFiles: 1024}, KillEvery: 10 * time.Millisecond,
			LogLineBytes: 65536, LogQueueLines: 1000}}, true
}

func (f *fakeBackend) Actual(a launcherapi.Actual) {
	b, _ := json.Marshal(a)
	fmt.Println("ACTUAL " + string(b))
}

func (f *fakeBackend) Logs(ls []launcherapi.LogLine) {
	for _, l := range ls {
		fmt.Println("LOG " + l.Source + " " + l.Text)
		if l.Source == launcherapi.SourceStdout && !f.closed {
			f.closed = true
			close(f.done)
		}
	}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func randomName() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// goVersion reads tools/versions.env's GO_VERSION.
func goVersion(t *testing.T, root string) string {
	f, err := os.Open(filepath.Join(root, "tools", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "GO_VERSION="); ok {
			return v
		}
	}
	t.Fatal("no GO_VERSION")
	return ""
}

// rig is what TestRuntimeImage's cases share: the runtime image, built once, and a folder of binaries.
type rig struct {
	root, name, dir string
	runtimeImg      string
}

// build builds the Go binaries of pkgs into r.dir, static for linux/amd64, each named by its key.
func (r *rig) build(t *testing.T, pkgs map[string]string) {
	t.Helper()
	env := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	for name, pkg := range pkgs {
		args := []string{"build", "-trimpath", "-o", filepath.Join(r.dir, name), pkg}
		if pkg == "." {
			args = []string{"test", "-c", "-o", filepath.Join(r.dir, name), "."}
		}
		cmd := exec.Command("go", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// image builds an image named r.name + ":" + tag from r.dir with the Dockerfile body df.
func (r *rig) image(t *testing.T, tag, df string) string {
	t.Helper()
	img := r.name + ":" + tag
	f := filepath.Join(r.dir, "Dockerfile."+tag)
	if err := os.WriteFile(f, []byte(df), 0o600); err != nil {
		t.Fatal(err)
	}
	docker(t, "build", "-q", "-f", f, "-t", img, r.dir)
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", img).Run() })
	return img
}

// hostile runs the hostile program in mode in the runtime image, given by the fake agent in another container on its
// own network, and returns the fake agent's output: the launcher's reports (ACTUAL) and the game's lines (LOG).
func (r *rig) hostile(t *testing.T, mode string) string {
	t.Helper()
	name := r.name + "-" + mode
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name+"-game", name+"-agent").Run()
		_ = exec.Command("docker", "network", "rm", name).Run()
	})
	docker(t, "network", "create", name)
	docker(t, "run", "-d", "--name", name+"-agent", "--network", name, "--network-alias", "agent",
		"-e", fakeAgentEnv+"=1", "-e", fakeAgentMode+"="+mode, r.name+":fakeagent", "/test", "-test.run", "^TestFakeAgent$", "-test.v")
	docker(t, "run", "-d", "--name", name+"-game", "--network", name, "--memory", "256m",
		"-e", "AGENT_URL=http://agent:7070", "-e", "LAUNCHER_KEY="+key, "-e", "FLUX_APP_NAME=imagetest", r.name+":hostile")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "wait", name+"-agent").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "0" {
		logs, _ := exec.Command("docker", "logs", name+"-game").CombinedOutput()
		agent, _ := exec.Command("docker", "logs", name+"-agent").CombinedOutput()
		t.Fatalf("the agent's side ended %q %v:\n%s\nthe launcher said:\n%s", out, err, agent, logs)
	}
	return docker(t, "logs", name+"-agent")
}

// answer is the game's first line of output, from the fake agent's output.
func answer(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if j, ok := strings.CutPrefix(line, "LOG stdout "); ok {
			return j
		}
	}
	return ""
}

// TestRuntimeImage builds the image and checks it (arena plan P2.8 T05). Containers, images and networks are named
// runtime-go-imagetest-*, never arena-*.
func TestRuntimeImage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds images")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("the runtime is linux/amd64 only")
	}
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("Docker is not reachable: %v", err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{root: root, name: "runtime-go-imagetest-" + randomName(), dir: t.TempDir()}
	r.runtimeImg = r.name + ":runtime"
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", r.runtimeImg).Run() })
	docker(t, "build", "-q", "--platform", "linux/amd64", "--build-arg", "GO_VERSION="+goVersion(t, root),
		"--build-arg", "VERSION=test", "-f", filepath.Join(root, "images", "runtime-go", "Dockerfile"), "-t", r.runtimeImg, root)
	r.build(t, map[string]string{"test": ".", "server": "github.com/runonflux/arena-oss/launcher/hostile/cmd/hostile"})
	// The hostile game's image is the runtime with the version where the agent would have copied it.
	r.image(t, "hostile", "FROM "+r.runtimeImg+"\nCOPY --chmod=0755 server /data/.arena/code/"+version+"/server\n")
	r.image(t, "fakeagent", "FROM scratch\nCOPY test /test\n")

	t.Run("sandboxed", func(t *testing.T) { sandboxed(t, r) })
	t.Run("writable-paths", func(t *testing.T) { writablePaths(t, r) })
	t.Run("go-passes-level-1", func(t *testing.T) { passesLevel1(t, r) })
}

// sandboxed: the launcher reports the program running, as the slot's user, Landlock where Docker allows it, and the
// game's output reaches the agent, with its OOM score 1000 (the game, not the launcher, goes first when memory runs
// out), not Docker's log.
func sandboxed(t *testing.T, r *rig) {
	out := r.hostile(t, "whoami")
	var running bool
	for _, line := range strings.Split(out, "\n") {
		if j, ok := strings.CutPrefix(line, "ACTUAL "); ok {
			var a launcherapi.Actual
			if json.Unmarshal([]byte(j), &a) == nil && a.State == launcherapi.StateRunning && a.Version == version {
				running = true
				t.Logf("running: pid %d, Landlock %d", a.PID, a.Landlock)
			}
		}
	}
	if !running {
		t.Errorf("the launcher never reported the game running:\n%s", out)
	}
	var who struct {
		Status   map[string]string `json:"status"`
		OOMScore string            `json:"oomScoreAdj"`
		EUID     int               `json:"euid"`
	}
	_ = json.Unmarshal([]byte(answer(out)), &who)
	if who.OOMScore != "1000" || who.EUID != 210001 || who.Status["NoNewPrivs"] != "1" || who.Status["Seccomp"] != "2" {
		t.Errorf("the game ran as %+v", who)
	}
	if logs := docker(t, "logs", r.name+"-whoami-game"); strings.Contains(logs, "oomScoreAdj") {
		t.Errorf("the game's output reached Docker's log:\n%s", logs)
	}
}

// gameFolders are what the game may write (launcher/README.md): its home, temporary files, logs and crash dumps,
// with what it makes inside them. /tmp is a link to /data/tmp.
var gameFolders = []string{"/data/home", "/data/tmp", "/data/logs", "/data/crash"}

// writablePaths: of every folder in the image and its volume, the game can create a file only in gameFolders: not
// the volume's root, .arena/ with its code, the image's own folders, nor Docker's /dev/shm.
func writablePaths(t *testing.T, r *rig) {
	out := r.hostile(t, "writable")
	var got []string
	if err := json.Unmarshal([]byte(answer(out)), &got); err != nil {
		t.Fatalf("the game's answer: %v\n%s", err, out)
	}
	for _, p := range got {
		inside := false
		for _, f := range gameFolders {
			inside = inside || p == f || strings.HasPrefix(p, f+"/")
		}
		if !inside {
			t.Errorf("the game can write %s", p)
		}
	}
	for _, f := range gameFolders {
		if !slices.Contains(got, f) {
			t.Errorf("the game cannot write %s (it may write %v; it can %v)", f, gameFolders, got)
		}
	}
}

// echoPorts are the echo game's fixed UDP ports (examples/echo-game).
var echoPorts = []int{7001, 7002, 7003, 7004, 7005}

// passesLevel1: the echo game, as a code bundle on the runtime image, passes the conformance suite at level 1 through
// the Docker harness (arena plan P1.2 T02), with the agent's own image in its driver mode serving the bundle to the
// image's launcher (D39) and the echo game's test client joining.
func passesLevel1(t *testing.T, r *rig) {
	r.build(t, map[string]string{"agent": "github.com/runonflux/arena-oss/agent/cmd/agent",
		"echo-game":   "github.com/runonflux/arena-oss/examples/echo-game",
		"echo-client": "github.com/runonflux/arena-oss/examples/echo-game/client"})
	agentImg := r.image(t, "agent", "FROM scratch\nCOPY agent /agent\nENTRYPOINT [\"/agent\"]\n")
	clientImg := r.image(t, "client", "FROM scratch\nCOPY echo-client /echo-client\nUSER 65532:65532\nENTRYPOINT [\"/echo-client\"]\n")
	src := filepath.Join(r.dir, "bundle")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(r.dir, "echo-game"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "server"), b, 0o755); err != nil { //nolint:gosec // the entry is executable
		t.Fatal(err)
	}
	path := filepath.Join(r.dir, "echo-game.arenabundle")
	f, err := os.Create(path) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Write(f, bundle.Manifest{Runtime: "go", RuntimeAPI: 1, Entry: "server",
		Tool: bundle.Tool{Name: "runtime-go-imagetest", Version: "0.0.1"}}, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	o := conformance.Options{Image: r.runtimeImg, AgentImage: agentImg, AgentBinary: "/agent", Bundle: path,
		ClientImage: clientImg, App: "rtgo" + randomName(), Log: testWriter{t},
		PortsWithin: 30 * time.Second, HelloWithin: 10 * time.Second, Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
		ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 10 * time.Second, ExitWithin: 5 * time.Second}
	for _, p := range echoPorts {
		o.Ports = append(o.Ports, conformance.Port{Number: p, Protocol: conformance.UDP})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rep, err := conformance.Run(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.String())
	if !rep.Passed() || rep.Level != 1 {
		t.Errorf("level %d, passed %v; want level 1 with every check passed", rep.Level, rep.Passed())
	}
}

// testWriter sends the suite's steps to the test's log.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}
