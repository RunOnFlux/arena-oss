package bundle

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzBundleRead feeds the reader arbitrary bytes (arena plan P2.8 TM9, T35). Whatever it is given, Read must not
// panic, must stay within the caps, must pass the sink only clean, new, relative names whose folder came first, and
// Extract must write nothing outside its folder. The seeds are a valid bundle and one bundle per refusal rule.
func FuzzBundleRead(f *testing.F) {
	good, _ := writeBundle(f, sources())
	f.Add(good)
	okFiles := []ent{file("server", "bin")}
	f.Add(craft(f, man("server", okFiles), okFiles, nil))
	all := append([]ent{file("server", "bin")}, ent{h: dir("a")}, file("a/x", "y"))
	f.Add(craft(f, man("server", all), all, nil))
	for _, e := range []ent{
		file("../x", "a"), file("/abs", "a"), file("a\\b", "a"), {h: dir("d")},
	} {
		all := append([]ent{file("server", "bin")}, e)
		f.Add(craft(f, man("server", all), all, nil))
	}
	f.Add(craft(f, man("server", okFiles), okFiles, []byte("tail")))
	f.Add(append(bytes.Clone(good), good...))
	caps := Caps{MaxFiles: 16, MaxUnpackedBytes: 1 << 16}
	f.Fuzz(func(t *testing.T, b []byte) {
		s := &checkSink{t: t, seen: map[string]bool{}}
		m, err := Read(bytes.NewReader(b), caps, s)
		if s.files+len(s.dirs) > caps.MaxFiles || s.bytes > caps.MaxUnpackedBytes {
			t.Fatalf("over the caps: %d entries, %d bytes", s.files+len(s.dirs), s.bytes)
		}
		if err == nil && (m.Files != s.files+len(s.dirs) || m.UnpackedBytes != s.bytes) {
			t.Fatalf("accepted with counts that differ from the manifest: %+v, sink %d+%d, %d", m, s.files, len(s.dirs), s.bytes)
		}
		parent := t.TempDir()
		target := filepath.Join(parent, "x")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(target)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		_, _ = Extract(bytes.NewReader(b), caps, root)
		if names, _ := os.ReadDir(parent); len(names) != 1 {
			t.Fatalf("Extract wrote beside its folder: %v", names)
		}
		_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && !d.Type().IsRegular() {
				t.Fatalf("Extract made %s, a %v", p, d.Type())
			}
			return nil
		})
	})
}

type checkSink struct {
	t     *testing.T
	seen  map[string]bool
	dirs  []string
	files int
	bytes int64
}

func (s *checkSink) name(n string) {
	if checkName(n) != nil || s.seen[n] || n == ManifestName || strings.HasPrefix(n, "/") {
		s.t.Fatalf("the sink got the name %q", n)
	}
	if i := strings.LastIndexByte(n, '/'); i >= 0 && !s.seen[n[:i]] {
		s.t.Fatalf("the sink got %q before its folder", n)
	}
}

func (s *checkSink) Dir(n string) error {
	s.name(n)
	s.seen[n] = true
	s.dirs = append(s.dirs, n)
	return nil
}

func (s *checkSink) File(n string, mode fs.FileMode, size int64, r io.Reader) error {
	s.name(n)
	s.seen[n] = false
	if mode != ModeExec && mode != ModeFile {
		s.t.Fatalf("%q has the mode %v", n, mode)
	}
	got, err := io.Copy(io.Discard, r)
	if err == nil && got != size {
		s.t.Fatalf("%q: %d bytes, said %d", n, got, size)
	}
	s.files++
	s.bytes += got
	return err
}
