package main

import (
	"bytes"
	"debug/elf"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/native"
	"github.com/runonflux/arena-oss/launcher/native/nativetest"
)

// TestBuildNative: a folder with a server the runtime can start becomes a bundle; any other is refused with the reason
// (arena plan P2.8 container lending T13, D25).
func TestBuildNative(t *testing.T) {
	good := nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6", "libgame.so"},
		Versions: map[string][]string{"libc.so.6": {"GLIBC_2.34"}}}
	tooNew := nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6"}, Versions: map[string][]string{"libc.so.6": {"GLIBC_2.43"}}}
	folder := func(t *testing.T, server []byte, more map[string][]byte) string {
		t.Helper()
		dir := t.TempDir()
		files := map[string][]byte{"bin/server.x86_64": server}
		for name, b := range more {
			files[name] = b
		}
		for name, b := range files {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, b, 0o644); err != nil { // not executable, as Windows leaves it
				t.Fatal(err)
			}
		}
		return dir
	}
	native := func(t *testing.T, dir string, args ...string) (int, string, string) {
		t.Helper()
		return build(t, append([]string{dir, "--runtime", "native", "--entry", "bin/server.x86_64"}, args...)...)
	}

	t.Run("bundle", func(t *testing.T) {
		dir := folder(t, good.ELF(), map[string][]byte{"bin/libgame.so": nativetest.Program{}.ELF(), "data/map.bin": []byte("a map")})
		t.Chdir(t.TempDir())
		code, stdout, stderr := native(t, dir, "--arg=--headless", "--arg", "-port=7001")
		if code != 0 || stderr != "" || !strings.Contains(stdout, "runtime  native (runtimeApi 1)") {
			t.Fatalf("code %d: %s %s", code, stdout, stderr)
		}
		s := source{path: "server" + bundle.Extension} // the entry's name
		if err := s.read(); err != nil {
			t.Fatal(err)
		}
		if s.m.Runtime != "native" || s.m.RuntimeAPI != 1 || s.m.Entry != "bin/server.x86_64" || !slices.Equal(s.m.Args, []string{"--headless", "-port=7001"}) || s.m.Files != 5 {
			t.Errorf("manifest %+v", s.m)
		}
	})
	for _, c := range []struct {
		name   string
		server []byte
		want   string
	}{
		{"glibc-too-new", tooNew.ELF(), "GLIBC_2.43"},
		{"not-elf", []byte("MZ a Windows program"), "not a Linux program"},
		{"arm64-refused", nativetest.Program{Machine: elf.EM_AARCH64}.ELF(), "EM_AARCH64"},
		{"script-refused", []byte("#!/bin/sh\nexec ./server\n"), "not a script"},
		{"library-missing", good.ELF(), "libgame.so"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := folder(t, c.server, nil)
			t.Chdir(t.TempDir())
			if code, _, stderr := native(t, dir); code != 1 || !strings.Contains(stderr, c.want) {
				t.Errorf("code %d: %s; want %q", code, stderr, c.want)
			}
			if left, _ := os.ReadDir("."); len(left) != 0 {
				t.Errorf("it left %v", left)
			}
		})
	}
	t.Run("plugin-too-new", func(t *testing.T) { // the program does not name it, so it is packed, with a warning
		dir := folder(t, nativetest.Program{}.ELF(), map[string][]byte{"plugins/libai.so": tooNew.ELF()})
		code, _, stderr := native(t, dir, "-o", filepath.Join(t.TempDir(), "x.arenabundle"))
		if code != 0 || !strings.Contains(stderr, "plugins/libai.so") {
			t.Errorf("code %d: %s", code, stderr)
		}
	})
	t.Run("usage", func(t *testing.T) {
		dir := folder(t, nativetest.Program{}.ELF(), nil)
		for _, args := range [][]string{{dir, "--runtime", "native"}, {"--runtime", "native", "--entry", "x"}, {dir, "--entry", "x"}} {
			if code, _, _ := build(t, args...); code != 2 {
				t.Errorf("%v: code %d", args, code)
			}
		}
		if code, _, stderr := build(t, dir, "--runtime", "native", "--entry", "../server"); code != 1 || !strings.Contains(stderr, "inside the folder") {
			t.Errorf("outside: code %d: %s", code, stderr)
		}
		if code, _, stderr := native(t, dir, "-o", filepath.Join(dir, "x.arenabundle")); code != 1 || !strings.Contains(stderr, "-o") {
			t.Errorf("into itself: code %d: %s", code, stderr)
		}
	})
}

// TestCheckNative: a native bundle is checked on the image that has its C library.
func TestCheckNative(t *testing.T) {
	var b bytes.Buffer
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server"), nativetest.Program{}.ELF(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Write(&b, bundle.Manifest{Runtime: "native", RuntimeAPI: 1, Entry: "server", Tool: bundle.Tool{Name: "arena build", Version: "0.0.1"}}, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "x.arenabundle")
	if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, "[ \"$1\" = version ] && echo linux; [ \"$1\" != image ]")
	was := release
	t.Cleanup(func() { release = was })
	release = func() string { return "" }
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"check", file}, &out, &errOut)
	if stderr := errOut.String(); code != 2 || !strings.Contains(stderr, "make image-runtime ") {
		t.Errorf("exit %d: %s", code, stderr)
	}
}
