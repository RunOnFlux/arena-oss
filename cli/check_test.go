package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/contract/conformance"
	"github.com/runonflux/arena-oss/images"
)

// fakeDocker puts a docker command on PATH, alone but for the shell, that runs body and keeps its arguments in the file
// answered.
func fakeDocker(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil { //nolint:gosec // it is run
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return calls
}

// TestCheck (arena plan P2.10 T33): arena check gives the suite this release's images and the settings a build would get,
// and says what it lacks.
func TestCheck(t *testing.T) {
	t.Setenv("ARENA_IMAGES", "")
	path, _ := testBundle(t, 1<<10)
	var got conformance.Options
	report := &conformance.Report{Level: 1}
	was, wasRelease := runSuite, release
	t.Cleanup(func() { runSuite, release = was, wasRelease })
	runSuite = func(_ context.Context, o conformance.Options) (*conformance.Report, error) {
		got = o
		return report, nil
	}
	release = func() string { return "" }
	check := func(args ...string) (int, string) {
		got = conformance.Options{}
		var out, errOut bytes.Buffer
		code := run(context.Background(), append([]string{"check"}, args...), &out, &errOut)
		return code, errOut.String()
	}
	const linux = "[ \"$1\" = version ] && echo linux; exit 0"

	t.Run("defaults", func(t *testing.T) {
		fakeDocker(t, linux)
		code, said := check(path)
		if code != 0 || got.Image != "arena:runtime-go-"+images.RuntimeGo() || got.AgentImage != "arena:agent-"+images.Agent() ||
			got.AgentBinary != "/agent" || got.Bundle != path || got.Matches != 1 || fmt.Sprint(got.Ports) != "[7001/udp]" {
			t.Errorf("exit %d, %+v: %s", code, got, said)
		}
		code, said = check("--framework", "go/0.9.1", path, "--images", "registry.example/arena")
		if code != 0 || got.Image != "registry.example/arena:runtime-go-"+images.RuntimeGo() || got.Matches != 5 ||
			fmt.Sprint(got.Ports) != "[7001/both 7002/both 7003/both 7004/both 7005/both]" {
			t.Errorf("on the framework: exit %d, %+v: %s", code, got, said)
		}
		if code, _ = check(path, "--ports", "7001/both:game,7002/udp:query", "--ports-per-match", "2", "--framework", "go/0.9.1"); code != 0 || got.Matches != 1 || len(got.Ports) != 2 {
			t.Errorf("ports given: exit %d, %+v", code, got)
		}
		for _, bad := range [][]string{{path, path}, {path, "--matches", "2", "--ports", "7001"}, {path, "--ports-per-match", "0"}} {
			if code, _ = check(bad...); code != 2 {
				t.Errorf("%v: exit %d", bad, code)
			}
		}
	})

	t.Run("no-docker", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if code, said := check(path); code != 2 || !strings.Contains(said, "Install Docker") || got.Bundle != "" {
			t.Errorf("none: exit %d: %s", code, said)
		}
		fakeDocker(t, "echo 'Cannot connect to the Docker daemon' >&2; exit 1")
		if code, said := check(path); code != 2 || !strings.Contains(said, "start it") || !strings.Contains(said, "Cannot connect") {
			t.Errorf("stopped: exit %d: %s", code, said)
		}
	})

	// An image of this machine that is missing is built from the release's source, never pulled.
	t.Run("missing-image", func(t *testing.T) {
		calls := fakeDocker(t, "case $1 in version) echo linux;; image) exit 1;; esac")
		if code, said := check(path); code != 2 || !strings.Contains(said, "make image-runtime-go") {
			t.Errorf("no release: exit %d: %s", code, said)
		}
		release = func() string { return "v9.9.9" }
		if code, said := check(path); code != 0 {
			t.Errorf("a release: exit %d: %s", code, said)
		}
		b, _ := os.ReadFile(calls)
		if s := string(b); strings.Count(s, "arena-oss.git#v9.9.9") != 2 || strings.Contains(s, "GO_VERSION= ") || strings.Contains(s, "pull") {
			t.Errorf("docker was called with\n%s", s)
		}
	})

	// Without a test client no player joins: that alone fails nothing.
	t.Run("seat", func(t *testing.T) {
		fakeDocker(t, linux)
		report = &conformance.Report{Checks: []conformance.Check{{Item: 4, Status: conformance.NotRun}}}
		if code, said := check(path); code != 0 || !strings.Contains(said, "--client-image") {
			t.Errorf("no client: exit %d: %s", code, said)
		}
		if code, _ := check(path, "--client-image", "c:1"); code != 1 {
			t.Errorf("a client that never joined: exit %d", code)
		}
		report.Checks = append(report.Checks, conformance.Check{Item: 8, Status: conformance.Fail})
		if code, _ := check(path); code != 1 {
			t.Errorf("a failed check: exit %d", code)
		}
	})
}
