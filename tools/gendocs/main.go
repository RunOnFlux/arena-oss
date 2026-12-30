// Command gendocs writes llms.txt and llms-full.txt, the guides for a language model (llmstxt.org), from the guides
// themselves (arena plan P2.10 T23): the first lists each page with its title and first sentence, the second holds them
// all. Addresses are this repository's own, from its root. `make gen` runs it, and `make gen-check` fails when a page
// changed and these did not.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/runonflux/arena-oss/docs"
)

func main() {
	if err := run("."); err != nil {
		fmt.Fprintln(os.Stderr, "gendocs:", err)
		os.Exit(1)
	}
}

// run writes the two files in the repository's root.
func run(root string) error {
	for name, text := range generate(docs.Pages()) {
		if err := os.WriteFile(root+"/"+name, []byte(text), 0o644); err != nil { //nolint:gosec // public pages
			return err
		}
	}
	return nil
}

const head = `# FluxArena

> Dedicated game servers and a game backend for multiplayer games: FluxArena gives each match a server, and has matchmaking, lobbies, saves, leaderboards, chat and voice. This repository is its open-source half: the Go server framework, the SDKs, the arena CLI and the examples.

`

func generate(pages []docs.Page) map[string]string {
	var list, full strings.Builder
	list.WriteString(head + "Addresses are files of the repository https://github.com/RunOnFlux/arena-oss, from its root. llms-full.txt holds all the guides in one file.\n\n## Guides\n\n")
	full.WriteString(head + "The guides of docs/, one after the other. A link in one is relative to docs/.\n")
	for _, p := range pages {
		fmt.Fprintf(&list, "- [%s](docs/%s): %s\n", p.Title, p.File, p.Summary)
		fmt.Fprintf(&full, "\n<!-- docs/%s -->\n\n%s\n", p.File, strings.TrimSpace(p.Text))
	}
	return map[string]string{"llms.txt": list.String(), "llms-full.txt": full.String()}
}
