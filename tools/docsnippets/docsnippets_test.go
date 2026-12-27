// Package docsnippets checks the guides' examples (arena plan P2.5 T08).
package docsnippets

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const root = "../.."

// block is a fenced block marked to be compiled: ```go compile or ```ts compile.
var block = regexp.MustCompile("(?ms)^```(go|ts) compile\n(.*?)^```$")

// TestDocSnippets compiles every block of docs/ marked "compile" against this tree.
func TestDocSnippets(t *testing.T) {
	pages, err := filepath.Glob(root + "/docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, page := range pages {
		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range block.FindAllStringSubmatch(string(text), -1) {
			found[m[1]]++
			t.Run(fmt.Sprintf("%s-%d-%s", strings.TrimSuffix(filepath.Base(page), ".md"), i+1, m[1]), func(t *testing.T) {
				t.Parallel()
				if m[1] == "go" {
					compileGo(t, m[2])
				} else {
					compileTS(t, m[2])
				}
			})
		}
	}
	if found["go"] == 0 || found["ts"] == 0 {
		t.Errorf("blocks found: %v, want some of each", found)
	}
}

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func compileGo(t *testing.T, text string) {
	dir := t.TempDir()
	run(t, "go", "build", "-o", filepath.Join(dir, "out"), write(t, dir, "main.go", text))
}

// compileTS checks the types against the SDK's source, as a studio's bundler would find it by name.
func compileTS(t *testing.T, text string) {
	tsc := filepath.Join(root, "sdk/web/node_modules/typescript/bin/tsc")
	if _, err := os.Stat(tsc); err != nil {
		t.Skip("sdk/web is not installed (npm ci in it)")
	}
	sdk, err := filepath.Abs(filepath.Join(root, "sdk/web"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write(t, dir, "snippet.ts", text)
	config := write(t, dir, "tsconfig.json", fmt.Sprintf(`{"extends":%q,"compilerOptions":{"noEmit":true,"rootDir":"/","types":[],"paths":{"@fluxarena/sdk":[%q],"@fluxarena/sdk/voice":[%q]}},"include":["snippet.ts"]}`,
		sdk+"/tsconfig.json", sdk+"/src/index.ts", sdk+"/src/voice.ts"))
	run(t, "node", "sdk/web/node_modules/typescript/bin/tsc", "-p", config)
}
