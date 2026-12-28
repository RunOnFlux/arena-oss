// Package rootrun runs a launcher test as root in a container (arena plan P2.8 T04, T35): the sandbox needs root
// to switch users and a kernel filter of its own, and its tests must see a container as a Flux node gives one
// (Docker's defaults, a world-writable volume at /data, F18, F19), never the developer's machine.
//
// A test calls Run first. Outside the container, Run builds the test's package and the hostile program for
// linux/amd64 without cgo, puts them in an image FROM scratch (so nothing else in the image is writable or
// executable), runs that one test in a container as root, prints its output, and returns false: the caller
// returns. Inside, Run returns true and the test's body runs. Docker is reached as the dev container reaches it
// (docker outside of docker): files go into the image by docker build, never by a bind mount. Containers and images
// are named launcher-rootrun-*, never arena-*.
package rootrun

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Inside is set in the container.
const insideEnv = "ARENA_ROOTRUN_INSIDE"

// LauncherKey is the stand-in for LAUNCHER_KEY in the container's environment, which the game must never read
// (TM17).
const LauncherKey = "launcher-key-not-for-the-game"

// Hostile is the hostile program's path in the container, and HostileSetuid a setuid-root copy of it.
const (
	Hostile       = "/hostile"
	HostileSetuid = "/hostile-setuid"
)

// Options are a test's container's own settings.
type Options struct {
	// Docker are more `docker run` options (a memory limit, another user, a dropped capability).
	Docker []string
	// Network is the container's Docker network; "" for none.
	Network string
	// Timeout bounds the test in the container.
	Timeout time.Duration
	// Expect, when set, is matched against the output instead of requiring a pass: for tests whose point is
	// that the container refuses (a run as a user other than root).
	Expect *regexp.Regexp
}

// Inside reports whether this process is the test in its container.
func Inside() bool { return os.Getenv(insideEnv) == "1" }

var (
	buildMu sync.Mutex
	images  = map[string]string{} // package → image
)

// Run runs the calling test in a container, as described in the package comment; pkg is the test's import path.
func Run(t *testing.T, pkg string, o Options) bool {
	t.Helper()
	if Inside() {
		return true
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("the sandbox is linux/amd64 only, this is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("these tests run as root in a container, and Docker is not reachable: %v", err)
	}
	image := build(t, pkg)
	name := "launcher-rootrun-" + random()
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	network := o.Network
	if network == "" {
		network = "none"
	}
	args := []string{"run", "--rm", "--name", name, "--network", network,
		"--tmpfs", "/data:rw,exec,suid,mode=0777,size=128m",
		"--memory", "512m", "--memory-swap", "512m", "--pids-limit", "4096", "--cpus", "2",
		"-e", insideEnv + "=1", "-e", "LAUNCHER_KEY=" + LauncherKey}
	args = append(args, o.Docker...)
	args = append(args, image, "/test", "-test.run", pattern(t.Name()), "-test.v", "-test.count=1",
		"-test.timeout", timeout.String())
	cmd := exec.Command("docker", args...)
	var outb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outb, &outb
	err := cmd.Run()
	output := outb.String()
	t.Logf("in the container %s:\n%s", name, output)
	if o.Expect != nil {
		if !o.Expect.MatchString(output) {
			t.Fatalf("the output does not match %s", o.Expect)
		}
		return false
	}
	if err != nil {
		t.Fatalf("the test failed in its container: %v", err)
	}
	if !strings.Contains(output, "--- PASS: "+t.Name()) {
		t.Fatalf("the test did not run in its container")
	}
	return false
}

// Image builds the image of a test's package, for a test that starts several containers of it.
func Image(t *testing.T, pkg string) string {
	t.Helper()
	return build(t, pkg)
}

// Name is a name for a container, network or volume of these tests.
func Name() string { return "launcher-rootrun-" + random() }

// Docker runs a docker command and returns what it printed.
func Docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Remove is Docker for cleaning up: what is not there any more is no failure of the test.
func Remove(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Logf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// pattern is -test.run's expression for exactly this test.
func pattern(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

func random() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func build(t *testing.T, pkg string) string {
	t.Helper()
	buildMu.Lock()
	defer buildMu.Unlock()
	if img, ok := images[pkg]; ok {
		return img
	}
	dir, err := os.MkdirTemp("", "launcher-rootrun-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	for _, c := range [][]string{
		{"go", "test", "-c", "-o", filepath.Join(dir, "test"), pkg},
		{"go", "build", "-o", filepath.Join(dir, "hostile"), "github.com/runonflux/arena-oss/launcher/hostile/cmd/hostile"},
	} {
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(c, " "), err, out)
		}
	}
	dockerfile := "FROM scratch\nCOPY test /test\nCOPY hostile " + Hostile + "\nCOPY --chmod=4755 hostile " + HostileSetuid + "\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	img := "launcher-rootrun:" + random()
	if out, err := exec.Command("docker", "build", "-q", "-t", img, dir).CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}
	images[pkg] = img
	return img
}

// Main runs the tests and removes the images Run built; call it from TestMain.
func Main(m *testing.M) int {
	code := m.Run()
	buildMu.Lock()
	defer buildMu.Unlock()
	for _, img := range images {
		if out, err := exec.Command("docker", "rmi", "-f", img).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "rootrun: remove %s: %v %s\n", img, err, out)
		}
	}
	return code
}
