// Package docscheck holds the guides to the code (arena plan P2.10 T22): every link leads somewhere, every name exists,
// and every sample is one that builds. Its tests run in `make test`, on every page of this repository.
package docscheck

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/runonflux/arena-oss/docs"
)

// Repo is what a page may name.
type Repo struct {
	root string
	// files are the repository's files and folders, by path from its root; bases their last parts.
	files, bases map[string]bool
	// words are the words of its source, and quoted what stands in it as a string.
	words, quoted map[string]bool
	// commands are the arena CLI's, with their flags; true: the flag takes a value.
	commands map[string]map[string]bool
	targets  map[string]bool // make's
	// outside are the names that are not this repository's: FluxArena's own side's, and other programs' (docs/outside.txt).
	outside map[string]string
	codes   map[string]bool // errors.md's
	routes  []route
	anchors map[string]map[string]bool // a page's headings, as they are asked for
}

type route struct{ method, path string }

var (
	word     = regexp.MustCompile(`[A-Za-z0-9_]+`)
	aString  = regexp.MustCompile("[\"'`]([A-Za-z0-9_./-]+)[\"'`]")
	target   = regexp.MustCompile(`(?m)^([a-z0-9-]+):`)
	aRoute   = regexp.MustCompile(`"(GET|POST|PUT|PATCH|DELETE) (/v1/[^"]*)"`)
	specPath = regexp.MustCompile(`^  (/\S+):\s*$`)
	specVerb = regexp.MustCompile(`^    (get|post|put|patch|delete):`)
	aFlag    = regexp.MustCompile(`(?m)^  -([a-z][a-z-]*)( \S+)?$`)
)

// arenaCommands are asked for their flags. The CLI itself refuses one that is not there.
var arenaCommands = []string{"build", "check", "contract test", "deploy", "dev", "init", "release"}

// Open reads the repository at root, with the arena CLI built from it.
func Open(root, arena string) (*Repo, error) {
	r := &Repo{root: root, files: map[string]bool{".": true}, bases: map[string]bool{}, words: map[string]bool{}, quoted: map[string]bool{},
		commands: map[string]map[string]bool{}, targets: map[string]bool{}, outside: docs.Outside(), codes: docs.ErrorCodes(), anchors: map[string]map[string]bool{}}
	out, err := exec.Command("git", "-C", root, "ls-files", "-co", "--exclude-standard").Output() //nolint:gosec // this repository
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	for f := range strings.Lines(string(out)) {
		f = strings.TrimSpace(f)
		b, err := os.ReadFile(filepath.Join(root, f)) //nolint:gosec // this repository
		if err != nil {
			continue // deleted, and not committed yet
		}
		for p := f; p != "."; p = path.Dir(p) {
			r.files[p], r.bases[path.Base(p)] = true, true
		}
		if isSource(f) {
			r.read(f, string(b))
		}
	}
	for _, c := range arenaCommands {
		flags := map[string]bool{}
		for _, args := range [][]string{{"-h"}, {"--web", "x", "-h"}} { // deploy has two sets
			if len(args) > 1 && c != "deploy" {
				continue
			}
			said, _ := exec.Command(arena, append(strings.Fields(c), args...)...).CombinedOutput() //nolint:gosec // built from this repository; -h may exit 2
			for _, m := range aFlag.FindAllStringSubmatch(string(said), -1) {
				flags[m[1]] = m[2] != ""
			}
		}
		if len(flags) == 0 {
			return nil, fmt.Errorf("arena %s -h names no flag", c)
		}
		r.commands[c] = flags
	}
	return r, nil
}

// isSource leaves out what is no evidence that a name exists: the pages themselves, what only lists names, and locked
// versions of others' code.
func isSource(f string) bool {
	return !strings.HasSuffix(f, ".md") && !strings.HasSuffix(f, "package-lock.json") && !strings.HasSuffix(f, "packages.lock.json") &&
		!strings.HasPrefix(f, "tools/docscheck/") && !strings.HasPrefix(f, "tools/site/") && !strings.HasPrefix(f, "docs/") && !strings.HasPrefix(f, "llms")
}

func (r *Repo) read(f, text string) {
	for _, w := range word.FindAllString(text, -1) {
		r.words[w] = true
	}
	for _, m := range aString.FindAllStringSubmatch(text, -1) {
		r.quoted[m[1]] = true
	}
	switch {
	case f == "Makefile":
		for _, m := range target.FindAllStringSubmatch(text, -1) {
			r.targets[m[1]] = true
		}
	case strings.HasPrefix(f, "dev/platform/"):
		for _, m := range aRoute.FindAllStringSubmatch(text, -1) {
			r.routes = append(r.routes, route{m[1], m[2]})
		}
	case strings.HasPrefix(f, "contract/openapi/") && f != "contract/openapi/vacuum.yaml":
		at := ""
		for s := bufio.NewScanner(strings.NewReader(text)); s.Scan(); {
			if m := specPath.FindStringSubmatch(s.Text()); m != nil {
				at = "/v1" + m[1] // the specs' servers end in /v1
			} else if m := specVerb.FindStringSubmatch(s.Text()); m != nil && at != "" {
				r.routes = append(r.routes, route{strings.ToUpper(m[1]), at})
			}
		}
	}
}

// Pages are the repository's pages, by path from its root. The changelog names what once was, and CLAUDE.md the private
// repository beside this one: only their links are held.
func (r *Repo) Pages() (pages, linksOnly []string) {
	for f := range r.files {
		if !strings.HasSuffix(f, ".md") && f != "llms.txt" || strings.HasPrefix(f, "tools/docscheck/") {
			continue
		}
		if f == "CHANGELOG.md" || f == "CLAUDE.md" || f == "llms.txt" || strings.HasSuffix(f, "LICENSE.md") {
			linksOnly = append(linksOnly, f)
		} else {
			pages = append(pages, f)
		}
	}
	slices.Sort(pages)
	slices.Sort(linksOnly)
	return pages, linksOnly
}

// known says whether a name is in the source, on errors.md, or on FluxArena's side.
func (r *Repo) known(name string) bool {
	return r.words[name] || r.codes[name] || r.outside[name] != ""
}

// serves says whether the API has a path: arena dev's stand-in, the contract's, or FluxArena's own. An empty method is any.
func (r *Repo) serves(method, p string) bool {
	p, _, _ = strings.Cut(p, "?")
	if strings.HasPrefix(r.outside[p], "path") {
		return true
	}
	got := strings.Split(strings.Trim(p, "/"), "/")
	return slices.ContainsFunc(r.routes, func(x route) bool {
		want := strings.Split(strings.Trim(x.path, "/"), "/")
		if method != "" && method != x.method || len(want) != len(got) {
			return false
		}
		for i := range want {
			if want[i] != got[i] && !strings.HasPrefix(want[i], "{") {
				return false
			}
		}
		return true
	})
}
