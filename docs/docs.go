// Package docs is the guides, for the tests that keep them in step with the code.
package docs

import (
	_ "embed"
	"regexp"
)

//go:embed errors.md
var errorsPage string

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
