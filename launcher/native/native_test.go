package native_test

import (
	"debug/elf"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/runonflux/arena-oss/launcher/native"
	"github.com/runonflux/arena-oss/launcher/native/nativetest"
)

// TestCheck: what the image could not start is refused, with the reason a studio can act on (arena plan P2.8 container
// lending D25), and what it can start is not.
func TestCheck(t *testing.T) {
	libc := func(v ...string) map[string][]string { return map[string][]string{"libc.so.6": v} }
	program := func(p nativetest.Program) *fstest.MapFile { return &fstest.MapFile{Data: p.ELF(), Mode: 0o755} }
	good := nativetest.Program{Loader: native.Loader, Needed: []string{"libstdc++.so.6", "libc.so.6"},
		Versions: map[string][]string{"libc.so.6": {"GLIBC_2.2.5", "GLIBC_2.41", "GLIBC_ABI_DT_RELR"}, "libstdc++.so.6": {"GLIBCXX_3.4.33"}}}
	uses := func(lib, runPath string) nativetest.Program {
		return nativetest.Program{Loader: native.Loader, Needed: []string{lib, "libc.so.6"}, RunPath: runPath}
	}
	for _, c := range []struct {
		name string
		dir  fstest.MapFS
		want string // empty: it may start
	}{
		{"static", fstest.MapFS{"server": program(nativetest.Program{})}, ""},
		{"dynamic", fstest.MapFS{"server": program(good)}, ""},
		{"script", fstest.MapFS{"server": {Data: []byte("#!/bin/sh\n./game\n")}}, "not a Linux program"},
		{"arm64", fstest.MapFS{"server": program(nativetest.Program{Machine: elf.EM_AARCH64})}, "EM_AARCH64"},
		{"musl", fstest.MapFS{"server": program(nativetest.Program{Loader: "/lib/ld-musl-x86_64.so.1"})}, "/lib/ld-musl-x86_64.so.1"},
		{"glibc-too-new", fstest.MapFS{"server": program(nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6"}, Versions: libc("GLIBC_2.2.5", "GLIBC_2.43")})}, "GLIBC_2.43"},
		{"glibc-unknown", fstest.MapFS{"server": program(nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6"}, Versions: libc("GLIBC_ABI_NEW")})}, "GLIBC_ABI_NEW"},
		{"libstdc++-too-new", fstest.MapFS{"server": program(nativetest.Program{Loader: native.Loader, Needed: []string{"libstdc++.so.6"},
			Versions: map[string][]string{"libstdc++.so.6": {"GLIBCXX_3.4.34"}}})}, "GLIBCXX_3.4.34"},
		{"own-libstdc++", fstest.MapFS{"bin/server": program(nativetest.Program{Loader: native.Loader, Needed: []string{"libstdc++.so.6"},
			Versions: map[string][]string{"libstdc++.so.6": {"GLIBCXX_3.4.34"}}}), "bin/libstdc++.so.6": program(good)}, ""},
		{"library-missing", fstest.MapFS{"server": program(uses("libphysics.so", ""))}, "libphysics.so"},
		{"library-beside", fstest.MapFS{"server": program(uses("libphysics.so", "")), "libphysics.so": program(good)}, ""},
		{"library-elsewhere", fstest.MapFS{"server": program(uses("libphysics.so", "")), "lib/libphysics.so": program(good)}, "libphysics.so"},
		{"library-on-run-path", fstest.MapFS{"bin/server": program(uses("libphysics.so", "${ORIGIN}/../lib")), "lib/libphysics.so": program(good)}, ""},
		{"library-of-a-library", fstest.MapFS{"server": program(uses("liba.so", "")), "liba.so": program(uses("libudev.so.1", ""))}, "libudev.so.1"},
		{"library-too-new", fstest.MapFS{"server": program(uses("liba.so", "")), "liba.so": program(nativetest.Program{Needed: []string{"libc.so.6"}, Versions: libc("GLIBC_2.42")})}, "GLIBC_2.42"},
		{"libraries-in-a-circle", fstest.MapFS{"server": program(uses("liba.so", "")), "liba.so": program(uses("libb.so", "")), "libb.so": program(uses("liba.so", ""))}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			entry := "server"
			if c.dir["bin/server"] != nil {
				entry = "bin/server"
			}
			err := native.Check(c.dir, entry)
			if c.want == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("%v, want %q in it", err, c.want)
			}
			if (c.name == "script") != errors.Is(err, native.ErrNotELF) {
				t.Errorf("ErrNotELF: %v", err)
			}
		})
	}
}

// FuzzCheck: whatever a file says, reading it ends without a crash (the launcher reads it as root).
func FuzzCheck(f *testing.F) {
	f.Add(nativetest.Program{Loader: native.Loader, Needed: []string{"libc.so.6"}, RunPath: "$ORIGIN",
		Versions: map[string][]string{"libc.so.6": {"GLIBC_2.41"}}}.ELF())
	f.Add([]byte("#!/bin/sh\n"))
	f.Fuzz(func(_ *testing.T, b []byte) { _ = native.Check(fstest.MapFS{"server": {Data: b}}, "server") })
}
