package main

// group is a part of the navigation: what a reader does.
type group struct {
	Name  string
	Pages []entry
}

// entry is a page in the navigation: the page's name in the site's addresses, a label shorter than its title, and a word on its
// state. Name is what a text calls it, where that is not its label: the guides name each other by their files (errors.md),
// which are no names on a site.
type entry struct{ Slug, Label, Note, Name string }

// nav is every page of the site, in reading order. A guide of docs/ that is not here fails the build (newSite).
var nav = []group{
	{"Start", []entry{
		{"index", "Overview", "", ""},
		{"ai-agents", "From nothing to a live match", "", ""},
		{"arena-dev", "Play it on your computer", "", ""},
	}},
	{"Build your server", []entry{
		{"framework", "Go framework", "", "The Go framework"},
		{"game-server", "Any language or image", "", "Your game server"},
		{"own-servers", "Servers you run yourself", "", "Matches on your own servers"},
	}},
	{"Connect players", []entry{
		{"web-sdk", "Web SDK", "", "The Web SDK"},
		{"unity", "Unity SDK", "preview", "The Unity SDK"},
		{"player-flow", "The calls, step by step", "", "The player flow"},
		{"transports", "Transports", "", ""},
	}},
	{"Ship and run", []entry{
		{"deploy", "Deploy and release", "", ""},
		{"webhooks", "Webhooks", "", ""},
		{"billing", "Balance and payments", "", ""},
	}},
	{"Reference", []entry{
		{"errors", "Error codes", "", ""},
		{"cli", "arena CLI", "", ""},
		{"contract-agent-api", "Contract: agent API", "", ""},
		{"contract-control-api", "Contract: control API", "", ""},
	}},
}

// nameOf is what a text calls the page a link leads to.
func nameOf(slug string) string {
	for _, g := range nav {
		for _, e := range g.Pages {
			if e.Slug == slug && e.Name != "" {
				return e.Name
			}
			if e.Slug == slug {
				return e.Label
			}
		}
	}
	return slug
}
