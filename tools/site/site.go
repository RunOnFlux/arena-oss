package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/runonflux/arena-oss/docs"
)

//go:embed all:assets home.md page.html
var own embed.FS

// page is a page of the site.
type page struct {
	Slug, Group, Label string
	Title, Summary     string
	// Source is the file it is made from, in the repository; Edit is empty for a page made from code.
	Source, Edit string
	// Markdown is what the site serves beside the page.
	Markdown string
	rendered
}

// site is everything to be written.
type site struct {
	root, base string
	pages      []*page
	files      map[string][]byte
}

// source is a page before its links are resolved: a guide, or what is made from a specification or the CLI.
type source struct {
	slug, file string // file is its path in the repository; links in the text are relative to it
	page       docs.Page
	made       bool
}

func newSite(root, base string) (*site, error) {
	sources, err := readSources(root)
	if err != nil {
		return nil, err
	}
	s := &site{root: root, base: base, files: map[string][]byte{}}
	l := linker{root, map[string]string{}}
	for _, src := range sources {
		if !src.made {
			l.pages[src.file] = src.slug
		}
	}
	for _, g := range nav {
		for _, e := range g.Pages {
			src, ok := sources[e.Slug]
			if !ok {
				return nil, fmt.Errorf("the navigation (tools/site/nav.go) names %s, and there is no such page", e.Slug)
			}
			delete(sources, e.Slug)
			p := &page{Slug: e.Slug, Group: g.Name, Label: e.Label, Title: src.page.Title, Summary: strings.ReplaceAll(src.page.Summary, "`", ""), Source: repoURL + "blob/main/" + src.file}
			if !src.made {
				p.Edit = repoURL + "edit/main/" + src.file
			}
			if p.rendered, err = render(l, src.file, src.page.Text, map[string]string{"errors": "code", "cli": "flag"}[e.Slug]); err != nil {
				return nil, err
			}
			if p.Markdown, err = l.markdown(src.file, src.page.Text); err != nil {
				return nil, err
			}
			s.pages = append(s.pages, p)
		}
	}
	for slug := range sources {
		return nil, fmt.Errorf("%s is in no group of the navigation: add it to tools/site/nav.go", slug)
	}
	return s, s.build()
}

// readSources are the site's pages by their slugs: the guides, the home page, and the reference.
func readSources(root string) (map[string]source, error) {
	sources := map[string]source{}
	for _, g := range docs.Pages() {
		slug := strings.TrimSuffix(g.File, ".md")
		sources[slug] = source{slug: slug, file: "docs/" + g.File, page: g}
	}
	home, err := own.ReadFile("home.md")
	if err != nil {
		return nil, err
	}
	text, err := include(sources, string(home))
	if err != nil {
		return nil, err
	}
	sources["index"] = source{slug: "index", file: homeFile, page: docs.NewPage("home.md", text)}
	for _, spec := range specs {
		text, err := reference(root, spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", spec.file, err)
		}
		sources[spec.slug] = source{slug: spec.slug, file: spec.file, page: docs.NewPage(spec.file, text), made: true}
	}
	if text, err = cliReference(root); err != nil {
		return nil, fmt.Errorf("the arena CLI: %w", err)
	}
	sources["cli"] = source{slug: "cli", file: "cli/main.go", page: docs.NewPage("cli", text), made: true}
	return sources, nil
}

const homeFile = "tools/site/home.md"

var anInclude = regexp.MustCompile(`(?m)^<!-- the sample (\d+) of (\S+\.md)#(\S+) -->$`)

// include puts samples of the guides into the home page, so that no command is written twice: a line
// <!-- the sample 1 of ../../docs/x.md#a-heading --> becomes the first fenced block under that heading.
func include(guides map[string]source, text string) (string, error) {
	var bad error
	text = anInclude.ReplaceAllStringFunc(text, func(line string) string {
		m := anInclude.FindStringSubmatch(line)
		n, _ := strconv.Atoi(m[1])
		file := path.Join(path.Dir(homeFile), m[2])
		block := sample(guides[strings.TrimSuffix(path.Base(file), ".md")].page.Text, m[3], n)
		if block == "" {
			bad = fmt.Errorf("%s: %s has no sample %d under #%s", homeFile, file, n, m[3])
		}
		return block
	})
	return text, bad
}

// sample is the n-th fenced block between the heading with this anchor and the next one.
func sample(text, anchor string, n int) string {
	ids := slugs{}
	var block []string
	in, here := false, false
	for line := range strings.Lines(text) {
		switch {
		case mdFence.MatchString(line) && !in:
			in, block = true, []string{line}
		case mdFence.MatchString(line):
			if in = false; here {
				if n--; n == 0 {
					return strings.TrimSpace(strings.Join(append(block, line), ""))
				}
			}
		case in:
			block = append(block, line)
		case strings.HasPrefix(line, "#"):
			here = ids.of(strings.ReplaceAll(strings.TrimSpace(strings.TrimLeft(line, "#")), "`", "")) == anchor
		}
	}
	return ""
}

// view is what page.html shows.
type view struct {
	*page
	Nav        []group
	Body       template.HTML
	Contents   []heading
	Prev, Next *page
	// Root is what stands before each address: nothing, or the site's base on the page for a wrong address, which a host
	// shows at any depth.
	Root     string
	Version  string // of the assets: a changed file has another address
	Repo     string
	NotFound bool
}

var aPart = regexp.MustCompile(`<h2 id="([^"]+)">`)

func (s *site) build() error {
	version, err := s.assets()
	if err != nil {
		return err
	}
	tmpl, err := template.New("page.html").Funcs(template.FuncMap{
		"href": func(root, slug string) string {
			if slug == "index" {
				if root == "" {
					return "./"
				}
				return root
			}
			return root + slug + ".html"
		},
	}).ParseFS(own, "page.html")
	if err != nil {
		return err
	}
	show := func(name string, v view) error {
		var b bytes.Buffer
		v.Nav, v.Version, v.Repo = nav, version, repoURL
		if err := tmpl.Execute(&b, v); err != nil {
			return err
		}
		s.files[name] = b.Bytes()
		return nil
	}
	for i, p := range s.pages {
		body := p.html
		if p.Slug == "index" { // each part of the home page has a layout of its own
			body = aPart.ReplaceAllString(`<section class="home-lead">`+body+"</section>", `</section><section class="home-part" aria-labelledby="$1"><h2 id="$1">`)
		}
		v := view{page: p, Body: template.HTML(body)} //nolint:gosec // made by render, which escapes
		for _, h := range p.headings {
			if h.Level == 2 || h.Level == 3 {
				v.Contents = append(v.Contents, h)
			}
		}
		if i > 0 {
			v.Prev = s.pages[i-1]
		}
		if i+1 < len(s.pages) {
			v.Next = s.pages[i+1]
		}
		if err := show(p.Slug+".html", v); err != nil {
			return err
		}
		s.files[p.Slug+".md"] = []byte(p.Markdown)
	}
	lost := &page{Slug: "404", Title: "There is no page here", Summary: "The address is wrong, or the page has moved."}
	if err := show("404.html", view{page: lost, Root: s.base, NotFound: true}); err != nil {
		return err
	}
	s.llms()
	return s.search()
}

// assets takes the site's own files over, and answers a version made of their content.
func (s *site) assets() (string, error) {
	sum := sha256.New()
	err := fs.WalkDir(own, "assets", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := own.ReadFile(name)
		if err != nil {
			return err
		}
		_, _ = sum.Write(b)
		s.files[name] = b
		return nil
	})
	return fmt.Sprintf("%x", sum.Sum(nil))[:10], err
}

// llms writes the two files for a language model (llmstxt.org), as tools/gendocs does for the repository, with the site's
// own addresses, relative to theirs, and the reference.
func (s *site) llms() {
	var list, full strings.Builder
	list.WriteString(docs.About + "Addresses are relative to this file's. llms-full.txt holds all the pages in one file.\n")
	full.WriteString(docs.About + "Every page of the docs, one after the other. A link in one is relative to this file's address.\n")
	group := ""
	for _, p := range s.pages {
		if p.Group != group {
			group = p.Group
			fmt.Fprintf(&list, "\n## %s\n\n", group)
		}
		fmt.Fprintf(&list, "- [%s](%s.md): %s\n", p.Title, p.Slug, p.Summary)
		fmt.Fprintf(&full, "\n<!-- %s.md -->\n\n%s\n", p.Slug, strings.TrimSpace(p.Markdown))
	}
	s.files["llms.txt"], s.files["llms-full.txt"] = []byte(list.String()), []byte(full.String())
}

// index is what the search reads: the pages, and their sections with the number of their page.
type index struct {
	Pages    [][3]string `json:"pages"`    // slug, title, group
	Sections [][]any     `json:"sections"` // page, anchor, heading, text
}

func (s *site) search() error {
	var x index
	for i, p := range s.pages {
		x.Pages = append(x.Pages, [3]string{p.Slug, p.Title, p.Group})
		for _, sec := range p.sections {
			x.Sections = append(x.Sections, []any{i, sec.ID, sec.Heading, sec.Text})
		}
	}
	b, err := json.Marshal(x)
	s.files["search.json"] = b
	return err
}

// marker is written into the folder a build makes, so that the next one deletes no folder it did not make.
const marker = ".arena-docs-site"

func (s *site) write(out string) error {
	if entries, err := os.ReadDir(out); err == nil && len(entries) > 0 {
		if _, err := os.Stat(filepath.Join(out, marker)); err != nil {
			return fmt.Errorf("%s has files, and this program did not write them: name another folder", out)
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	s.files[marker] = nil
	for name, b := range s.files {
		file := filepath.Join(out, filepath.FromSlash(path.Clean(name)))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil { //nolint:gosec // public pages
			return err
		}
		if err := os.WriteFile(file, b, 0o644); err != nil { //nolint:gosec // public pages
			return err
		}
	}
	return nil
}
