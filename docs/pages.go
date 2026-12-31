package docs

import (
	"embed"
	"path"
	"regexp"
	"slices"
	"strings"
)

//go:embed *.md
var files embed.FS

// Page is one guide: its file in docs/, its title, the first sentence of what it says, and its Markdown.
type Page struct{ File, Title, Summary, Text string }

// order is the guides' as a new studio reads them. One that is not here comes last.
var order = []string{"ai-agents.md", "arena-dev.md", "framework.md", "web-sdk.md", "player-flow.md", "game-server.md", "own-servers.md", "webhooks.md", "transports.md",
	"deploy.md", "unity.md", "billing.md", "errors.md"}

// Pages are the guides, whole. llms.txt is made from them, and FluxArena's MCP server serves them as resources.
func Pages() []Page {
	entries, err := files.ReadDir(".")
	if err != nil {
		panic(err) // they are in the program
	}
	pages := make([]Page, 0, len(entries))
	for _, e := range entries {
		b, err := files.ReadFile(path.Clean(e.Name()))
		if err != nil {
			panic(err)
		}
		pages = append(pages, newPage(e.Name(), string(b)))
	}
	at := func(p Page) int {
		if i := slices.Index(order, p.File); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(pages, func(a, b Page) int { return at(a) - at(b) })
	return pages
}

var (
	aLink    = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	sentence = regexp.MustCompile("^(.*?[.!?])\\s+[\\p{Lu}`\\[*]")
)

// newPage reads a page's title, its first heading, and its summary, the first sentence of its first paragraph: no quote,
// list, table or sample.
func newPage(file, text string) Page {
	p := Page{File: file, Text: text}
	for part := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		part = strings.TrimSpace(part)
		if title, ok := strings.CutPrefix(part, "# "); ok && p.Title == "" {
			p.Title = strings.ReplaceAll(title, "`", "")
			continue
		}
		if part == "" || strings.ContainsAny(part[:1], "#>|-<") || strings.HasPrefix(part, "```") {
			continue
		}
		part = strings.ReplaceAll(aLink.ReplaceAllString(strings.Join(strings.Fields(part), " "), "$1"), "**", "")
		if m := sentence.FindStringSubmatch(part + " A"); m != nil {
			part = m[1]
		}
		p.Summary = part
		break
	}
	return p
}
