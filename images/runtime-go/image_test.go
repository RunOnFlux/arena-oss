// Package runtimego tests the Go runtime image (arena plan P2.8 T05): its launcher, from the image's entrypoint, takes
// a desired state from an agent over /launcher/v1/ with LAUNCHER_KEY and runs a Go program under the sandbox, as
// Docker runs a container on a Flux node.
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
	"strings"
	"testing"
	"time"

	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// fakeAgentEnv makes this test binary the agent in its own container.
const fakeAgentEnv = "RUNTIME_GO_FAKE_AGENT"

const key = "6c61756e636865722d6b65792d666f722d7468652d696d6167652d746573742e" // 32 bytes in hex

// version stands for the code version's SHA-256: the launcher runs /data/.arena/code/<version>/<entry>, where the
// agent copies it.
const version = "5e7a6b1d2c3f4e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f90"

// TestFakeAgent is the agent's side, run in its container: it serves one desired state (the hostile program's whoami
// at /data/.arena/code/<version>/server), prints every report and log line it receives, and ends once the game's whoami
// line arrives.
func TestFakeAgent(t *testing.T) {
	if os.Getenv(fakeAgentEnv) != "1" {
		t.Skip("runs in the agent's container of TestRuntimeImage")
	}
	done := make(chan struct{})
	b := &fakeBackend{done: done}
	k, _ := hex.DecodeString(key)
	srv := &http.Server{Addr: ":7070", Handler: launcherapi.Handler(func() []byte { return k }, b, time.Second),
		ReadHeaderTimeout: time.Second}
	go func() { _ = srv.ListenAndServe() }()
	select {
	case <-done:
		time.Sleep(500 * time.Millisecond)
	case <-time.After(90 * time.Second):
		t.Error("no whoami from the game")
	}
	_ = srv.Close()
}

type fakeBackend struct {
	done   chan struct{}
	closed bool
}

func (f *fakeBackend) Desired(ctx context.Context, after uint64) (launcherapi.Desired, bool) {
	if after >= 1 {
		<-ctx.Done()
		return launcherapi.Desired{}, false
	}
	return launcherapi.Desired{Generation: 1, Action: launcherapi.ActionRun, UID: 210001, GID: 210001, Version: version,
		Runtime: "go", Entry: "server", Args: []string{"whoami"}, Ports: []int{7001}, GoMemLimit: "64MiB", GoMaxProcs: 1,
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
		if l.Source == launcherapi.SourceStdout && strings.Contains(l.Text, "oomScoreAdj") && !f.closed {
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

// TestRuntimeImage builds the image and runs a Go program in it, given by an agent in another container on its own
// network: the launcher reports it running, as the slot's user, Landlock where Docker allows it, and the game's
// output reaches the agent, with its OOM score 1000 (the game, not the launcher, goes first when memory runs out).
// Containers, images and the network are named runtime-go-imagetest-*, never arena-*.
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
	id := randomName()
	name := "runtime-go-imagetest-" + id
	runtimeImg, gameImg, agentImg := name+":runtime", name+":game", name+":agent"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name+"-game", name+"-agent").Run()
		_ = exec.Command("docker", "network", "rm", name).Run()
		_ = exec.Command("docker", "rmi", "-f", runtimeImg, gameImg, agentImg).Run()
	})
	docker(t, "build", "-q", "--platform", "linux/amd64", "--build-arg", "GO_VERSION="+goVersion(t, root),
		"--build-arg", "VERSION=test", "-f", filepath.Join(root, "images", "runtime-go", "Dockerfile"), "-t", runtimeImg, root)

	dir := t.TempDir()
	env := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	for _, c := range [][]string{
		{"go", "test", "-c", "-o", filepath.Join(dir, "test"), "."},
		{"go", "build", "-o", filepath.Join(dir, "server"), "github.com/runonflux/arena-oss/launcher/hostile/cmd/hostile"},
	} {
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(c, " "), err, out)
		}
	}
	// The game's image is the runtime with the version where the agent would have copied it.
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Dockerfile.game", "FROM "+runtimeImg+"\nCOPY --chmod=0755 server /data/.arena/code/"+version+"/server\n")
	write("Dockerfile.agent", "FROM scratch\nCOPY test /test\n")
	docker(t, "build", "-q", "-f", filepath.Join(dir, "Dockerfile.game"), "-t", gameImg, dir)
	docker(t, "build", "-q", "-f", filepath.Join(dir, "Dockerfile.agent"), "-t", agentImg, dir)
	docker(t, "network", "create", name)
	docker(t, "run", "-d", "--name", name+"-agent", "--network", name, "--network-alias", "agent",
		"-e", fakeAgentEnv+"=1", agentImg, "/test", "-test.run", "^TestFakeAgent$", "-test.v")
	docker(t, "run", "-d", "--name", name+"-game", "--network", name, "--memory", "256m",
		"-e", "AGENT_URL=http://agent:7070", "-e", "LAUNCHER_KEY="+key, "-e", "FLUX_APP_NAME=imagetest", gameImg)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "wait", name+"-agent").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "0" {
		logs, _ := exec.Command("docker", "logs", name+"-game").CombinedOutput()
		t.Fatalf("the agent's side ended %q %v; the launcher said:\n%s", out, err, logs)
	}
	out := docker(t, "logs", name+"-agent")
	var running bool
	var who struct {
		Status   map[string]string `json:"status"`
		OOMScore string            `json:"oomScoreAdj"`
		EUID     int               `json:"euid"`
	}
	for _, line := range strings.Split(out, "\n") {
		if j, ok := strings.CutPrefix(line, "ACTUAL "); ok {
			var a launcherapi.Actual
			if json.Unmarshal([]byte(j), &a) == nil && a.State == launcherapi.StateRunning && a.Version == version {
				running = true
				t.Logf("running: pid %d, Landlock %d", a.PID, a.Landlock)
			}
		}
		if j, ok := strings.CutPrefix(line, "LOG stdout "); ok && strings.Contains(j, "oomScoreAdj") {
			_ = json.Unmarshal([]byte(j), &who)
		}
	}
	if !running {
		t.Errorf("the launcher never reported the game running:\n%s", out)
	}
	if who.OOMScore != "1000" || who.EUID != 210001 || who.Status["NoNewPrivs"] != "1" || who.Status["Seccomp"] != "2" {
		t.Errorf("the game ran as %+v", who)
	}
	// The game's output went to the agent, not to Docker's log, which holds only the launcher's events.
	if logs := docker(t, "logs", name+"-game"); strings.Contains(logs, "oomScoreAdj") {
		t.Errorf("the game's output reached Docker's log:\n%s", logs)
	}
}
