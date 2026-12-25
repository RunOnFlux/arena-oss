package dev

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Watching is by looking: every system's own way of telling a program about files is another one, with limits of its own.
const (
	lookEvery = 100 * time.Millisecond
	quiet     = 300 * time.Millisecond // many files saved at once are one change
	lookShare = 10                     // a big folder takes at most one part in ten of the time
)

// stamp is what a file is told by.
type stamp struct {
	at   time.Time
	size int64
}

// watcher tells when a server's sources changed.
type watcher struct {
	mu   sync.Mutex
	look func() map[string]stamp
	seen map[string]stamp
}

// follow looks from now on with look. Files it finds that were not watched before are no change.
func (w *watcher) follow(look func() map[string]stamp) {
	found := look()
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, s := range w.seen {
		if _, still := found[name]; still {
			found[name] = s // changed since it was last looked at: tell it
		}
	}
	w.look, w.seen = look, found
}

// changed is a file that is not as it was seen, or "".
func changed(was, is map[string]stamp) string {
	for _, name := range slices.Sorted(maps.Keys(is)) {
		if s, ok := was[name]; !ok || s != is[name] {
			return name
		}
	}
	for _, name := range slices.Sorted(maps.Keys(was)) {
		if _, ok := is[name]; !ok {
			return name
		}
	}
	return ""
}

// run tells out the name of a file that changed, once nothing more has for a while, until ctx ends.
func (w *watcher) run(ctx context.Context, out chan<- string) {
	var pending string
	var last map[string]stamp
	var since time.Time
	for wait := lookEvery; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		begin := time.Now()
		w.mu.Lock()
		now := w.look()
		if name := changed(w.seen, now); name != "" {
			if pending == "" {
				pending = name
			}
			if last == nil || changed(last, now) != "" {
				last, since = now, begin
			} else if begin.Sub(since) >= quiet {
				w.seen = now
				select {
				case out <- pending:
				default: // one is waiting to be built already, and will build this too
				}
				pending, last = "", nil
			}
		} else {
			pending, last = "", nil // as it was: undone
		}
		w.mu.Unlock()
		wait = max(lookEvery, lookShare*time.Since(begin))
	}
}

func note(m map[string]stamp, name string) {
	if fi, err := os.Stat(name); err == nil && fi.Mode().IsRegular() {
		m[name] = stamp{fi.ModTime(), fi.Size()}
	}
}

// goLook looks at the Go files of folders, but for tests, and at files.
func goLook(folders, files []string) func() map[string]stamp {
	return func() map[string]stamp {
		out := map[string]stamp{}
		for _, dir := range folders {
			list, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, f := range list {
				if ext := filepath.Ext(f.Name()); (ext == ".go" || ext == ".s") && !strings.HasSuffix(f.Name(), "_test.go") {
					note(out, filepath.Join(dir, f.Name()))
				}
			}
		}
		for _, f := range files {
			note(out, f)
		}
		return out
	}
}

// What a program writes and no one edits, in a folder whose server is started with a command.
var (
	builtFolders = []string{"node_modules", "dist", "build", "bin", "obj", "target", "__pycache__"}
	builtFiles   = []string{".log", ".tmp", ".db", ".sqlite", ".arenabundle"}
)

// treeLook looks at every file under dir but those, hidden ones, and the folder except.
func treeLook(dir, except string) func() map[string]stamp {
	return func() map[string]stamp {
		out := map[string]stamp{}
		_ = filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return nil //nolint:nilerr // gone meanwhile, or not ours to read: it is not watched
			case name == dir:
				return nil
			case d.IsDir():
				if strings.HasPrefix(d.Name(), ".") || slices.Contains(builtFolders, d.Name()) || name == except {
					return fs.SkipDir
				}
			case !strings.HasPrefix(d.Name(), ".") && !slices.Contains(builtFiles, filepath.Ext(name)):
				note(out, name)
			}
			return nil
		})
		return out
	}
}
