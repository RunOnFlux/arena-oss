package docscheck

import (
	"regexp"
	"strings"
)

// Page is a page of Markdown, by its path from the repository's root.
type Page struct{ Path, Text string }

// Problem is what is wrong on a page, and where.
type Problem struct {
	Page string
	Line int
	What string
}

// block is a fenced block: its language, the word after it (compile), its text, and the line the text starts on.
type block struct {
	lang, mark, text string
	line             int
}

// span is a piece of a page outside its blocks.
type span struct {
	text string
	line int
}

var (
	fence   = regexp.MustCompile("^\\s*```\\s*(\\S*) ?(.*)$")
	code    = regexp.MustCompile("``(.+?)``|`([^`\n]+)`")
	link    = regexp.MustCompile(`\]\(\s*<?([^()\s<>]+(?:\([^()\s]*\)[^()\s<>]*)?)>?(?:\s+"[^"]*")?\s*\)`)
	refLink = regexp.MustCompile(`^\s{0,3}\[[^\]]+\]:\s+(\S+)`)
	heading = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*$`)
	inLink  = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	notSlug = regexp.MustCompile(`[^\p{L}\p{N}\p{M}_\- ]`)
)

// parse takes a page apart: its blocks, its lines of text, and the anchors of its headings, as GitHub makes them.
func (p Page) parse() (blocks []block, lines []span, anchors map[string]bool) {
	anchors = map[string]bool{}
	seen := map[string]int{}
	in := -1
	for i, l := range strings.Split(p.Text, "\n") {
		if m := fence.FindStringSubmatch(l); m != nil {
			if in >= 0 {
				in = -1
				continue
			}
			blocks = append(blocks, block{lang: m[1], mark: strings.TrimSpace(m[2]), line: i + 2})
			in = len(blocks) - 1
			continue
		}
		if in >= 0 {
			blocks[in].text += l + "\n"
			continue
		}
		lines = append(lines, span{l, i + 1})
		if m := heading.FindStringSubmatch(l); m != nil {
			s := inLink.ReplaceAllString(strings.ReplaceAll(m[1], "`", ""), "$1")
			s = strings.ReplaceAll(notSlug.ReplaceAllString(strings.ToLower(s), ""), " ", "-")
			if n := seen[s]; n > 0 {
				anchors[s+"-"+string(rune('0'+n))] = true
			} else {
				anchors[s] = true
			}
			seen[s]++
		}
	}
	return blocks, lines, anchors
}

// codes are the inline code of a page's text, and its links' targets; a link in code is none.
func (p Page) inline() (codes, links []span) {
	_, lines, _ := p.parse()
	for _, l := range lines {
		for _, m := range code.FindAllStringSubmatch(l.text, -1) {
			codes = append(codes, span{m[1] + m[2], l.line})
		}
		bare := code.ReplaceAllString(l.text, "code")
		for _, m := range link.FindAllStringSubmatch(bare, -1) {
			links = append(links, span{m[1], l.line})
		}
		if m := refLink.FindStringSubmatch(bare); m != nil {
			links = append(links, span{m[1], l.line})
		}
	}
	return codes, links
}
