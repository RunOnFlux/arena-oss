//go:build linux

package sandbox_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/runonflux/arena-oss/launcher/internal/rootrun"
)

// noLandlockProfile is a Docker call filter that allows every call but Landlock's, refused with EPERM as Docker's
// own filter refuses a call it does not know: a node whose Docker or kernel has no Landlock (arena plan P2.8 D27).
const noLandlockProfile = `{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"names":["landlock_create_ruleset",` +
	`"landlock_add_rule","landlock_restrict_self"],"action":"SCMP_ACT_ERRNO","errnoRet":1}]}`

// TestSandboxNoLandlock: on a node without Landlock the game still runs, with every other part of the sandbox in
// force (its user, no new privileges, our call filter, its limits, the OOM score), and the launcher reports
// Landlock 0, which the agent announces (CodeState.landlock).
func TestSandboxNoLandlock(t *testing.T) {
	var opts rootrun.Options
	if !rootrun.Inside() {
		p := filepath.Join(t.TempDir(), "seccomp.json")
		if err := os.WriteFile(p, []byte(noLandlockProfile), 0o600); err != nil {
			t.Fatal(err)
		}
		opts.Docker = []string{"--security-opt", "seccomp=" + p}
	}
	if !rootrun.Run(t, pkg, opts) {
		return
	}
	g := start(t, code(t), "whoami")
	var w who
	g.read(t, &w)
	g.wait(t)
	if g.rep.Landlock != 0 {
		t.Fatalf("Landlock %d under a filter that refuses it", g.rep.Landlock)
	}
	if w.Status["NoNewPrivs"] != "1" || w.Status["Seccomp"] != "2" || w.Status["CapEff"] != "0000000000000000" ||
		w.OOMScore != "1000" || w.NProc != limits.Processes || w.EUID != uid {
		t.Errorf("without Landlock the rest of the sandbox is not in force: %+v", w)
	}
}
