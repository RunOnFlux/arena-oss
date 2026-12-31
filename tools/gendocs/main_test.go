package main

import (
	"os"
	"testing"

	"github.com/runonflux/arena-oss/docs"
)

// TestGenDocs: the files in the repository are those of today's pages; `make gen` writes them.
func TestGenDocs(t *testing.T) {
	for name, want := range generate(docs.Pages()) {
		if got, err := os.ReadFile("../../" + name); err != nil || string(got) != want {
			t.Errorf("%s is not what the guides say today: run make gen (%v)", name, err)
		}
	}
	got := generate([]docs.Page{{File: "x.md", Title: "X", Summary: "It is.", Text: "# X\n\nIt is.\n"}})
	if want := docs.About + "Addresses are files of the repository https://github.com/RunOnFlux/arena-oss, from its root. llms-full.txt holds all the guides in one file.\n\n## Guides\n\n- [X](docs/x.md): It is.\n"; got["llms.txt"] != want {
		t.Errorf("llms.txt: %s", got["llms.txt"])
	}
	if want := docs.About + "The guides of docs/, one after the other. A link in one is relative to docs/.\n\n<!-- docs/x.md -->\n\n# X\n\nIt is.\n"; got["llms-full.txt"] != want {
		t.Errorf("llms-full.txt: %s", got["llms-full.txt"])
	}
}
