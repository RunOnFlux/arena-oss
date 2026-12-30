// Package docs is the guides, for the tests that keep them in step with the code.
package docs

import (
	_ "embed"
	"regexp"
	"strings"
)

var (
	//go:embed errors.md
	errorsPage string
	//go:embed outside.txt
	outside string
)

var (
	codeCell = regexp.MustCompile("(?m)^\\| (`[^|]+`) \\|")
	code     = regexp.MustCompile("`([a-z0-9_-]+)`")
)

// ErrorCodes are the codes errors.md explains: the first cell of its tables' rows. arena's own test compares the public
// API's codes with them, from the arena-oss version it requires.
func ErrorCodes() map[string]bool {
	codes := map[string]bool{}
	for _, cell := range codeCell.FindAllStringSubmatch(errorsPage, -1) {
		for _, m := range code.FindAllStringSubmatch(cell[1], -1) {
			codes[m[1]] = true
		}
	}
	return codes
}

// Outside are the names on the pages that stand nowhere in this repository's source, each with its kind (outside.txt). A
// test here refuses a page any other unknown name, and arena's own test holds those of FluxArena's side to the platform,
// from the arena-oss version it requires.
func Outside() map[string]string {
	names := map[string]string{}
	for line := range strings.Lines(outside) {
		if kind, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && kind != "#" {
			names[name] = kind
		}
	}
	return names
}
