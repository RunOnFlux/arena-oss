package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// module writes a Go module with one package of the given files into a new folder.
func module(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module example.com/game/server\n\ngo 1.24\n"
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const mainGo = "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"a server\") }\n"

func build(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"build"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestBuildGo(t *testing.T) {
	t.Run("bundle", func(t *testing.T) {
		dir := module(t, map[string]string{"main.go": mainGo})
		out := filepath.Join(t.TempDir(), "game.arenabundle")
		code, stdout, stderr := build(t, dir, "-o", out)
		if code != 0 {
			t.Fatalf("code %d: %s %s", code, stdout, stderr)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if !strings.Contains(stdout, hex.EncodeToString(sum[:])) {
			t.Errorf("the printed SHA-256 is not the file's: %s", stdout)
		}
		var entry []byte
		m, err := bundle.Read(bytes.NewReader(b), bundle.Caps{MaxFiles: 10, MaxUnpackedBytes: 1 << 30}, sinkFunc(func(name string, data []byte) {
			if name == "server" {
				entry = data
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if m.Runtime != "go" || m.RuntimeAPI != 1 || m.Entry != "server" || m.Files != 1 || m.Tool.Name != "arena build" {
			t.Errorf("manifest %+v", m)
		}
		f, err := elf.NewFile(bytes.NewReader(entry))
		if err != nil {
			t.Fatal(err)
		}
		if f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 {
			t.Errorf("not linux/amd64: %v %v", f.Machine, f.Class)
		}
		for _, p := range f.Progs {
			if p.Type == elf.PT_INTERP {
				t.Error("the binary is dynamically linked")
			}
		}
	})

	t.Run("default-name", func(t *testing.T) {
		dir := module(t, map[string]string{"main.go": mainGo})
		t.Chdir(t.TempDir())
		if code, _, stderr := build(t, "--runtime", "go", dir); code != 0 {
			t.Fatalf("code %d: %s", code, stderr)
		}
		if _, err := os.Stat("server.arenabundle"); err != nil {
			t.Error(err)
		}
	})

	t.Run("cgo-refused", func(t *testing.T) {
		dir := module(t, map[string]string{"main.go": "package main\n\n// int two(void) { return 2; }\nimport \"C\"\n\nfunc main() { println(C.two()) }\n"})
		code, _, stderr := build(t, dir, "-o", filepath.Join(t.TempDir(), "x.arenabundle"))
		if code != 1 || !strings.Contains(stderr, "cgo") || !strings.Contains(stderr, "example.com/game/server") {
			t.Errorf("code %d: %s", code, stderr)
		}
	})

	t.Run("not-main", func(t *testing.T) {
		dir := module(t, map[string]string{"lib.go": "package server\n\nfunc F() {}\n"})
		code, _, stderr := build(t, dir, "-o", filepath.Join(t.TempDir(), "x.arenabundle"))
		if code != 1 || !strings.Contains(stderr, "not a main package") {
			t.Errorf("code %d: %s", code, stderr)
		}
	})

	t.Run("reproducible", func(t *testing.T) {
		// The same sources in two folders give the same bytes, so the same SHA-256 (D23).
		var sums []string
		for range 2 {
			dir := module(t, map[string]string{"main.go": mainGo})
			out := filepath.Join(t.TempDir(), "game.arenabundle")
			if code, _, stderr := build(t, dir, "-o", out); code != 0 {
				t.Fatalf("code %d: %s", code, stderr)
			}
			b, _ := os.ReadFile(out)
			s := sha256.Sum256(b)
			sums = append(sums, hex.EncodeToString(s[:]))
		}
		if sums[0] != sums[1] {
			t.Errorf("two builds of the same sources: %s and %s", sums[0], sums[1])
		}
	})

	t.Run("usage", func(t *testing.T) {
		if code, _, _ := build(t, "--runtime", "ts", "."); code != 2 {
			t.Errorf("ts: code %d", code)
		}
		if code, _, _ := build(t, "a", "b"); code != 2 {
			t.Errorf("two folders: code %d", code)
		}
	})
}

type sinkFunc func(name string, data []byte)

func (sinkFunc) Dir(string) error { return nil }
func (f sinkFunc) File(name string, _ os.FileMode, _ int64, r io.Reader) error {
	var b bytes.Buffer
	_, err := b.ReadFrom(r)
	f(name, b.Bytes())
	return err
}
