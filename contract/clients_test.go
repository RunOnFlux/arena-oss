package contract_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// TestClientsBelowPath (arena plan P2.8 container lending D6, T32): on a server shared with another game AGENT_URL ends in a path.
// The TypeScript and the C# client go below it with every call (Go's framework: framework/slot, TestPathInAgentURL).
func TestClientsBelowPath(t *testing.T) {
	const path = "/t/0123456789abcdef"
	start := func(t *testing.T) (*mockagent.Agent, string, func() []string) {
		t.Helper()
		a, err := mockagent.New(mockagent.Config{HeartbeatMs: 100})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var astray []string
		below := http.StripPrefix(path, a.Handler())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, path+"/v1/") {
				mu.Lock()
				astray = append(astray, r.Method+" "+r.URL.Path)
				mu.Unlock()
			}
			below.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		return a, srv.URL + path, func() []string { mu.Lock(); defer mu.Unlock(); return astray }
	}
	needs := func(t *testing.T, tool string) {
		t.Helper()
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	check := func(t *testing.T, a *mockagent.Agent, astray func() []string) {
		t.Helper()
		o := a.Observed()
		if len(o.Hellos) == 0 || len(o.Readies) == 0 || len(o.Heartbeats) == 0 || len(astray()) != 0 {
			t.Errorf("%d hellos, %d readies, %d heartbeats; calls elsewhere: %v", len(o.Hellos), len(o.Readies), len(o.Heartbeats), astray())
		}
	}

	t.Run("typescript", func(t *testing.T) {
		needs(t, "node")
		a, url, astray := start(t)
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS("ts/src")); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"package.json", "package-lock.json"} {
			b, err := os.ReadFile(filepath.Join("ts", f))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		const game = `import { createAgentClient } from "./index.ts";
const agent = createAgentClient(process.env.AGENT_URL!);
const ok = (r: { response: Response }) => { if (!r.response.ok) throw new Error(r.response.url + " " + r.response.status); };
ok(await agent.POST("/hello", { body: { contract: "1.4", level: 1 } }));
ok(await agent.POST("/ready", { body: {} }));
ok(await agent.POST("/heartbeat", { body: { matches: [] } }));
ok(await agent.GET("/allocation", { params: { query: { wait: 0 } } }));
`
		if err := os.WriteFile(filepath.Join(dir, "game.ts"), []byte(game), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, c := range [][]string{{"npm", "ci", "--omit=dev", "--no-audit", "--no-fund", "--silent"}, {"node", "game.ts"}} {
			cmd := exec.CommandContext(t.Context(), c[0], c[1:]...) //nolint:gosec // the two above
			cmd.Dir, cmd.Env = dir, append(os.Environ(), "AGENT_URL="+url)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", c, err, out)
			}
		}
		check(t, a, astray)
	})

	t.Run("csharp", func(t *testing.T) {
		needs(t, "dotnet")
		a, url, astray := start(t)
		out := t.TempDir()
		env := append(os.Environ(), "DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1", "AGENT_URL="+url, "ARENA_PORTS=0")
		build := exec.CommandContext(t.Context(), "dotnet", "build", "../examples/dotnet-server", "-c", "Release", "-v", "quiet", "--disable-build-servers", "-o", out)
		build.Env = env
		if b, err := build.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
		game := exec.CommandContext(t.Context(), "dotnet", filepath.Join(out, "server.dll"))
		game.Env = env
		var log strings.Builder
		game.Stdout, game.Stderr = &log, &log
		if err := game.Start(); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if o := a.Observed(); len(o.Readies) > 0 && len(o.Heartbeats) > 0 {
				break
			}
		}
		_ = game.Process.Kill()
		_ = game.Wait()
		check(t, a, astray)
		if t.Failed() {
			t.Log(log.String())
		}
	})
}
