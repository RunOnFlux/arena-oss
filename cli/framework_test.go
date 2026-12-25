package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/framework/slot"
)

// TestFramework (arena plan P2.11 T09): arena build finds the framework by the server's imports, and arena deploy sends
// it and says what the build got.
func TestFramework(t *testing.T) {
	want := "go/" + slot.Version
	code, out, errOut := build(t, "../examples/coins", "-o", filepath.Join(t.TempDir(), "coins.arenabundle"))
	if code != 0 || !strings.Contains(out, "on FluxArena's framework, "+want) || !strings.Contains(out, "--framework "+want) {
		t.Errorf("coins: exit %d: %s%s", code, out, errOut)
	}
	plain := module(t, map[string]string{"main.go": mainGo})
	if _, out, _ := build(t, plain, "-o", filepath.Join(t.TempDir(), "x.arenabundle")); strings.Contains(out, "framework") {
		t.Errorf("a server on none: %s", out)
	}

	// A framework before 0.8.0 names no version in its source: its module's counts.
	old := module(t, map[string]string{"main.go": "package main\n\nimport _ \"github.com/runonflux/arena-oss/framework/slot\"\n\nfunc main() {}\n",
		"vendor/github.com/runonflux/arena-oss/framework/slot/slot.go": "package slot\n",
		"vendor/modules.txt": "# github.com/runonflux/arena-oss v0.7.0\n## explicit\ngithub.com/runonflux/arena-oss/framework/slot\n"})
	mod, _ := os.ReadFile(filepath.Join(old, "go.mod"))
	if err := os.WriteFile(filepath.Join(old, "go.mod"), append(mod, "\nrequire github.com/runonflux/arena-oss v0.7.0\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := frameworkOf(t.Context(), old); err != nil || got != "go/0.7.0" {
		t.Errorf("an older framework: %q %v", got, err)
	}

	// A git checkout on Windows has CR LF.
	crlf := filepath.Join(old, "vendor/github.com/runonflux/arena-oss/framework/slot/version.go")
	if err := os.WriteFile(crlf, []byte("package slot\r\n\r\nconst Version = \"0.9.9\"\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := frameworkOf(t.Context(), old); err != nil || got != "go/0.9.9" {
		t.Errorf("a framework with CR LF: %q %v", got, err)
	}

	bundle, _ := testBundle(t, 1<<10)
	for name, c := range map[string]struct {
		args []string
		want any
	}{
		"folder":       {[]string{"--upload", "../examples/coins"}, want},
		"plain folder": {[]string{"--upload", plain}, nil},
		"told":         {[]string{"--upload", bundle, "--framework", "go/0.8.1"}, "go/0.8.1"},
		"bundle":       {[]string{"--upload", bundle}, nil},
		"none":         {[]string{"--upload", "../examples/coins", "--framework", "none"}, nil},
	} {
		s := newStandIn(t)
		code, out, errOut := deployCmd(t, s, append(c.args, "--project", "prj_A")...)
		sent, _ := s.added["settings"].(map[string]any)
		if code != 0 || sent["framework"] != c.want {
			got, _ := json.Marshal(s.added)
			t.Errorf("%s: exit %d, sent %s\n%s", name, code, got, errOut)
		}
		if !strings.Contains(out, "matches  5 per server, on 5 ports") {
			t.Errorf("%s: what it got is not said: %s", name, out)
		}
	}
}
