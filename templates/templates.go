// Package templates makes the files of a new game, for `arena init` (arena plan P2.10 T26). A template is an example of this
// repository with a main, a README and notes for an AI agent of its own (a folder here): the game is not copied, so it
// cannot fall behind what is tested.
package templates

import (
	"embed"
	"fmt"
	"go/format"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/runonflux/arena-oss/examples"
)

//go:embed web-game
var own embed.FS

// Module is this repository's Go module, which a game requires.
const Module = "github.com/runonflux/arena-oss"

// Template is one kind of game to start from.
type Template struct {
	Name, About string
	parts       []part
	// here are the import paths that become the game's own.
	here []string
}

// part is a folder of files, and where they go in the game's folder.
type part struct {
	from fs.FS
	dir  string
	to   string
	skip string // a folder of it that is left out
}

// All are the templates.
func All() []Template {
	return []Template{{
		Name: "web-game", About: "a small multiplayer game in the browser: a Go server on FluxArena's framework, a page on the Web SDK, a bot and tests",
		parts: []part{
			{from: own, dir: "web-game", to: "."},
			{from: examples.Files, dir: "web-game", to: ".", skip: "web-game/web/sdk"},
			{from: examples.Files, dir: "coins/page/sdk", to: "web/sdk"}, // the whole SDK: the example's page has what it uses
		},
		here: []string{Module + "/examples/web-game", Module + "/templates/web-game"},
	}}
}

// Get is the template of that name.
func Get(name string) (Template, bool) {
	all := All()
	i := slices.IndexFunc(all, func(t Template) bool { return t.Name == name })
	if i < 0 {
		return Template{}, false
	}
	return all[i], true
}

// File is a file of a new game: its path in the game's folder, with slashes, and what is in it.
type File struct {
	Path string
	Data []byte
}

var (
	ourPlans = regexp.MustCompile(` ?\(arena plan [^)]*\)`)
	ourDocs  = regexp.MustCompile(`\bdocs/([a-z-]+\.md)`)
)

const docsURL = "https://github.com/RunOnFlux/arena-oss/blob/main/docs/"

// Files are the template's files for a game called name whose Go module is module, in the order of their paths.
func (t Template) Files(name, module string) ([]File, error) {
	var out []File
	for _, p := range t.parts {
		err := fs.WalkDir(p.from, p.dir, func(at string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && at == p.skip:
				return fs.SkipDir
			case d.IsDir():
				return nil
			}
			b, err := fs.ReadFile(p.from, at)
			if err != nil {
				return err
			}
			to := path.Join(p.to, strings.TrimPrefix(at, p.dir+"/"))
			if to == "gitignore" { // git would read it here, under its own name
				to = ".gitignore"
			}
			if !strings.HasPrefix(to, "web/sdk/") { // the SDK is as it was released
				if b, err = t.fill(to, b, name, module); err != nil {
					return err
				}
			}
			out = append(out, File{to, b})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// fill makes a file the game's own.
func (t Template) fill(to string, b []byte, name, module string) ([]byte, error) {
	s := strings.ReplaceAll(string(b), "\r\n", "\n") // of a checkout on Windows
	for _, p := range t.here {
		s = strings.ReplaceAll(s, p, module)
	}
	s = strings.ReplaceAll(s, "FluxArena sample web game", name)
	if path.Ext(to) != ".md" {
		s = ourDocs.ReplaceAllString(ourPlans.ReplaceAllString(s, ""), docsURL+"$1")
	}
	if path.Ext(to) == ".go" {
		f, err := format.Source([]byte(s)) // the imports' order
		if err != nil {
			return nil, fmt.Errorf("%s: %w", to, err)
		}
		return f, nil
	}
	return []byte(s), nil
}
