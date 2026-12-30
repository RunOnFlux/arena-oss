package docscheck

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// ours is this repository on GitHub, as pages that are read outside it link to it.
var ours = regexp.MustCompile(`^https://github\.com/RunOnFlux/arena-oss/(?:blob|tree)/main/`)

// Links finds the links of a page that lead nowhere: a file or a heading that is not there. Addresses of other sites are
// not fetched, so that a check needs no network and does not fail for theirs.
func (r *Repo) Links(p Page) []Problem {
	var bad []Problem
	_, links := p.inline()
	for _, l := range links {
		if why := r.dead(p, l.text); why != "" {
			bad = append(bad, Problem{p.Path, l.line, fmt.Sprintf("the link %s: %s", l.text, why)})
		}
	}
	return bad
}

func (r *Repo) dead(p Page, to string) string {
	file, anchor, _ := strings.Cut(to, "#")
	switch {
	case ours.MatchString(file):
		file = ours.ReplaceAllString(file, "")
	case strings.Contains(file, "://"), strings.HasPrefix(file, "mailto:"):
		return ""
	case strings.HasPrefix(file, "/"):
		return "it starts at the site's root, and no page has one"
	case file == "":
		file = p.Path
	default:
		file = path.Join(path.Dir(p.Path), file)
	}
	file = path.Clean(file)
	if file != p.Path && !r.files[file] {
		return "there is no " + file
	}
	if anchor == "" || !strings.HasSuffix(file, ".md") {
		return "" // a line of code moves: #L12 is not held
	}
	if file == p.Path {
		_, _, own := p.parse()
		if own[anchor] {
			return ""
		}
		return "this page has no such heading"
	}
	if r.anchors[file] == nil {
		b, err := os.ReadFile(filepath.Join(r.root, file)) //nolint:gosec // a page of this repository
		if err != nil {
			return err.Error()
		}
		_, _, r.anchors[file] = Page{file, string(b)}.parse()
	}
	if !r.anchors[file][anchor] {
		return file + " has no such heading"
	}
	return ""
}
