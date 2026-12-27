// Package nativetest makes the headers of native programs for the tests of launcher/native, the launcher and `arena
// build`: files that ask for any machine, loader, library and version, which no compiler here would make. They do not run.
package nativetest

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"maps"
	"slices"
)

// Program is what the file says of itself; its zero value is a static linux/amd64 program.
type Program struct {
	Machine elf.Machine // amd64 when 0
	Loader  string
	Needed  []string
	RunPath string
	// Versions are the symbol versions asked of each library.
	Versions map[string][]string
}

// ELF is the file.
func (p Program) ELF() []byte {
	le := binary.LittleEndian
	if p.Machine == 0 {
		p.Machine = elf.EM_X86_64
	}
	str := []byte{0}
	add := func(s string) uint64 {
		at := len(str)
		str = append(append(str, s...), 0)
		return uint64(at) //nolint:gosec // a small file
	}
	var dyn []byte
	tag := func(t elf.DynTag, v uint64) { dyn = le.AppendUint64(le.AppendUint64(dyn, uint64(t)), v) } //nolint:gosec // a tag
	for _, n := range p.Needed {
		tag(elf.DT_NEEDED, add(n))
	}
	if p.RunPath != "" {
		tag(elf.DT_RUNPATH, add(p.RunPath))
	}
	tag(elf.DT_NULL, 0)
	var need []byte
	libs := slices.Sorted(maps.Keys(p.Versions))
	for i, lib := range libs {
		vs := p.Versions[lib]
		next := uint32(16 + 16*len(vs)) //nolint:gosec // a small file
		if i == len(libs)-1 {
			next = 0
		}
		need = le.AppendUint16(le.AppendUint16(need, 1), uint16(len(vs)))                          //nolint:gosec // a few
		need = le.AppendUint32(le.AppendUint32(le.AppendUint32(need, uint32(add(lib))), 16), next) //nolint:gosec // a small file
		for j, v := range vs {
			next := uint32(16)
			if j == len(vs)-1 {
				next = 0
			}
			need = le.AppendUint32(le.AppendUint32(need, 0), 0)
			need = le.AppendUint32(le.AppendUint32(need, uint32(add(v))), next) //nolint:gosec // a small file
		}
	}
	loader := append([]byte(p.Loader), 0)

	const head, prog, section = 64, 56, 64
	at := uint64(head)
	progs := 0
	if p.Loader != "" {
		progs, at = 1, at+prog
	}
	place := func(b []byte) uint64 { off := at; at += uint64(len(b)); return off }
	loaderAt, strAt, dynAt, needAt := place(loader), place(str), place(dyn), place(need)

	var w bytes.Buffer
	put := func(v any) { _ = binary.Write(&w, le, v) }
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(p.Machine), Version: 1, Ehsize: head, Phentsize: prog,
		Phnum: uint16(progs), Shoff: at, Shentsize: section, Shnum: 4, Shstrndx: 1} //nolint:gosec // 0 or 1
	copy(h.Ident[:], "\x7fELF\x02\x01\x01")
	if progs > 0 {
		h.Phoff = head
	}
	put(h)
	if progs > 0 {
		put(elf.Prog64{Type: uint32(elf.PT_INTERP), Off: loaderAt, Filesz: uint64(len(loader)), Memsz: uint64(len(loader))})
	}
	for _, b := range [][]byte{loader, str, dyn, need} {
		w.Write(b)
	}
	put(elf.Section64{})
	put(elf.Section64{Type: uint32(elf.SHT_STRTAB), Off: strAt, Size: uint64(len(str))})
	put(elf.Section64{Type: uint32(elf.SHT_DYNAMIC), Off: dynAt, Size: uint64(len(dyn)), Link: 1})
	put(elf.Section64{Type: uint32(elf.SHT_GNU_VERNEED), Off: needAt, Size: uint64(len(need)), Link: 1})
	return w.Bytes()
}
