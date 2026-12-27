// Package native is what the runtime image promises a native server, runtimeApi 1 (arena plan P2.8 container lending D25):
// linux/amd64, the image's loader, the versions of its C and C++ libraries, and the libraries of Libraries. Anything else a
// server loads ships in its bundle, beside the entry.
//
// `arena build` checks a server before it is sent and the launcher before it is started, both with Check, so a server built
// on a newer system fails with a reason and not on a node. Check only reads files; it never runs them. It reads them as
// hostile input: what it takes from a file is bounded, whatever the file says.
package native

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

// API is the runtimeApi of a native bundle.
const API = 1

// Loader is the image's program loader, the only one a server may ask for.
const Loader = "/lib64/ld-linux-x86-64.so.2"

// Libraries are what a server finds in the image (images/runtime/Dockerfile; TestRuntimeImage/libraries compares them).
var Libraries = []string{
	"ld-linux-x86-64.so.2", "libanl.so.1", "libc.so.6", "libcrypto.so.3", "libdl.so.2", "libgcc_s.so.1", "libm.so.6", "libmvec.so.1",
	"libpthread.so.0", "libresolv.so.2", "librt.so.1", "libssl.so.3", "libstdc++.so.6", "libutil.so.1", "libz.so.1", "libzstd.so.1",
}

// Versions are the newest symbol versions of the image's C library, C++ library and compiler support library: a server
// linked on a newer system asks for a newer one, and the loader would refuse it.
var Versions = map[string]string{"GLIBC": "2.41", "GLIBCXX": "3.4.33", "CXXABI": "1.3.15", "GCC": "14.0.0"}

// Bounds on what is read of one file: far above any real server's, they keep a hostile file from taking the reader's
// memory or time.
const (
	maxNeeded  = 1024 // libraries one file may name, and versions of each
	maxName    = 256  // bytes of one name
	maxDynamic = 1 << 20
	maxFiles   = 4096 // libraries followed from one entry
)

// ErrNotELF is a file that is not a program at all, such as a script.
var ErrNotELF = errors.New("not a Linux program (ELF): name the server itself, not a script that starts it")

// ErrTooNew is a server, or a library of it, built on a newer system than the image.
var ErrTooNew = errors.New("build it on Debian 13, Ubuntu 24.04 or an older system")

// Header refuses a file that is not a linux/amd64 executable; name is the file's in the message.
func Header(f *elf.File, name string) error {
	if f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
		return fmt.Errorf("%s is %v %v %v, not a linux/amd64 executable", name, f.Class, f.Machine, f.Type)
	}
	return nil
}

// Check refuses an entry that could not start on the image: not an amd64 ELF program, another loader than the image's, a
// library that is neither in the image nor in the bundle, or a newer C or C++ library than the image's, asked for by the
// entry or by a library it is linked to. dir is the bundle's folder, entry the path of the program in it.
func Check(dir fs.FS, entry string) error {
	entry = path.Clean(entry)
	home := path.Dir(entry)
	queue, seen := []string{entry}, map[string]bool{entry: true}
	var entryPaths []string
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		o, err := read(dir, name)
		if err != nil {
			return err
		}
		if name == entry {
			if o.loader != "" && o.loader != Loader {
				return fmt.Errorf("%s needs the loader %s, and the runtime has %s: build it for glibc on x86-64, or link it statically", name, printable(o.loader), Loader)
			}
			entryPaths = o.paths
		}
		for _, lib := range o.needed {
			at := find(dir, lib, append([]string{home}, append(o.paths, entryPaths...)...))
			switch {
			case at != "" && !seen[at]:
				if len(seen) == maxFiles {
					return fmt.Errorf("%s is linked to over %d libraries", entry, maxFiles)
				}
				seen[at] = true
				queue = append(queue, at)
			case at == "" && !slices.Contains(Libraries, lib):
				return fmt.Errorf("%s needs %s, which is not in the runtime: put it in the bundle, beside %s", name, printable(lib), path.Base(entry))
			case at == "":
				if err := tooNew(name, o.versions[lib]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// find is where in dir a library of that name is, in one of the folders, or empty.
func find(dir fs.FS, lib string, folders []string) string {
	for _, f := range folders {
		p := path.Join(f, lib)
		if fi, err := fs.Stat(dir, p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

func tooNew(name string, versions []string) error {
	for _, v := range versions {
		set, number, _ := strings.Cut(v, "_")
		have, ok := Versions[set]
		if !ok || number == "PRIVATE" || v == "GLIBC_ABI_DT_RELR" { // the last: packed relocations, from glibc 2.36
			continue
		}
		if newer(number, have) {
			return fmt.Errorf("%s needs %s, and the runtime has %s_%s: %w", name, printable(v), set, have, ErrTooNew)
		}
	}
	return nil
}

// newer compares dotted numbers; a version that is not one is one the image does not know, so newer.
func newer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range as {
		n, err := strconv.Atoi(as[i])
		if err != nil {
			return true
		}
		m := 0
		if i < len(bs) {
			m, _ = strconv.Atoi(bs[i])
		}
		if n != m {
			return n > m
		}
	}
	return false
}

func printable(s string) string { return strings.Trim(strconv.QuoteToASCII(s), `"`) }

// object is what one ELF file asks of the loader.
type object struct {
	loader   string
	needed   []string
	paths    []string            // its own library folders inside the bundle
	versions map[string][]string // library → the symbol versions asked of it
}

func read(dir fs.FS, name string) (object, error) {
	o := object{versions: map[string][]string{}}
	file, err := dir.Open(name)
	if err != nil {
		return o, err
	}
	defer func() { _ = file.Close() }()
	ra, ok := file.(io.ReaderAt)
	if !ok {
		return o, fmt.Errorf("%s cannot be read at an offset", name)
	}
	f, err := elf.NewFile(ra)
	if err != nil {
		return o, fmt.Errorf("%s is %w", name, ErrNotELF)
	}
	if err := Header(f, name); err != nil {
		return o, err
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			b := make([]byte, min(p.Filesz, maxName))
			n, _ := p.ReadAt(b, 0)
			o.loader, _, _ = strings.Cut(string(b[:n]), "\x00")
			if o.loader == "" {
				return o, fmt.Errorf("%s names no loader", name)
			}
		}
	}
	if err := o.dynamic(f, path.Dir(name)); err != nil {
		return o, fmt.Errorf("%s: %w", name, err)
	}
	return o, nil
}

// dynamic reads the libraries, their folders and the versions the file asks for.
func (o *object) dynamic(f *elf.File, folder string) error {
	const entrySize = 16 // of the dynamic table, of a version need and of each of its versions
	d, str, err := table(f, elf.SHT_DYNAMIC)
	if err != nil || d == nil {
		return err
	}
	for i := 0; i+entrySize <= len(d); i += entrySize {
		tag, v := elf.DynTag(f.ByteOrder.Uint64(d[i:])), f.ByteOrder.Uint64(d[i+8:]) //nolint:gosec // a tag
		switch tag {
		case elf.DT_NULL:
			i = len(d)
		case elf.DT_NEEDED:
			if len(o.needed) == maxNeeded {
				return fmt.Errorf("it names over %d libraries", maxNeeded)
			}
			o.needed = append(o.needed, text(str, v))
		case elf.DT_RPATH, elf.DT_RUNPATH:
			for p := range strings.SplitSeq(text(str, v), ":") {
				p = strings.Replace(p, "${ORIGIN}", "$ORIGIN", 1)
				if rest, ok := strings.CutPrefix(p, "$ORIGIN"); ok && len(o.paths) < maxNeeded {
					o.paths = append(o.paths, path.Join(folder, rest))
				}
			}
		}
	}
	d, str, err = table(f, elf.SHT_GNU_VERNEED)
	if err != nil {
		return err
	}
	for i, n := 0, 0; i+entrySize <= len(d) && n < maxNeeded; n++ {
		lib := text(str, uint64(f.ByteOrder.Uint32(d[i+4:])))
		for j, c := i+int(f.ByteOrder.Uint32(d[i+8:])), 0; j+entrySize <= len(d) && c < maxNeeded; c++ {
			o.versions[lib] = append(o.versions[lib], text(str, uint64(f.ByteOrder.Uint32(d[j+8:]))))
			next := int(f.ByteOrder.Uint32(d[j+12:]))
			if next == 0 {
				break
			}
			j += next
		}
		next := int(f.ByteOrder.Uint32(d[i+12:]))
		if next == 0 {
			break
		}
		i += next
	}
	return nil
}

// table is a section's bytes and the strings it refers to; nil when the file has none.
func table(f *elf.File, typ elf.SectionType) ([]byte, io.ReaderAt, error) {
	s := f.SectionByType(typ)
	if s == nil || s.Size == 0 {
		return nil, nil, nil
	}
	if int(s.Link) >= len(f.Sections) || s.Size > maxDynamic {
		return nil, nil, errors.New("a damaged table of libraries")
	}
	str := f.Sections[s.Link]
	if (s.Flags|str.Flags)&elf.SHF_COMPRESSED != 0 || s.ReaderAt == nil || str.ReaderAt == nil {
		return nil, nil, errors.New("a compressed table of libraries")
	}
	b := make([]byte, s.Size)
	if _, err := s.ReadAt(b, 0); err != nil {
		return nil, nil, errors.New("a damaged table of libraries")
	}
	return b, str, nil
}

// text is the string at off.
func text(r io.ReaderAt, off uint64) string {
	if off > 1<<40 { // no file is so large; ReadAt takes a signed offset
		return ""
	}
	b := make([]byte, maxName)
	n, _ := r.ReadAt(b, int64(off)) //nolint:gosec // bounded above
	s, _, _ := strings.Cut(string(b[:n]), "\x00")
	return s
}
