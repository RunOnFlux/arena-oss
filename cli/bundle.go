package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// source is a code bundle to send or check: a file `arena build` wrote, or a Go package folder built on the spot.
type source struct {
	path  string
	bytes []byte
	m     bundle.Manifest
	// framework is what a folder's server is written with; not known of a bundle.
	framework string
	// done removes what was built.
	done func()
}

// openSource builds a folder, and reads the bundle as the agent will read it, so a bad one is refused here rather than
// on a server.
func openSource(ctx context.Context, path string, log io.Writer) (*source, error) {
	s := &source{path: path, done: func() {}}
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if fi.IsDir() {
		dir, err := os.MkdirTemp("", "arena-bundle-")
		if err != nil {
			return nil, err
		}
		s.done = func() { _ = os.RemoveAll(dir) }
		res, err := buildGo(ctx, path, filepath.Join(dir, "server"+bundle.Extension), log)
		if err != nil {
			s.done()
			return nil, fmt.Errorf("build: %w", err)
		}
		s.path, s.framework = res.path, res.framework
	}
	if err := s.read(); err != nil {
		s.done()
		return nil, err
	}
	return s, nil
}

func (s *source) read() (err error) {
	if s.bytes, err = os.ReadFile(s.path); err != nil {
		return err
	}
	modes := modes{}
	s.m, err = bundle.Read(bytes.NewReader(s.bytes), bundle.Caps{MaxFiles: 1 << 30, MaxUnpackedBytes: 1 << 50}, modes)
	if err != nil {
		return fmt.Errorf("%s is not a bundle arena build would write: %w", s.path, err)
	}
	if modes[s.m.Entry] != bundle.ModeExec {
		return fmt.Errorf("%s: %w", s.path, errNotExecutable)
	}
	return nil
}

// errNotExecutable is a bundle written on Windows by an arena build that kept the file's mode (arena plan P2.10 T32).
var errNotExecutable = errors.New("its server is not executable, so no server could start it (bad_entry): build it again with this version of arena build")

// modes is a bundle.Sink that keeps the files' modes and nothing else.
type modes map[string]os.FileMode

func (modes) Dir(string) error { return nil }
func (m modes) File(name string, mode os.FileMode, _ int64, r io.Reader) error {
	m[name] = mode
	_, err := io.Copy(io.Discard, r)
	return err
}
