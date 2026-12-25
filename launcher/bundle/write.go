package bundle

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"time"
)

// Write writes a bundle of every file and folder in src to w, with m's runtime, runtimeApi, entry, args and tool;
// it fills in Format, Files and UnpackedBytes and returns the manifest it wrote. The output depends only on the
// names, contents and executable bits of src's files, so the same sources give the same bytes, and the same SHA-256
// (arena plan P2.8 T12's /reproducible): entries are in lexical order, with no times, owners or other modes. The entry is
// executable whatever its file's mode, which Windows does not keep: the launcher could not start it otherwise.
// A link or any other entry that is not a file or folder in src is refused, as are names the reader would refuse.
func Write(w io.Writer, m Manifest, src fs.FS) (Manifest, error) {
	type item struct {
		name string
		dir  bool
		mode fs.FileMode
		size int64
	}
	var items []item
	m.Format, m.Files, m.UnpackedBytes = FormatVersion, 0, 0
	err := fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if p == ManifestName {
			return fmt.Errorf("bundle: %s is the manifest's name; the sources may not hold a file of that name", p)
		}
		if e := checkName(p); e != nil {
			return fmt.Errorf("bundle: %s: %w", p, e)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			items = append(items, item{name: p, dir: true, mode: ModeDir})
		case info.Mode().IsRegular():
			mode := reduceMode(int64(info.Mode().Perm()))
			if p == m.Entry {
				mode = ModeExec
			}
			items = append(items, item{name: p, mode: mode, size: info.Size()})
			m.UnpackedBytes += info.Size()
		default:
			return fmt.Errorf("bundle: %s is a %s, not a file or folder", p, info.Mode().Type())
		}
		m.Files++
		return nil
	})
	if err != nil {
		return m, err
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	found := false
	for _, it := range items {
		found = found || (it.name == m.Entry && !it.dir)
	}
	if !found {
		return m, fmt.Errorf("bundle: the entry %q is not a file of the sources", m.Entry)
	}
	manifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	manifest = append(manifest, '\n')

	zw, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return m, err
	}
	tw := tar.NewWriter(zw)
	epoch := time.Unix(0, 0)
	hdr := func(name string, typ byte, mode fs.FileMode, size int64) *tar.Header {
		return &tar.Header{Typeflag: typ, Name: name, Mode: int64(mode), Size: size, ModTime: epoch}
	}
	if err := tw.WriteHeader(hdr(ManifestName, tar.TypeReg, ModeFile, int64(len(manifest)))); err != nil {
		return m, err
	}
	if _, err := tw.Write(manifest); err != nil {
		return m, err
	}
	for _, it := range items {
		if it.dir {
			if err := tw.WriteHeader(hdr(it.name+"/", tar.TypeDir, ModeDir, 0)); err != nil {
				return m, err
			}
			continue
		}
		if err := tw.WriteHeader(hdr(it.name, tar.TypeReg, it.mode, it.size)); err != nil {
			return m, err
		}
		if err := copyFile(tw, src, it.name, it.size); err != nil {
			return m, err
		}
	}
	if err := tw.Close(); err != nil {
		return m, err
	}
	return m, zw.Close()
}

// copyFile copies exactly size bytes of name, and fails if the file changed size since it was listed.
func copyFile(w io.Writer, src fs.FS, name string, size int64) error {
	f, err := src.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	n, err := io.Copy(w, io.LimitReader(f, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("bundle: %s changed while it was written (%d bytes, listed with %d)", name, n, size)
	}
	return nil
}
