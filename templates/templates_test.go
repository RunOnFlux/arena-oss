package templates

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/examples"
)

// TestFiles (arena plan P2.10 T26): a template's files name the new game and nothing of this repository's own, and the page
// has the whole Web SDK, byte for byte.
func TestFiles(t *testing.T) {
	for _, tpl := range All() {
		files, err := tpl.Files("duel", "example.com/duel")
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, f := range files {
			paths = append(paths, f.Path)
			if sdk, ok := strings.CutPrefix(f.Path, "web/sdk/"); ok {
				if b, err := examples.Files.ReadFile("coins/page/sdk/" + sdk); err != nil || string(b) != string(f.Data) {
					t.Errorf("%s is not the SDK's: %v", f.Path, err)
				}
				continue
			}
			for _, ours := range []string{"arena plan", "arena-oss/examples", "arena-oss/templates", "](../", "sample web game"} {
				if strings.Contains(string(f.Data), ours) {
					t.Errorf("%s: %s still says %q", tpl.Name, f.Path, ours)
				}
			}
			if strings.Contains(f.Path, `\`) || path.Clean(f.Path) != f.Path {
				t.Errorf("path %q", f.Path)
			}
		}
		for _, want := range []string{".gitignore", "AGENTS.md", "CLAUDE.md", "README.md", "main.go", "queue.json", "web/index.html", "web/sdk/index.js"} {
			if !slices.Contains(paths, want) {
				t.Errorf("%s has no %s", tpl.Name, want)
			}
		}
		if len(slices.Compact(slices.Clone(paths))) != len(paths) {
			t.Errorf("a path comes twice: %v", paths)
		}
	}
}
