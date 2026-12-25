// Package tools gives the pinned versions of versions.env to the commands that need one.
package tools

import (
	_ "embed"
	"strings"
)

//go:embed versions.env
var versions string

// GoVersion is the Go toolchain the images are built with.
func GoVersion() string {
	for line := range strings.Lines(versions) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "GO_VERSION="); ok {
			return v
		}
	}
	return ""
}
