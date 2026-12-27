// Package runtime tests the fleet's runtime image (arena plan P2.8 container lending T10, T12, T15): it runs Go bundles as
// images/runtime-go does (that image's own tests, kept while servers use it, are the model of these), and native Linux
// servers on the image's C library, and it holds nothing a game could use to climb: no shell, no setuid file.
package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/conformance"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/native"
	"github.com/runonflux/arena-oss/tools"
)

// fakeAgentEnv makes this test binary the agent in its own container; its value is the desired state's run.
const fakeAgentEnv = "RUNTIME_FAKE_AGENT"

const key = "6c61756e636865722d6b65792d666f722d7468652d696d6167652d746573742e" // 32 bytes in hex

// version stands for the code version's SHA-256: the launcher runs /data/.arena/code/<version>/<entry>, where the
// agent copies it.
const version = "5e7a6b1d2c3f4e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f90"

// codeDir is where a version's files are in the game's container.
const codeDir = "/data/.arena/code/" + version

// program is what the fake agent has the launcher run.
type program struct {
	Runtime string   `json:"runtime"`
	Entry   string   `json:"entry"`
	Args    []string `json:"args"`
}

// TestFakeAgent is the agent's side, run in its container: it serves one desired state, prints every report and log line it
// receives, and ends once the game's answer arrives, its first line of output that is JSON.
func TestFakeAgent(t *testing.T) {
	var p program
	if os.Getenv(fakeAgentEnv) == "" {
		t.Skip("runs in the agent's container of TestRuntimeImage")
	}
	if err := json.Unmarshal([]byte(os.Getenv(fakeAgentEnv)), &p); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	b := &fakeBackend{done: done, program: p}
	k, _ := hex.DecodeString(key)
	srv := &http.Server{Addr: ":7070", Handler: launcherapi.Handler(func() []byte { return k }, b, time.Second),
		ReadHeaderTimeout: time.Second}
	go func() { _ = srv.ListenAndServe() }()
	select {
	case <-done:
		time.Sleep(500 * time.Millisecond)
	case <-time.After(90 * time.Second):
		t.Errorf("no answer from %+v", p)
	}
	_ = srv.Close()
}

type fakeBackend struct {
	done    chan struct{}
	program program
	closed  bool
}

func (f *fakeBackend) Desired(ctx context.Context, after uint64) (launcherapi.Desired, bool) {
	if after >= 1 {
		<-ctx.Done()
		return launcherapi.Desired{}, false
	}
	return launcherapi.Desired{Generation: 1, Action: launcherapi.ActionRun, UID: 210001, GID: 210001, Version: version,
		Runtime: f.program.Runtime, Entry: f.program.Entry, Args: f.program.Args, Ports: []int{7001, 7002},
		AgentURL: "http://agent:7070", AppName: "imagetest", GoMemLimit: "64MiB", GoMaxProcs: 1,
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
		if isAnswer(l.Source+" "+l.Text) && !f.closed {
			f.closed = true
			close(f.done)
		}
	}
}

// isAnswer: a game's answer is a JSON object or list on its standard output.
func isAnswer(line string) bool {
	return strings.HasPrefix(line, launcherapi.SourceStdout+" {") || strings.HasPrefix(line, launcherapi.SourceStdout+" [")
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

// play runs p in the image img, given by the fake agent in another container on their own network, and returns the fake
// agent's output: the launcher's reports (ACTUAL) and the game's lines (LOG). The game runs on in the container it names
// until the test ends.
func (r *rig) play(t *testing.T, img string, p program) (output, game string) {
	t.Helper()
	name := r.name + "-" + randomName()
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name+"-game", name+"-agent").Run()
		_ = exec.Command("docker", "network", "rm", name).Run()
	})
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	docker(t, "network", "create", name)
	docker(t, "run", "-d", "--name", name+"-agent", "--network", name, "--network-alias", "agent",
		"-e", fakeAgentEnv+"="+string(b), r.name+":fakeagent", "/test", "-test.run", "^TestFakeAgent$", "-test.v")
	docker(t, "run", "-d", "--name", name+"-game", "--network", name, "--memory", "512m",
		"-e", "AGENT_URL=http://agent:7070", "-e", "LAUNCHER_KEY="+key, "-e", "FLUX_APP_NAME=imagetest", img)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "wait", name+"-agent").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "0" {
		logs, _ := exec.Command("docker", "logs", name+"-game").CombinedOutput()
		agent, _ := exec.Command("docker", "logs", name+"-agent").CombinedOutput()
		t.Fatalf("the agent's side ended %q %v:\n%s\nthe launcher said:\n%s", out, err, agent, logs)
	}
	return docker(t, "logs", name+"-agent"), name + "-game"
}

// hostile runs the hostile program in mode.
func (r *rig) hostile(t *testing.T, mode string) (output, game string) {
	t.Helper()
	return r.play(t, r.name+":hostile", program{Runtime: "go", Entry: "server", Args: []string{mode}})
}

// answer is the game's answer, from the fake agent's output.
func answer(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if j, ok := strings.CutPrefix(line, "LOG "); ok && isAnswer(j) {
			return strings.TrimPrefix(j, launcherapi.SourceStdout+" ")
		}
	}
	return ""
}

// newRig builds the image and what plays in it. Containers, images and networks are named runtime-imagetest-*, never
// arena-*.
func newRig(t *testing.T) *rig {
	t.Helper()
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
	r := &rig{root: root, name: "runtime-imagetest-" + randomName(), dir: t.TempDir()}
	r.runtimeImg = r.name + ":runtime"
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", r.runtimeImg).Run() })
	docker(t, "build", "-q", "--platform", "linux/amd64", "--build-arg", "GO_VERSION="+tools.GoVersion(),
		"--build-arg", "VERSION=test", "-f", filepath.Join(root, "images", "runtime", "Dockerfile"), "-t", r.runtimeImg, root)
	r.build(t, map[string]string{"test": ".", "hostile": "github.com/runonflux/arena-oss/launcher/hostile/cmd/hostile"})
	r.image(t, "fakeagent", "FROM scratch\nCOPY test /test\n")
	return r
}

// TestRuntimeImage builds the image and checks it.
func TestRuntimeImage(t *testing.T) {
	r := newRig(t)
	// The hostile game's image is the runtime with the version where the agent would have copied it.
	r.image(t, "hostile", "FROM "+r.runtimeImg+"\nCOPY --chmod=0755 hostile "+codeDir+"/server\n")

	t.Run("libraries", func(t *testing.T) { libraries(t, r) })
	t.Run("no-shell-no-setuid", func(t *testing.T) { noShell(t, r) })
	t.Run("sandboxed", func(t *testing.T) { sandboxed(t, r) })
	t.Run("writable-paths", func(t *testing.T) { writablePaths(t, r) })
	t.Run("go-passes-level-1", func(t *testing.T) { goPassesLevel1(t, r) })
	t.Run("native-c-runs", func(t *testing.T) { nativeCRuns(t, r) })
	t.Run("dotnet-passes-level-1", func(t *testing.T) { dotnetPassesLevel1(t, r) })
}

// files reads every file of the image.
func (r *rig) files(t *testing.T, each func(h *tar.Header, body io.Reader)) {
	t.Helper()
	id := docker(t, "create", r.runtimeImg)
	defer func() { _ = exec.Command("docker", "rm", "-f", id).Run() }()
	cmd := exec.Command("docker", "export", id)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		each(h, tr)
	}
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// libDir is where Debian keeps its libraries.
const libDir = "usr/lib/x86_64-linux-gnu/"

// libraries: launcher/native, which arena build and the launcher check a server against, says what the image has: the same
// libraries, and the newest version each of them defines.
func libraries(t *testing.T, r *rig) {
	var got []string
	newest := map[string]string{}
	loader := ""
	r.files(t, func(h *tar.Header, body io.Reader) {
		if h.Name == "usr"+native.Loader {
			loader = path.Join(path.Dir(h.Name), h.Linkname)
		}
		name, ok := strings.CutPrefix(h.Name, libDir)
		if !ok || name == "" {
			return
		}
		got = append(got, name)
		b, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		f, err := elf.NewFile(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defs, err := f.DynamicVersions()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, d := range defs {
			set, v, _ := strings.Cut(d.Name, "_")
			if _, ok := native.Versions[set]; ok && v != "PRIVATE" && v != "TUNABLES" && !strings.HasPrefix(v, "ABI_") && older(newest[set], v) {
				newest[set] = v
			}
		}
	})
	slices.Sort(got)
	if !slices.Equal(got, native.Libraries) {
		t.Errorf("the image has %v; native.Libraries says %v", got, native.Libraries)
	}
	if !maps.Equal(newest, native.Versions) {
		t.Errorf("the image's libraries define %v; native.Versions says %v", newest, native.Versions)
	}
	if loader != libDir+path.Base(native.Loader) {
		t.Errorf("%s leads to %q", native.Loader, loader)
	}
}

// older compares dotted numbers.
func older(a, b string) bool {
	return slices.Compare(numbers(a), numbers(b)) < 0
}

func numbers(v string) []int {
	var out []int
	for n := range strings.SplitSeq(v, ".") {
		i, _ := strconv.Atoi(n)
		out = append(out, i)
	}
	return out
}

// noShell: the only programs in the image are the launcher and the C library's files, and no file gives another user's
// rights or a capability to who runs it.
func noShell(t *testing.T, r *rig) {
	programs := 0
	r.files(t, func(h *tar.Header, _ io.Reader) {
		if h.Mode&0o6000 != 0 && h.Typeflag != tar.TypeDir {
			t.Errorf("%s is setuid or setgid (%o)", h.Name, h.Mode)
		}
		if h.PAXRecords["SCHILY.xattr.security.capability"] != "" {
			t.Errorf("%s has a capability", h.Name)
		}
		if h.Typeflag != tar.TypeReg || h.Mode&0o111 == 0 || h.Size == 0 { // Docker adds its own, empty
			return
		}
		programs++
		if h.Name != "launcher" && !strings.HasPrefix(h.Name, libDir) {
			t.Errorf("%s can be executed", h.Name)
		}
	})
	if programs != len(native.Libraries)+1 {
		t.Errorf("%d programs and libraries, want the launcher and %d", programs, len(native.Libraries))
	}
}

// sandboxed: the launcher reports the program running, as the slot's user, Landlock where Docker allows it, and the
// game's output reaches the agent, with its OOM score 1000 (the game, not the launcher, goes first when memory runs
// out), not Docker's log.
func sandboxed(t *testing.T, r *rig) {
	out, game := r.hostile(t, "whoami")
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
	if logs := docker(t, "logs", game); strings.Contains(logs, "oomScoreAdj") {
		t.Errorf("the game's output reached Docker's log:\n%s", logs)
	}
}

// gameFolders are what the game may write (launcher/README.md): its home, temporary files, logs and crash dumps,
// with what it makes inside them. /tmp is a link to /data/tmp.
var gameFolders = []string{"/data/home", "/data/tmp", "/data/logs", "/data/crash"}

// writablePaths: of every folder in the image and its volume, the game can create a file only in gameFolders: not
// the volume's root, .arena/ with its code, the image's own folders, nor Docker's /dev/shm.
func writablePaths(t *testing.T, r *rig) {
	out, _ := r.hostile(t, "writable")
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

// goPassesLevel1: the echo game, as a Go bundle, passes the conformance suite at level 1 on the image.
func goPassesLevel1(t *testing.T, r *rig) {
	r.build(t, map[string]string{"echo-game": "github.com/runonflux/arena-oss/examples/echo-game"})
	src := t.TempDir()
	r.copy(t, "echo-game", filepath.Join(src, "server"))
	r.passesLevel1(t, r.runtimeImg, r.bundle(t, bundle.RuntimeGo, src), nil)
}

// dotnetPassesLevel1: so does the C# server of examples/dotnet-server, as a native bundle with its .NET beside it.
func dotnetPassesLevel1(t *testing.T, r *rig) {
	r.passesLevel1(t, r.runtimeImg, r.bundle(t, bundle.RuntimeNative, r.dotnet(t)), nil)
}

// nativeCRuns: a server in C runs under the launcher on the image's C library, with a library of its own beside it, and
// finds what the image promises: names resolved, time zones, CA certificates, its folders and its ports.
func nativeCRuns(t *testing.T, r *rig) {
	src := r.c(t)
	r.image(t, "native-c", "FROM "+r.runtimeImg+"\nCOPY --chmod=0755 "+r.within(t, src)+" "+codeDir+"\n")
	out, _ := r.play(t, r.name+":native-c", program{Runtime: bundle.RuntimeNative, Entry: "server"})
	var got struct {
		Glibc                                                           string
		Beside, Threads, Ports, Resolved, Connected, Zone, Saved, Roots int
	}
	if err := json.Unmarshal([]byte(answer(out)), &got); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got.Glibc != native.Versions["GLIBC"] || got.Beside != 42 || got.Threads != 8 || got.Ports != 4 || got.Resolved != 1 ||
		got.Connected != 1 || got.Zone != 7200 || got.Saved != 1 || got.Roots < 50 {
		t.Errorf("%+v", got)
	}
}

func (r *rig) copy(t *testing.T, name, to string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o755); err != nil { //nolint:gosec // a server is executable
		t.Fatal(err)
	}
}

// within puts a folder in the rig's, where docker build can copy it from, and returns its name there.
func (r *rig) within(t *testing.T, src string) string {
	t.Helper()
	name := "code-" + randomName()
	if err := os.CopyFS(filepath.Join(r.dir, name), os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	return name
}

// bundle packs a folder whose server is `server`, once launcher/native finds nothing wrong with a native one.
func (r *rig) bundle(t *testing.T, rt, src string) string {
	t.Helper()
	if rt == bundle.RuntimeNative {
		if err := native.Check(os.DirFS(src), "server"); err != nil {
			t.Fatal(err)
		}
	}
	name := filepath.Join(r.dir, randomName()+bundle.Extension)
	f, err := os.Create(name) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	m, err := bundle.Write(f, bundle.Manifest{Runtime: rt, RuntimeAPI: 1, Entry: "server",
		Tool: bundle.Tool{Name: "runtime-imagetest", Version: "0.0.1"}}, os.DirFS(src))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(name); err == nil {
		t.Logf("the bundle: %d bytes, %d unpacked", fi.Size(), m.UnpackedBytes)
	}
	return name
}

// echoPorts are the ports of the echo game and of the servers that speak its protocol.
var echoPorts = []int{7001, 7002, 7003, 7004, 7005}

// passesLevel1 runs the conformance suite at level 1 on a bundle, through the Docker harness (arena plan P1.2 T02), with
// the agent's own image in its driver mode serving the bundle to the image's launcher (D39) and the echo game's test client
// joining. before, when set, sees the game's container before it is removed.
func (r *rig) passesLevel1(t *testing.T, img, bundlePath string, before func(game string)) {
	t.Helper()
	r.build(t, map[string]string{"agent": "github.com/runonflux/arena-oss/agent/cmd/agent",
		"echo-client": "github.com/runonflux/arena-oss/examples/echo-game/client"})
	agentImg := r.image(t, "agent", "FROM scratch\nCOPY agent /agent\nENTRYPOINT [\"/agent\"]\n")
	clientImg := r.image(t, "client", "FROM scratch\nCOPY echo-client /echo-client\nUSER 65532:65532\nENTRYPOINT [\"/echo-client\"]\n")
	o := conformance.Options{Image: img, AgentImage: agentImg, AgentBinary: "/agent", Bundle: bundlePath,
		ClientImage: clientImg, App: "rt" + randomName(), Log: testWriter{t},
		PortsWithin: 30 * time.Second, HelloWithin: 10 * time.Second, Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
		ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 10 * time.Second, ExitWithin: 5 * time.Second}
	for _, p := range echoPorts {
		o.Ports = append(o.Ports, conformance.Port{Number: p, Protocol: conformance.UDP})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rep, err := conformance.RunWith(ctx, &watched{before: func() {
		if before != nil {
			before("fluxgame_" + o.App)
		}
	}}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.String())
	if !rep.Passed() || rep.Level != 1 {
		t.Errorf("level %d, passed %v; want level 1 with every check passed", rep.Level, rep.Passed())
	}
}

// watched is the Docker harness, with a look at the game before its container is removed.
type watched struct {
	conformance.Docker
	before func()
}

func (w *watched) Close() { w.before(); w.Docker.Close() }

// testWriter sends the suite's steps to the test's log.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}
