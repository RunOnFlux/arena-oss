package docs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPages (arena plan P2.10 T23): every guide is in the program as it is on disk, with a title and what it is about.
func TestPages(t *testing.T) {
	onDisk, err := filepath.Glob("*.md")
	if err != nil {
		t.Fatal(err)
	}
	pages := Pages()
	if len(pages) != len(onDisk) || pages[0].File != "ai-agents.md" || pages[len(pages)-1].File != "errors.md" {
		t.Errorf("%d pages of %d, from %s to %s", len(pages), len(onDisk), pages[0].File, pages[len(pages)-1].File)
	}
	for _, p := range pages {
		b, err := os.ReadFile(p.File)
		if err != nil || string(b) != p.Text {
			t.Errorf("%s is not the file: %v", p.File, err)
		}
		if p.Title == "" || !strings.HasSuffix(p.Summary, ".") || strings.Contains(p.Summary, "](") || len(p.Summary) > 300 {
			t.Errorf("%s: title %q, summary %q", p.File, p.Title, p.Summary)
		}
	}
	p := NewPage("x.md", "# The `x`\r\n\r\n> A note.\r\n\r\n```sh\r\nx\r\n```\r\n\r\n**Runs** v1.2 of\r\n[it](y.md). More.\r\n\r\nLast.\r\n")
	if p.Title != "The x" || p.Summary != "Runs v1.2 of it." {
		t.Errorf("%+v", p)
	}
}
