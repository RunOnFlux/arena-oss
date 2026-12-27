package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/native"
)

// `arena build --runtime native` (arena plan P2.8 container lending T13, D25): a folder with a Linux server that other tools
// built, checked against what the runtime image has and packed as it is. The launcher makes the same check on a server, so
// what passes here is not refused there.

// argList is the repeatable --arg flag.
type argList []string

func (a *argList) String() string     { return strings.Join(*a, " ") }
func (a *argList) Set(v string) error { *a = append(*a, v); return nil }

func buildNative(dir, entry string, args []string, out string, stderr io.Writer) (buildResult, error) {
	var res buildResult
	files := os.DirFS(dir)
	entry = path.Clean(filepath.ToSlash(entry))
	fi, err := fs.Stat(files, entry)
	switch {
	case err != nil || !fi.Mode().IsRegular():
		return res, fmt.Errorf("%s holds no file %s: --entry is the server's program, as a path inside the folder", dir, entry)
	case entry == bundle.ManifestName:
		return res, fmt.Errorf("%s is the bundle's own file", entry)
	}
	if err := native.Check(files, entry); err != nil {
		return res, err
	}
	if out == "" {
		out = strings.TrimSuffix(path.Base(entry), path.Ext(entry)) + bundle.Extension
	}
	if inside, err := within(dir, out); err != nil || inside {
		return res, errors.Join(err, fmt.Errorf("%s would be written into the folder it is made of: name another place with -o", out))
	}
	// What the server loads by itself, such as an engine's plugins, is not known from its program: it is only warned about.
	err = fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.Contains(path.Base(p), ".so") {
			return err
		}
		if err := native.Check(files, p); errors.Is(err, native.ErrTooNew) {
			_, _ = fmt.Fprintf(stderr, "arena build: warning: if your server loads it, it will fail: %v\n", err)
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	return pack(dir, out, bundle.Manifest{Runtime: bundle.RuntimeNative, RuntimeAPI: native.API, Entry: entry, Args: args})
}

// within reports whether file would be in dir.
func within(dir, file string) (bool, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return false, err
	}
	f, err := filepath.Abs(file)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(d, f)
	if err != nil { // another drive
		return false, nil
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}
