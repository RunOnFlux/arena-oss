package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The framework a Go server is written with (arena plan P2.11 T09, D2): FluxArena gives a build that names one several
// matches per server by default.

const (
	frameworkPackage = "github.com/runonflux/arena-oss/framework/slot"
	frameworkGo      = "go/"
)

// A git checkout on Windows may end lines with CR LF.
var frameworkConst = regexp.MustCompile(`(?m)^const Version = "([^"]+)"\r?$`)

// frameworkOf is the framework the package in dir imports, such as go/0.8.0; empty when it imports none. The version is
// the one the framework's source names, else its module's: a framework before 0.8.0 names none.
func frameworkOf(ctx context.Context, dir string) (string, error) {
	so, se, err := goCmd(ctx, dir, "0", "list", "-deps", "-f",
		`{{if eq .ImportPath "`+frameworkPackage+`"}}{{.Dir}}{{"\n"}}{{with .Module}}{{.Version}}{{end}}{{end}}`, ".")
	if err != nil {
		return "", fmt.Errorf("its imports do not read: %s", strings.TrimSpace(string(se)))
	}
	src, version, found := strings.Cut(strings.TrimSpace(string(so)), "\n")
	if src == "" {
		return "", nil
	}
	if b, err := os.ReadFile(filepath.Join(src, "version.go")); err == nil { //nolint:gosec // the framework's own source, where go list found it
		if m := frameworkConst.FindSubmatch(b); m != nil {
			return frameworkGo + string(m[1]), nil
		}
	}
	if version = strings.TrimPrefix(strings.TrimSpace(version), "v"); !found || version == "" {
		return "", nil // a local copy that does not say its version: nothing is known of it
	}
	return frameworkGo + version, nil
}
