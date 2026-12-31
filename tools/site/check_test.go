package main

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// The checks of a built site, over its files: what a reader would run into. The tests run them on the real one, and on
// copies broken on purpose.

type files map[string][]byte

func (f files) names(ext string) []string {
	var out []string
	for name := range f {
		if strings.HasSuffix(name, ext) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// walk calls see for each element of a page.
func walk(b []byte, see func(tag string, attrs map[string]string)) error {
	doc, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return err
	}
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode {
			attrs := map[string]string{}
			for _, a := range n.Attr {
				attrs[a.Key] = a.Val
			}
			see(n.Data, attrs)
		}
	}
	return nil
}

func ids(b []byte) map[string]int {
	found := map[string]int{}
	_ = walk(b, func(_ string, a map[string]string) {
		if id := a["id"]; id != "" {
			found[id]++
		}
	})
	return found
}

var inMarkdown = regexp.MustCompile("`[^`]*`|\\]\\(([^)\\s]+)\\)")

// deadLinks finds what a page points at that the site has not: a page, an anchor, a file, and an anchor that is there twice.
// The page for a wrong address is shown at any depth, so its links start with base; no other page's may.
func deadLinks(f files, base string) (bad []string) {
	anchors := map[string]map[string]int{}
	for _, page := range f.names(".html") {
		anchors[page] = ids(f[page])
		for id, n := range anchors[page] {
			if n > 1 {
				bad = append(bad, fmt.Sprintf("%s: the anchor %s is there %d times", page, id, n))
			}
		}
	}
	lead := func(from, to string) {
		u, err := url.Parse(to)
		if err != nil || u.Scheme != "" || u.Host != "" {
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", from, err))
			}
			return
		}
		file := u.Path
		switch {
		case from == "404.html" && file != "":
			rest, ok := strings.CutPrefix(file, base)
			if !ok {
				bad = append(bad, fmt.Sprintf("%s: %s does not start with %s", from, to, base))
				return
			}
			file = "./" + rest
		case strings.HasPrefix(file, "/"):
			bad = append(bad, fmt.Sprintf("%s: %s starts at the root of its host", from, to))
			return
		}
		switch file {
		case "":
			file = from
		case "./", ".":
			file = "index.html"
		default:
			file = path.Join(path.Dir(from), file)
		}
		if _, ok := f[file]; !ok {
			bad = append(bad, fmt.Sprintf("%s: %s leads to %s, which is not there", from, to, file))
			return
		}
		if u.Fragment == "" {
			return
		}
		if page := strings.TrimSuffix(file, path.Ext(file)) + ".html"; anchors[page][u.Fragment] == 0 {
			bad = append(bad, fmt.Sprintf("%s: %s: %s has no such anchor", from, to, page))
		}
	}
	for _, page := range f.names(".html") {
		if err := walk(f[page], func(_ string, a map[string]string) {
			for _, k := range []string{"href", "src"} {
				if to, ok := a[k]; ok {
					lead(page, to)
				}
			}
			for _, k := range []string{"popovertarget", "aria-controls", "aria-labelledby"} {
				if id := a[k]; id != "" && anchors[page][id] == 0 {
					bad = append(bad, fmt.Sprintf("%s: %s names %s, which is not there", page, k, id))
				}
			}
		}); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", page, err))
		}
	}
	for _, page := range slices.Concat(f.names(".md"), []string{"llms.txt"}) {
		in := false
		for line := range strings.Lines(string(f[page])) {
			if mdFence.MatchString(line) {
				in = !in
			}
			for _, m := range inMarkdown.FindAllStringSubmatch(line, -1) {
				if !in && m[1] != "" {
					lead(page, m[1])
				}
			}
		}
	}
	return bad
}

// notInNav finds pages that another page's navigation does not lead to.
func notInNav(f files) (bad []string) {
	for _, page := range f.names(".html") {
		linked := map[string]bool{}
		doc, err := html.Parse(bytes.NewReader(f[page]))
		if err != nil {
			return []string{err.Error()}
		}
		for n := range doc.Descendants() {
			if n.Type != html.ElementNode || n.Data != "nav" || !slices.Contains(n.Attr, html.Attribute{Key: "id", Val: "nav"}) {
				continue
			}
			for a := range n.Descendants() {
				for _, at := range a.Attr {
					if at.Key == "href" {
						linked[path.Base(strings.TrimSuffix(at.Val, "/")+"/.")] = true
						linked[path.Base(at.Val)] = true
					}
				}
			}
		}
		for _, other := range f.names(".html") {
			if other != "404.html" && other != "index.html" && !linked[other] {
				bad = append(bad, fmt.Sprintf("%s: its navigation has no %s", page, other))
			}
		}
	}
	return bad
}

// withoutMarkdown finds pages that are not served as Markdown too, or that a language model is not told of.
func withoutMarkdown(f files) (bad []string) {
	for _, page := range f.names(".html") {
		if page == "404.html" {
			continue
		}
		md := strings.TrimSuffix(page, ".html") + ".md"
		if !bytes.HasPrefix(f[md], []byte("# ")) {
			bad = append(bad, md+" is not there, or has no title")
			continue
		}
		if !bytes.Contains(f["llms.txt"], []byte("]("+md+")")) {
			bad = append(bad, "llms.txt does not name "+md)
		}
		if !bytes.Contains(f["llms-full.txt"], bytes.TrimSpace(f[md])) {
			bad = append(bad, "llms-full.txt has no "+md)
		}
		told := false
		_ = walk(f[page], func(tag string, a map[string]string) {
			told = told || tag == "link" && a["type"] == "text/markdown" && a["href"] == md
		})
		if !told {
			bad = append(bad, page+" does not say where its Markdown is")
		}
	}
	return bad
}

var elsewhere = regexp.MustCompile(`(?:https?:|wss?:)?//[A-Za-z0-9][A-Za-z0-9.-]*\.[a-z]{2,}`)

// otherHosts finds what would make a browser ask another host: anything but a link to follow.
func otherHosts(f files) (bad []string) {
	for _, page := range f.names(".html") {
		_ = walk(f[page], func(tag string, a map[string]string) {
			for k, v := range a {
				follow := tag == "a" && k == "href" || tag == "meta"
				if !follow && elsewhere.MatchString(v) {
					bad = append(bad, fmt.Sprintf("%s: <%s %s=%q>", page, tag, k, v))
				}
			}
			if tag == "style" || tag == "iframe" || tag == "script" && a["src"] == "" {
				bad = append(bad, fmt.Sprintf("%s: <%s>: what it does is not checked, so leave it out", page, tag))
			}
		})
	}
	for name, b := range f {
		if ext := path.Ext(name); ext == ".css" || ext == ".js" || ext == ".svg" {
			for _, m := range elsewhere.FindAllString(string(b), -1) {
				if m != "http://www.w3.org" { // SVG's own name, which nothing fetches
					bad = append(bad, name+": "+m)
				}
			}
		}
	}
	return bad
}
