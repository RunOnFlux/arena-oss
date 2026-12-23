package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/conformance"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// TestPassesConformance is arena plan P2.G T14's done-when: the web game, as an image, passes the conformance suite
// at level 1 on its ports, 7001 to 7005 for TCP and UDP, with its test client (client/) joining by each transport:
// WebTransport and TLS on TCP (T16), both pinning the slot certificate the mock agent wrote to the game's volume, and
// WebSocket. The images are built here, FROM scratch, running as a non-root user with the binary as the ENTRYPOINT and
// no CMD, as images/webgame does; the suite's times are scaled down. Over WebSocket the build asks for five matches per
// server, so the suite gives five at once (item 12; arena plan P2.11 T11); once is enough. The page subtest runs the same image as the page.
func TestPassesConformance(t *testing.T) {
	images := buildImages(t)
	for _, transport := range []string{"webtransport", "ws", "tcp-tls"} {
		t.Run(transport, func(t *testing.T) {
			ports, matches := []conformance.Port{{Number: 7001, Protocol: conformance.Both}}, 1
			if transport == "ws" {
				matches = 5
				for n := 7002; n <= 7005; n++ {
					ports = append(ports, conformance.Port{Number: n, Protocol: conformance.Both})
				}
			}
			o := conformance.Options{
				Image: images["game"], AgentImage: images["agent"], ClientImage: images["client"],
				Ports: ports, Matches: matches,
				ClientEnv:   []string{"WEBGAME_TRANSPORT=" + transport},
				PortsWithin: 20 * time.Second, HelloWithin: 5 * time.Second, Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
				ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 10 * time.Second, ExitWithin: 5 * time.Second, // room for the test clients' start (item 4)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			r, err := conformance.Run(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			t.Log("\n" + r.String())
			if !r.Passed() || r.Level != 1 {
				t.Errorf("level %d, passed %v; want level 1 with every check passed", r.Level, r.Passed())
			}
		})
	}

	// The same image serves the page when given -page and its flags as arguments only, as a page's stack runs it: the
	// binary is the ENTRYPOINT and the image has no CMD to conflict with them.
	t.Run("page", func(t *testing.T) { servesPage(t, images["game"], images["agent"]) })
}

// servesPage runs image with the page's arguments and checks that it serves the page on TCP 8080 on every address,
// with the API and queue it was given, and keeps running. Without the arguments it would be the game server, which
// exits at once outside a slot (no AGENT_URL).
func servesPage(t *testing.T, image, agentImage string) {
	t.Helper()
	name := fmt.Sprintf("webgame-page-%d-%d", os.Getpid(), time.Now().UnixNano())
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := docker("run", "-d", "--name", name, image,
		"-page", ":8080", "-api", ":18091", "-client-key", "ck_test", "-queue", "default", "-regions", "eu,na"); err != nil {
		t.Fatalf("docker run: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = docker("rm", "-f", name) })

	listening := false
	for until := time.Now().Add(20 * time.Second); !listening && time.Now().Before(until); time.Sleep(500 * time.Millisecond) {
		out, err := docker("run", "--rm", "--network", "container:"+name, "--entrypoint", "/mockagent", agentImage, "listening")
		var socks []mockagent.Socket
		if err != nil || json.Unmarshal([]byte(out), &socks) != nil {
			continue
		}
		for _, k := range socks {
			listening = listening || (k.Proto == conformance.TCP && k.Port == 8080 && k.Wildcard())
		}
	}
	if !listening {
		logs, _ := docker("logs", name)
		t.Fatalf("the page is not listening on TCP 8080; logs: %s", logs)
	}
	if running, _ := docker("inspect", "-f", "{{.State.Running}}", name); running != "true" {
		t.Errorf("the page container is not running: %s", running)
	}
	logs, _ := docker("logs", name)
	for _, want := range []string{"serving the page", "api=:18091", "queue=default"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q: %s", want, logs)
		}
	}
}

// buildImages builds the web game, its client and the mock agent for Linux into images FROM scratch.
func buildImages(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	images := map[string]string{"game": "arena-oss-test/web-game:dev", "client": "arena-oss-test/web-game-client:dev", "agent": "arena-oss-test/mockagent:web-game"}
	sources := map[string]string{"game": ".", "client": "./client", "agent": "../../contract/testkit/cmd/mockagent"}
	binaries := map[string]string{"game": "web-game", "client": "web-game-client", "agent": "mockagent"} // the suite runs /mockagent
	users := map[string]string{"game": "USER 65532:65532\n", "client": "USER 65532:65532\n"}
	for name, src := range sources {
		build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, name, binaries[name]), src)
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v: %s", src, err, out)
		}
		bin := binaries[name]
		df := "FROM scratch\nCOPY " + bin + " /" + bin + "\n" + users[name] + "ENTRYPOINT [\"/" + bin + "\"]\n"
		if err := os.WriteFile(filepath.Join(dir, name, "Dockerfile"), []byte(df), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("docker", "build", "-q", "-t", images[name], filepath.Join(dir, name)).CombinedOutput(); err != nil {
			t.Fatalf("docker build %s: %v: %s", images[name], err, out)
		}
	}
	return images
}
