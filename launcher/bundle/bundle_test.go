package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
)

var testCaps = Caps{MaxFiles: 100, MaxUnpackedBytes: 1 << 20}

func testManifest() Manifest {
	return Manifest{Runtime: RuntimeGo, RuntimeAPI: 1, Entry: "server", Args: []string{"--mode", "arena"},
		Tool: Tool{Name: "arena build", Version: "0.5.0"}}
}

func sources() fstest.MapFS {
	return fstest.MapFS{
		"server":               {Data: []byte("\x7fELF a server"), Mode: 0o755},
		"assets":               {Mode: fs.ModeDir | 0o700},
		"assets/map.json":      {Data: []byte(`{"w":10}`), Mode: 0o600},
		"assets/deep":          {Mode: fs.ModeDir | 0o777},
		"assets/deep/x.bin":    {Data: bytes.Repeat([]byte{1}, 3000), Mode: 0o4755}, // setuid is dropped
		"assets/deep/empty":    {Data: nil, Mode: 0o644},
		"README with space.md": {Data: []byte("hi"), Mode: 0o644},
	}
}

func writeBundle(t testing.TB, src fs.FS) ([]byte, Manifest) {
	t.Helper()
	var buf bytes.Buffer
	m, err := Write(&buf, testManifest(), src)
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), m
}

type recSink struct {
	dirs  []string
	files map[string]string
	modes map[string]fs.FileMode
}

func (s *recSink) Dir(n string) error { s.dirs = append(s.dirs, n); return nil }
func (s *recSink) File(n string, mode fs.FileMode, _ int64, r io.Reader) error {
	b, err := io.ReadAll(r)
	if s.files == nil {
		s.files, s.modes = map[string]string{}, map[string]fs.FileMode{}
	}
	s.files[n], s.modes[n] = string(b), mode
	return err
}

func TestBundle(t *testing.T) {
	t.Run("roundtrip", func(t *testing.T) {
		b, wrote := writeBundle(t, sources())
		if wrote.Files != 7 || wrote.UnpackedBytes != int64(len("\x7fELF a server")+len(`{"w":10}`)+3000+2) || wrote.Format != 1 {
			t.Fatalf("manifest written: %+v", wrote)
		}
		var s recSink
		m, err := Read(bytes.NewReader(b), testCaps, &s)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(m) != fmt.Sprint(wrote) {
			t.Errorf("read %+v, wrote %+v", m, wrote)
		}
		if strings.Join(s.dirs, ",") != "assets,assets/deep" {
			t.Errorf("dirs %v", s.dirs)
		}
		if s.files["assets/map.json"] != `{"w":10}` || s.modes["server"] != 0o755 || s.modes["assets/map.json"] != 0o644 ||
			s.modes["assets/deep/x.bin"] != 0o755 || len(s.files) != 5 {
			t.Errorf("files %v, modes %v", s.files, s.modes)
		}
		// Extract writes the same tree through a root-bound handle.
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		if _, err := Extract(bytes.NewReader(b), testCaps, root); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "assets/deep/x.bin"))
		if err != nil || len(got) != 3000 {
			t.Fatalf("x.bin: %d bytes, %v", len(got), err)
		}
		for name, want := range map[string]fs.FileMode{"server": 0o755, "assets": fs.ModeDir | 0o755, "assets/deep/x.bin": 0o755, "README with space.md": 0o644} {
			fi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "windows" { // it keeps no such modes; only our Linux servers extract to run
				want = want.Type() | fi.Mode().Perm()
			}
			if fi.Mode() != want {
				t.Errorf("%s: %v, want %v", name, fi.Mode(), want)
			}
		}
	})

	t.Run("reproducible", func(t *testing.T) {
		a, _ := writeBundle(t, sources())
		src := sources()
		src["assets/map.json"].ModTime = src["assets/map.json"].ModTime.AddDate(1, 0, 0) // times are not written
		src["server"].Mode = 0o700                                                       // nor modes beyond x
		b, _ := writeBundle(t, src)
		if !bytes.Equal(a, b) {
			t.Error("the same sources gave different bytes")
		}
	})

	// Windows keeps no executable bit: os.DirFS says 0666 of every file there. The bundle is the same all the same.
	t.Run("entry-executable", func(t *testing.T) {
		want, _ := writeBundle(t, sources())
		src := sources()
		src["server"].Mode = 0o666
		got, _ := writeBundle(t, src)
		if !bytes.Equal(got, want) {
			t.Error("a source without the executable bit gives another bundle")
		}
		var s recSink
		if _, err := Read(bytes.NewReader(got), testCaps, &s); err != nil || s.modes["server"] != ModeExec || s.modes["README with space.md"] != ModeFile {
			t.Errorf("modes %v, %v", s.modes, err)
		}
	})
	t.Run("write-refuses", func(t *testing.T) {
		for name, src := range map[string]fstest.MapFS{
			"link":      {"server": {Data: []byte("x"), Mode: 0o755}, "l": {Data: []byte("server"), Mode: fs.ModeSymlink}},
			"pipe":      {"server": {Data: []byte("x"), Mode: 0o755}, "p": {Mode: fs.ModeNamedPipe}},
			"manifest":  {"server": {Data: []byte("x"), Mode: 0o755}, ManifestName: {Data: []byte("{}")}},
			"no-entry":  {"other": {Data: []byte("x"), Mode: 0o755}},
			"entry-dir": {"server": {Mode: fs.ModeDir | 0o755}},
		} {
			if _, err := Write(io.Discard, testManifest(), src); err == nil {
				t.Errorf("%s: written", name)
			}
		}
	})

	t.Run("rejects", testRejects)

	t.Run("caps", func(t *testing.T) {
		b, m := writeBundle(t, sources())
		for name, caps := range map[string]Caps{
			RuleCapFiles: {MaxFiles: m.Files - 1, MaxUnpackedBytes: 1 << 20},
			RuleCapBytes: {MaxFiles: 100, MaxUnpackedBytes: m.UnpackedBytes - 1},
		} {
			if _, err := Read(bytes.NewReader(b), caps, nil); rule(err) != name {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := Read(bytes.NewReader(b), Caps{MaxFiles: m.Files, MaxUnpackedBytes: m.UnpackedBytes}, nil); err != nil {
			t.Errorf("at the caps: %v", err)
		}
		if _, err := Read(bytes.NewReader(b), Caps{}, nil); err == nil {
			t.Error("zero caps accepted")
		}
		// A zero bomb after the archive: megabytes of padding compressed to almost nothing are refused at the padding limit.
		bomb := craft(t, Manifest{Format: 1, Runtime: RuntimeGo, RuntimeAPI: 1, Entry: "a", Files: 1, UnpackedBytes: 0,
			Tool: Tool{"t", "1"}}, []ent{{h: reg("a", 0)}}, append(make([]byte, 0), bytes.Repeat([]byte{0}, 4<<20)...))
		if _, err := Read(bytes.NewReader(bomb), Caps{MaxFiles: 1, MaxUnpackedBytes: 1}, nil); rule(err) != RuleTrailing {
			t.Errorf("zero bomb: %v", err)
		}
	})
}

func rule(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Rule
	}
	if err == nil {
		return "nil"
	}
	return "other: " + err.Error()
}

// ent is one crafted tar entry.
type ent struct {
	h    tar.Header
	body []byte
}

func reg(name string, size int) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(size)}
}

func dir(name string) tar.Header {
	return tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755}
}

// craft builds a bundle with any entries after a manifest, and raw bytes after the tar's end (inside the gzip
// member), so each rule can be broken alone.
func craft(t testing.TB, m Manifest, entries []ent, afterTar []byte) []byte {
	t.Helper()
	mb, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return craftRaw(t, append([]ent{{h: reg(ManifestName, len(mb)), body: mb}}, entries...), afterTar)
}

func craftRaw(t testing.TB, entries []ent, afterTar []byte) []byte {
	t.Helper()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	for _, e := range entries {
		h := e.h
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("%s: %v", h.Name, err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return gz(t, append(tb.Bytes(), afterTar...))
}

func gz(t testing.TB, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// man is a manifest that fits entries: files and bytes counted from them.
func man(entry string, entries []ent) Manifest {
	m := Manifest{Format: 1, Runtime: RuntimeGo, RuntimeAPI: 1, Entry: entry, Tool: Tool{"arena build", "0.5.0"}}
	for _, e := range entries {
		m.Files++
		m.UnpackedBytes += int64(len(e.body))
	}
	return m
}

func file(name, body string) ent {
	return ent{h: reg(name, len(body)), body: []byte(body)}
}

// setTypeflag rewrites the n-th header's type flag of a plain tar and fixes its checksum: Go's writer will not make
// some types (sparse), so they are made by hand.
func setTypeflag(t testing.TB, tarBytes []byte, offset int, flag byte) {
	t.Helper()
	h := tarBytes[offset : offset+512]
	h[156] = flag
	copy(h[148:156], "        ")
	sum := 0
	for _, c := range h {
		sum += int(c)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
}

func testRejects(t *testing.T) {
	okFiles := []ent{file("server", "bin")}
	good := craft(t, man("server", okFiles), okFiles, nil)
	if _, err := Read(bytes.NewReader(good), testCaps, nil); err != nil {
		t.Fatalf("the crafted base case is refused: %v", err)
	}
	with := func(entries ...ent) []byte {
		all := append([]ent{file("server", "bin")}, entries...)
		return craft(t, man("server", all), all, nil)
	}
	long := strings.Repeat("a", 256)
	cases := []struct {
		rule string
		b    []byte
	}{
		{RuleGzip, []byte("not gzip at all")},
		{RuleGzip, func() []byte { b := bytes.Clone(good); b[len(b)-6] ^= 0xff; return b }()}, // CRC
		{RuleTar, gz(t, bytes.Repeat([]byte("x"), 1024))},
		{RuleTar, func() []byte { // truncated in a file's bytes
			var tb bytes.Buffer
			tw := tar.NewWriter(&tb)
			mb, _ := json.Marshal(man("server", okFiles))
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: ManifestName, Size: int64(len(mb)), Mode: 0o644})
			_, _ = tw.Write(mb)
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "server", Size: 3, Mode: 0o755})
			_ = tw.Flush()
			return gz(t, tb.Bytes())
		}()},
		{RuleManifestFirst, craftRaw(t, []ent{file("server", "bin")}, nil)},
		{RuleManifestFirst, gz(t, make([]byte, 1024))}, // an empty archive
		{RuleManifestFirst, craftRaw(t, []ent{{h: dir(ManifestName)}}, nil)},
		{RuleManifestSize, craftRaw(t, []ent{file(ManifestName, strings.Repeat(" ", maxManifestBytes+1))}, nil)},
		{RuleManifest, craftRaw(t, []ent{file(ManifestName, `{"format":1,`)}, nil)},
		{RuleManifest, craftRaw(t, []ent{file(ManifestName, `{"format":1,"runtime":"go","runtimeApi":1,"entry":"s","files":1,"unpackedBytes":0,"tool":{"name":"t","version":"1"},"extra":1}`)}, nil)},
		{RuleManifest, craftRaw(t, []ent{file(ManifestName, `{"format":1,"runtime":"go","runtimeApi":1,"entry":"s","files":1,"unpackedBytes":0,"tool":{"name":"t","version":"1"}} {}`)}, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.Format = 2; return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.Runtime = "python"; return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.RuntimeAPI = 0; return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("../server", okFiles); return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.Args = []string{"a\nb"}; return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.Tool.Name = "<script>"; return m }(), okFiles, nil)},
		{RuleManifest, craft(t, func() Manifest { m := man("server", okFiles); m.Args = make([]string, maxArgs+1); return m }(), okFiles, nil)},
		{RuleLink, with(ent{h: tar.Header{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "/etc/passwd"}})},
		{RuleLink, with(ent{h: tar.Header{Typeflag: tar.TypeLink, Name: "h", Linkname: "server"}})},
		{RuleSpecial, with(ent{h: tar.Header{Typeflag: tar.TypeChar, Name: "c", Devmajor: 1, Devminor: 3}})},
		{RuleSpecial, with(ent{h: tar.Header{Typeflag: tar.TypeBlock, Name: "b", Devmajor: 8}})},
		{RuleSpecial, with(ent{h: tar.Header{Typeflag: tar.TypeFifo, Name: "f"}})},
		{RuleSparse, func() []byte { // a GNU sparse header, which Go's writer will not make
			all := []ent{file("server", "bin"), file("s", "")}
			mb, _ := json.Marshal(man("server", all))
			var tb bytes.Buffer
			tw := tar.NewWriter(&tb)
			for _, e := range append([]ent{file(ManifestName, string(mb))}, all...) {
				h := e.h
				h.Format = tar.FormatGNU
				_ = tw.WriteHeader(&h)
				_, _ = tw.Write(e.body)
			}
			_ = tw.Close()
			raw := tb.Bytes()
			setTypeflag(t, raw, 512*(1+(len(mb)+511)/512)+512*2, tar.TypeGNUSparse)
			return gz(t, raw)
		}()},
		{RuleAbsolute, with(file("/etc/cron.d/x", "a"))},
		{RuleDotDot, with(file("../x", "a"))},
		{RuleDotDot, with(ent{h: dir("a")}, file("a/../../x", "a"))},
		{RuleName, with(file("a\\b", "a"))},
		{RuleName, with(file("a\x01b", "a"))},
		{RuleName, with(file("a\xffb", "a"))},
		{RuleName, with(file("./x", "a"))},
		{RuleName, with(ent{h: dir("a")}, file("a//x", "a"))},
		{RuleComponent, with(file(long, "a"))},
		{RulePath, with(file(strings.Repeat("a/", 2049)+"b", "a"))},
		{RuleDuplicate, with(file("x", "a"), file("x", "b"))},
		{RuleDuplicate, with(file("x", "a"), ent{h: dir("x")})},
		{RuleDuplicate, with(file(ManifestName, "{}"))},
		{RuleNoParent, with(file("a/x", "a"))},
		{RuleNoParent, with(file("a", "a"), file("a/x", "a"))},
		{RuleDirSize, func() []byte { // Go's writer will not give a folder bytes, so a file's header is turned into one
			all := []ent{file("server", "bin"), file("d", "xx")}
			mb, _ := json.Marshal(man("server", all))
			var tb bytes.Buffer
			tw := tar.NewWriter(&tb)
			for _, e := range append([]ent{file(ManifestName, string(mb))}, all...) {
				h := e.h
				_ = tw.WriteHeader(&h)
				_, _ = tw.Write(e.body)
			}
			_ = tw.Close()
			raw := tb.Bytes()
			setTypeflag(t, raw, 512*(1+(len(mb)+511)/512)+512*2, tar.TypeDir)
			return gz(t, raw)
		}()},
		{RuleTooManyFiles, func() []byte {
			all := []ent{file("server", "bin"), file("x", "")}
			m := man("server", all)
			m.Files = 1
			return craft(t, m, all, nil)
		}()},
		{RuleTooManyBytes, func() []byte {
			m := man("server", okFiles)
			m.UnpackedBytes = 2
			return craft(t, m, okFiles, nil)
		}()},
		{RuleCountMismatch, func() []byte {
			m := man("server", okFiles)
			m.Files = 2
			return craft(t, m, okFiles, nil)
		}()},
		{RuleCountMismatch, func() []byte {
			m := man("server", okFiles)
			m.UnpackedBytes = 4
			return craft(t, m, okFiles, nil)
		}()},
		{RuleEntryMissing, func() []byte {
			all := []ent{file("other", "bin")}
			return craft(t, man("server", all), all, nil)
		}()},
		{RuleEntryMissing, func() []byte {
			all := []ent{{h: dir("server")}}
			return craft(t, man("server", all), all, nil)
		}()},
		{RuleTrailing, craft(t, man("server", okFiles), okFiles, []byte("hidden"))},
		{RuleTrailing, append(bytes.Clone(good), good...)},      // a second gzip member
		{RuleTrailing, append(bytes.Clone(good), "garbage"...)}, // bytes after the member
	}
	seen := map[string]bool{}
	for i, c := range cases {
		seen[c.rule] = true
		t.Run(fmt.Sprintf("%s/%d", c.rule, i), func(t *testing.T) {
			var s recSink
			_, err := Read(bytes.NewReader(c.b), testCaps, &s)
			if got := rule(err); got != c.rule {
				t.Fatalf("rule %q, want %q", got, c.rule)
			}
			// Extract refuses it too, and writes nothing outside its folder.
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
			if _, err := Extract(bytes.NewReader(c.b), testCaps, root); err == nil {
				t.Fatal("Extract accepted it")
			}
			if names, _ := os.ReadDir(parent); len(names) != 1 {
				t.Fatalf("Extract wrote beside its folder: %v", names)
			}
		})
	}
	// One case per rule of D3 and D25 (arena plan P2.8 TM9).
	for _, r := range []string{RuleGzip, RuleTar, RuleManifestFirst, RuleManifestSize, RuleManifest, RuleLink, RuleSpecial,
		RuleSparse, RuleAbsolute, RuleDotDot, RuleName, RuleComponent, RulePath, RuleDuplicate, RuleNoParent, RuleDirSize,
		RuleTooManyFiles, RuleTooManyBytes, RuleCountMismatch, RuleEntryMissing, RuleTrailing} {
		if !seen[r] {
			t.Errorf("no case for the rule %s", r)
		}
	}
}

func TestParseManifest(t *testing.T) {
	m := testManifest()
	m.Format, m.Files = 1, 1
	b, _ := json.Marshal(m)
	got, err := ParseManifest(append(b, " \n"...))
	if err != nil || got.Entry != "server" {
		t.Fatalf("%+v %v", got, err)
	}
}
