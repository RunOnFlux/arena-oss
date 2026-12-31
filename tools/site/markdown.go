package main

import (
	"bytes"
	"fmt"
	"html"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	ghtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// repoURL is where a link to a file of the repository leads.
const repoURL = "https://github.com/RunOnFlux/arena-oss/"

// heading is a heading of a page, for "On this page".
type heading struct {
	Level    int
	ID, Text string
}

// section is what search finds: a heading with the text under it, or a row of the error codes.
type section struct {
	ID, Heading, Text string
}

// rendered is a page's Markdown as HTML, and what the page around it needs.
type rendered struct {
	html     string
	headings []heading
	sections []section
}

// linker turns a link of a page, relative to the page's file in the repository, into one of the site.
type linker struct {
	root string
	// pages are the site's pages by the path of their source, such as docs/web-sdk.md.
	pages map[string]string
}

// to resolves a link of the page at from. ext is the form of the page it leads to: .html, or .md for a page served as
// Markdown.
func (l linker) to(from, link, ext string) (string, error) {
	if strings.Contains(link, "://") || strings.HasPrefix(link, "mailto:") || strings.HasPrefix(link, "#") {
		return link, nil
	}
	file, anchor, found := strings.Cut(link, "#")
	if found {
		anchor = "#" + anchor
	}
	file = path.Join(path.Dir(from), file)
	if slug, ok := l.pages[file]; ok {
		if slug == "index" && ext == ".html" {
			return "./" + anchor, nil
		}
		return slug + ext + anchor, nil
	}
	info, err := os.Stat(filepath.Join(l.root, file))
	if err != nil {
		return "", fmt.Errorf("%s links to %s, which is not there", from, link)
	}
	kind := "blob/main/"
	if info.IsDir() {
		kind = "tree/main/"
	}
	return repoURL + kind + file + anchor, nil
}

var (
	mdFence = regexp.MustCompile("^\\s*```")
	mdLink  = regexp.MustCompile("`[^`]*`|\\]\\(([^)\\s]+)\\)")
)

// markdown is a page's text with its links made to work where the site serves it.
func (l linker) markdown(from, src string) (string, error) {
	var bad error
	in := false
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		if mdFence.MatchString(line) {
			in = !in
			continue
		}
		if in {
			continue
		}
		lines[i] = mdLink.ReplaceAllStringFunc(line, func(m string) string {
			link, ok := strings.CutPrefix(m, "](")
			if !ok {
				return m // code
			}
			to, err := l.to(from, strings.TrimSuffix(link, ")"), ".md")
			if err != nil {
				bad = err
			}
			return "](" + to + ")"
		})
	}
	return strings.Join(lines, "\n"), bad
}

// slugs gives headings the anchors GitHub gives them, so a link works on both.
type slugs map[string]int

func (s slugs) of(title string) string {
	id := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || r == '_' || r == '-':
			return unicode.ToLower(r)
		case r == ' ':
			return '-'
		}
		return -1
	}, title)
	n := s[id]
	s[id]++
	if n > 0 {
		return fmt.Sprintf("%s-%d", id, n)
	}
	return id
}

// render makes a page's HTML. With rows, such as "code", each row of a table whose first cell is code has an address of its own,
// such as code-expired, and search finds it by itself: the error codes, and the CLI's flags.
func render(l linker, from, src, rows string) (rendered, error) {
	md := goldmark.New(
		goldmark.WithExtensions(extension.Table, extension.Strikethrough),
		goldmark.WithParserOptions(parser.WithAttribute()),
		goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(&nodes{}, 100))),
	)
	b := []byte(strings.ReplaceAll(src, "\r\n", "\n"))
	doc := md.Parser().Parse(text.NewReader(b))
	var out rendered
	ids := slugs{}
	bad := links(l, from, doc, b)
	at := -1 // the section being read
	err := ast.Walk(doc, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Heading:
			title := plain(n, b)
			id := ids.of(title)
			n.SetAttributeString("id", []byte(id))
			out.headings = append(out.headings, heading{n.Level, id, title})
			if n.Level == 1 {
				id = ""
			}
			out.sections = append(out.sections, section{ID: id, Heading: title})
			at = len(out.sections) - 1
			return ast.WalkContinue, nil
		case *ast.RawHTML, *ast.HTMLBlock:
			bad = fmt.Errorf("%s has HTML, or a < that belongs into code: %s", from, plain(n.Parent(), b))
		case *east.TableRow:
			if id, title := codeRow(n, b); rows != "" && id != "" {
				if rows == "flag" { // the same flag may be another command's too
					id, _, _ = strings.Cut(strings.TrimLeft(id, "-"), " ")
					title = out.headings[len(out.headings)-1].Text + " " + title
				}
				id = rows + "-" + ids.of(id)
				n.SetAttributeString("id", []byte(id))
				cells := []string{}
				for c := n.FirstChild().NextSibling(); c != nil; c = c.NextSibling() {
					cells = append(cells, plain(c, b))
				}
				out.sections = append(out.sections, section{ID: id, Heading: title, Text: strings.Join(cells, " — ")})
			}
		}
		if at >= 0 && n.Type() == ast.TypeBlock {
			switch n.Kind() {
			case ast.KindParagraph, ast.KindTextBlock, ast.KindFencedCodeBlock, ast.KindCodeBlock, east.KindTableCell:
				if t := plain(n, b); t != "" && attr(n.Parent(), "id") == "" { // a row with an address is found by itself
					out.sections[at].Text = strings.TrimSpace(out.sections[at].Text + " " + t)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	if err == nil {
		err = bad
	}
	if err != nil {
		return out, err
	}
	choices(doc, b)
	var h bytes.Buffer
	if err := md.Renderer().Render(&h, b, doc); err != nil {
		return out, err
	}
	out.html = h.String()
	return out, nil
}

// links leads a page's links to the site's pages, and names those that a text calls by their file.
func links(l linker, from string, doc ast.Node, src []byte) (bad error) {
	_ = ast.Walk(doc, func(node ast.Node, enter bool) (ast.WalkStatus, error) {
		n, ok := node.(*ast.Link)
		if !enter || !ok {
			return ast.WalkContinue, nil
		}
		to, err := l.to(from, string(n.Destination), ".html")
		if err != nil {
			bad = err
		}
		n.Destination = []byte(to)
		if slug, ok := strings.CutSuffix(plain(n, src), ".md"); ok && strings.HasPrefix(to, slug+".html") {
			n.RemoveChildren(n)
			n.AppendChild(n, ast.NewString([]byte(nameOf(slug))))
		}
		return ast.WalkSkipChildren, nil
	})
	return bad
}

// codeRow is the first code in the first cell of a row that holds nothing but codes, and the whole cell.
func codeRow(row ast.Node, src []byte) (id, title string) {
	cell := row.FirstChild()
	for n := cell.FirstChild(); n != nil; n = n.NextSibling() {
		switch {
		case n.Kind() == ast.KindCodeSpan && id == "":
			id = plain(n, src)
		case n.Kind() == ast.KindCodeSpan, n.Kind() == ast.KindText && strings.Trim(string(n.(*ast.Text).Segment.Value(src)), ", ") == "":
		default:
			return "", ""
		}
	}
	return id, plain(cell, src)
}

// plain is a node's text without its marks.
func plain(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Text:
			b.Write(n.Value(src))
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(n.Value)
		case *ast.AutoLink:
			b.Write(n.Label(src))
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			b.Write(n.Lines().Value(src))
		}
		return ast.WalkContinue, nil
	})
	return strings.Join(strings.Fields(html.UnescapeString(strings.ReplaceAll(b.String(), `\|`, "|"))), " ")
}

// choice wraps a sample for one system together with the line that names it.
type choice struct {
	ast.BaseBlock
	system string // unix or windows; empty for the pair around them
}

var kindChoice = ast.NewNodeKind("Choice")

func (*choice) Kind() ast.NodeKind              { return kindChoice }
func (c *choice) Dump(source []byte, level int) { ast.DumpHelper(c, source, level, nil, nil) }

// choices finds a sample for Linux and macOS that is followed by the same for Windows, each under a line that says so, and
// puts the two together, so that a page can show the reader's own.
func choices(doc ast.Node, src []byte) {
	named := func(n ast.Node, name string) bool {
		return n != nil && n.Kind() == ast.KindParagraph && strings.HasPrefix(plain(n, src), name) && strings.HasSuffix(plain(n, src), ":") &&
			n.NextSibling() != nil && n.NextSibling().Kind() == ast.KindFencedCodeBlock
	}
	var pairs [][4]ast.Node
	_ = ast.Walk(doc, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if enter && named(n, "Linux and macOS") && named(n.NextSibling().NextSibling(), "Windows") {
			w := n.NextSibling().NextSibling()
			pairs = append(pairs, [4]ast.Node{n, n.NextSibling(), w, w.NextSibling()})
		}
		return ast.WalkContinue, nil
	})
	for _, p := range pairs {
		in := p[0].Parent()
		both, unix, windows := &choice{}, &choice{system: "unix"}, &choice{system: "windows"}
		in.InsertBefore(in, p[0], both)
		both.AppendChild(both, unix)
		both.AppendChild(both, windows)
		unix.AppendChild(unix, p[0])
		unix.AppendChild(unix, p[1])
		windows.AppendChild(windows, p[2])
		windows.AppendChild(windows, p[3])
	}
}

// nodes renders what the site shows in its own way: headings, code, tables, and links that leave it.
type nodes struct{}

func (r *nodes) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindHeading, r.heading)
	reg.Register(ast.KindFencedCodeBlock, r.code)
	reg.Register(ast.KindCodeBlock, r.code)
	reg.Register(ast.KindLink, r.link)
	reg.Register(east.KindTable, r.table)
	reg.Register(east.KindTableHeader, r.row)
	reg.Register(east.KindTableRow, r.row)
	reg.Register(east.KindTableCell, r.cell)
	reg.Register(kindChoice, r.choice)
}

func attr(n ast.Node, name string) string {
	if v, ok := n.AttributeString(name); ok {
		if b, ok := v.([]byte); ok {
			return string(b)
		}
	}
	return ""
}

var aCall = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) (/\S+)$`)

func (r *nodes) heading(w util.BufWriter, src []byte, node ast.Node, enter bool) (ast.WalkStatus, error) {
	n := node.(*ast.Heading)
	if n.Level == 1 { // the page around it shows the title
		return ast.WalkSkipChildren, nil
	}
	id := html.EscapeString(attr(n, "id"))
	if !enter {
		_, _ = fmt.Fprintf(w, `<a class="anchor" href="#%s" aria-label="Link to this heading">#</a></h%d>`+"\n", id, n.Level)
		return ast.WalkContinue, nil
	}
	_, _ = fmt.Fprintf(w, `<h%d id="%s">`, n.Level, id)
	if m := aCall.FindStringSubmatch(plain(n, src)); m != nil { // a call of an API: its method stands out
		_, _ = fmt.Fprintf(w, `<span class="verb %s">%s</span> <code>%s</code>`, strings.ToLower(m[1]), m[1], html.EscapeString(m[2]))
		return ast.WalkSkipChildren, nil
	}
	return ast.WalkContinue, nil
}

// langs are the names a sample's language is shown by; one that is not here is shown as it is.
var langs = map[string]string{"sh": "Shell", "bash": "Shell", "powershell": "PowerShell", "go": "Go", "ts": "TypeScript", "js": "JavaScript",
	"json": "JSON", "http": "HTTP", "csharp": "C#", "dockerfile": "Dockerfile", "text": "Text", "": "Text", "usage": "Usage"}

var highlighter = chromahtml.New(chromahtml.WithClasses(true), chromahtml.PreventSurroundingPre(true))

func (r *nodes) code(w util.BufWriter, src []byte, n ast.Node, enter bool) (ast.WalkStatus, error) {
	if !enter {
		return ast.WalkContinue, nil
	}
	lang := ""
	if f, ok := n.(*ast.FencedCodeBlock); ok {
		lang = string(f.Language(src))
	}
	name, ok := langs[lang]
	if !ok {
		name = lang
	}
	text := string(n.Lines().Value(src))
	_, _ = fmt.Fprintf(w, `<div class="code" data-lang="%s"><div class="code-bar"><span>%s</span></div><pre tabindex="0"><code>`, html.EscapeString(lang), html.EscapeString(name))
	if err := highlight(w, lang, text); err != nil {
		return ast.WalkStop, err
	}
	_, _ = w.WriteString("</code></pre></div>\n")
	return ast.WalkSkipChildren, nil
}

func highlight(w util.BufWriter, lang, text string) error {
	if lang == "usage" { // a form of a command a line, which breaks between its words and never at a dash
		for form := range strings.Lines(text) {
			words := strings.Fields(html.EscapeString(form))
			_, _ = w.WriteString(`<span class="form"><span>` + strings.Join(words, "</span> <span>") + "</span></span>")
		}
		return nil
	}
	lexer := lexers.Get(lang)
	if lexer == nil || lang == "text" || lang == "" {
		_, err := w.WriteString(html.EscapeString(text))
		return err
	}
	tokens, err := chroma.Coalesce(lexer).Tokenise(nil, text)
	if err != nil {
		return err
	}
	return highlighter.Format(w, styles.Fallback, tokens)
}

func (r *nodes) link(w util.BufWriter, _ []byte, node ast.Node, enter bool) (ast.WalkStatus, error) {
	n := node.(*ast.Link)
	if !enter {
		_, _ = w.WriteString("</a>")
		return ast.WalkContinue, nil
	}
	to := string(n.Destination)
	if ghtml.IsDangerousURL(n.Destination) {
		return ast.WalkStop, fmt.Errorf("the link %s", to)
	}
	class := ""
	if strings.Contains(to, "://") {
		class = ` class="out"`
	}
	_, _ = fmt.Fprintf(w, `<a href="%s"%s>`, html.EscapeString(to), class)
	return ast.WalkContinue, nil
}

// A table that is wider than its page scrolls by itself; on a phone each row becomes a card, whose cells carry the names
// of their columns. The roles keep it a table for a screen reader then.
func (r *nodes) table(w util.BufWriter, _ []byte, _ ast.Node, enter bool) (ast.WalkStatus, error) {
	if enter {
		_, _ = w.WriteString(`<div class="table"><table role="table">` + "\n")
	} else {
		_, _ = w.WriteString("</tbody></table></div>\n")
	}
	return ast.WalkContinue, nil
}

func (r *nodes) row(w util.BufWriter, src []byte, n ast.Node, enter bool) (ast.WalkStatus, error) {
	head := n.Kind() == east.KindTableHeader
	if head && plain(n, src) == "" { // a table without names for its columns
		if enter {
			_, _ = w.WriteString(`<tbody role="rowgroup">`)
		}
		return ast.WalkSkipChildren, nil
	}
	switch id := attr(n, "id"); {
	case enter && head:
		_, _ = w.WriteString(`<thead role="rowgroup"><tr role="row">`)
	case enter && id != "":
		_, _ = fmt.Fprintf(w, `<tr role="row" id="%s">`, html.EscapeString(id))
	case enter:
		_, _ = w.WriteString(`<tr role="row">`)
	case head:
		_, _ = w.WriteString("</tr></thead>\n" + `<tbody role="rowgroup">`)
	default:
		_, _ = w.WriteString("</tr>\n")
	}
	return ast.WalkContinue, nil
}

func (r *nodes) cell(w util.BufWriter, src []byte, n ast.Node, enter bool) (ast.WalkStatus, error) {
	row := n.Parent()
	if row.Kind() == east.KindTableHeader {
		if enter {
			if plain(n, src) == "" { // no head of its column
				_, _ = w.WriteString(`<td role="cell">`)
			} else {
				_, _ = w.WriteString(`<th role="columnheader">`)
			}
		} else if plain(n, src) == "" {
			_, _ = w.WriteString("</td>")
		} else {
			_, _ = w.WriteString("</th>")
		}
		return ast.WalkContinue, nil
	}
	if !enter {
		if id := attr(row, "id"); id != "" && n.PreviousSibling() == nil {
			_, _ = fmt.Fprintf(w, `<a class="anchor" href="#%s" aria-label="Link to this code">#</a>`, html.EscapeString(id))
		}
		_, _ = w.WriteString("</td>")
		return ast.WalkContinue, nil
	}
	name := row.Parent().FirstChild().FirstChild()
	for c := n.PreviousSibling(); c != nil && name != nil; c = c.PreviousSibling() {
		name = name.NextSibling()
	}
	_, _ = w.WriteString(`<td role="cell"`)
	if name != nil && plain(name, src) != "" && n.PreviousSibling() != nil && row.ChildCount() > 2 {
		_, _ = fmt.Fprintf(w, ` data-name="%s"`, html.EscapeString(plain(name, src)))
	}
	if n.PreviousSibling() == nil && len(plain(n, src)) <= 26 {
		_, _ = w.WriteString(` class="short"`)
	}
	_, _ = w.WriteString(">")
	return ast.WalkContinue, nil
}

func (r *nodes) choice(w util.BufWriter, _ []byte, node ast.Node, enter bool) (ast.WalkStatus, error) {
	n := node.(*choice)
	switch {
	case !enter:
		_, _ = w.WriteString("</div>\n")
	case n.system == "":
		_, _ = w.WriteString(`<div class="systems">`)
	default:
		_, _ = fmt.Fprintf(w, `<div data-system="%s">`, n.system)
	}
	return ast.WalkContinue, nil
}
