package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// Caps are the caller's limits on what one bundle may unpack to (arena plan P2.8 D6: `bundle.maxFiles`,
// `bundle.maxUnpackedBytes`). The agent takes them from the slot's config; both must be positive.
type Caps struct {
	MaxFiles         int
	MaxUnpackedBytes int64
}

// Sink receives a bundle's entries as Read checks them, folders before what they hold. Nothing it receives is
// trusted until Read returns nil: a later entry, the counts or the bytes after the archive may still refuse the
// bundle, so a sink writes into a place that is thrown away on an error.
type Sink interface {
	// Dir is a folder, mode 0755.
	Dir(name string) error
	// File is a regular file of size bytes, mode 0755 or 0644; r yields exactly size bytes.
	File(name string, mode fs.FileMode, size int64, r io.Reader) error
}

// Modes are reduced to these (D3): executable by anyone or by no one, writable by the owner only, nothing else.
const (
	ModeDir  fs.FileMode = 0o755
	ModeExec fs.FileMode = 0o755
	ModeFile fs.FileMode = 0o644
)

func reduceMode(m int64) fs.FileMode {
	if m&0o111 != 0 {
		return ModeExec
	}
	return ModeFile
}

// Read checks a bundle from r against the format and caps and hands its entries to sink (nil: checked only). It
// returns the manifest when every rule holds, else an *Error, or the sink's own error.
func Read(r io.Reader, caps Caps, sink Sink) (Manifest, error) {
	if caps.MaxFiles <= 0 || caps.MaxUnpackedBytes <= 0 {
		return Manifest{}, errors.New("bundle: caps must be positive")
	}
	if sink == nil {
		sink = discard{}
	}
	// gzip reads through br, which is an io.ByteReader, so it reads no further than its member's end and br
	// still holds whatever follows.
	br := bufio.NewReader(r)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return Manifest{}, refuse(RuleGzip, "", "%v", err)
	}
	zr.Multistream(false)
	// The decompressed stream is capped: the files' bytes, a header allowance per entry, the manifest, the padding.
	limit := caps.MaxUnpackedBytes + int64(caps.MaxFiles+4)*headerAllowance + maxManifestBytes + maxPadding
	lz := &capReader{r: zr, left: limit}
	tr := tar.NewReader(lz)
	rd := reader{caps: caps, sink: sink, seen: map[string]bool{}}
	m, err := rd.read(tr)
	if err != nil {
		if lz.over {
			return m, refuse(RuleCapBytes, "", "more than %d bytes decompressed", limit)
		}
		return m, err
	}
	if err := trailer(lz, br); err != nil {
		if lz.over {
			return m, refuse(RuleCapBytes, "", "more than %d bytes decompressed", limit)
		}
		return m, err
	}
	return m, nil
}

type reader struct {
	caps  Caps
	sink  Sink
	seen  map[string]bool // name → is a folder
	files int
	bytes int64
}

func tarErr(err error) error {
	if errors.Is(err, gzip.ErrChecksum) || errors.Is(err, gzip.ErrHeader) {
		return refuse(RuleGzip, "", "%v", err)
	}
	return refuse(RuleTar, "", "%v", err)
}

// next is tar.Reader.Next, with Go's own refusal of insecure names left to checkName.
func next(tr *tar.Reader) (*tar.Header, error) {
	h, err := tr.Next()
	if errors.Is(err, tar.ErrInsecurePath) && h != nil {
		return h, nil
	}
	return h, err
}

func (rd *reader) read(tr *tar.Reader) (Manifest, error) {
	h, err := next(tr)
	if err != nil {
		if err == io.EOF {
			return Manifest{}, refuse(RuleManifestFirst, "", "the archive is empty")
		}
		return Manifest{}, tarErr(err)
	}
	if h.Name != ManifestName || h.Typeflag != tar.TypeReg {
		return Manifest{}, refuse(RuleManifestFirst, h.Name, "the first entry must be the file %s", ManifestName)
	}
	if h.Size > maxManifestBytes {
		return Manifest{}, refuse(RuleManifestSize, h.Name, "%d bytes, at most %d", h.Size, maxManifestBytes)
	}
	b, err := io.ReadAll(tr)
	if err != nil {
		return Manifest{}, tarErr(err)
	}
	m, err := ParseManifest(b)
	if err != nil {
		return m, err
	}
	if m.Files > rd.caps.MaxFiles {
		return m, refuse(RuleCapFiles, "", "the manifest declares %d entries, the cap is %d", m.Files, rd.caps.MaxFiles)
	}
	if m.UnpackedBytes > rd.caps.MaxUnpackedBytes {
		return m, refuse(RuleCapBytes, "", "the manifest declares %d bytes, the cap is %d", m.UnpackedBytes, rd.caps.MaxUnpackedBytes)
	}
	rd.seen[ManifestName] = false
	for {
		h, err := next(tr)
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, tarErr(err)
		}
		if err := rd.entry(&m, tr, h); err != nil {
			return m, err
		}
	}
	if rd.files != m.Files || rd.bytes != m.UnpackedBytes {
		return m, refuse(RuleCountMismatch, "", "%d entries and %d bytes, the manifest says %d and %d", rd.files, rd.bytes, m.Files, m.UnpackedBytes)
	}
	if isDir, ok := rd.seen[m.Entry]; !ok || isDir || m.Entry == ManifestName {
		return m, refuse(RuleEntryMissing, m.Entry, "not a file of the bundle")
	}
	return m, nil
}

func (rd *reader) entry(m *Manifest, tr *tar.Reader, h *tar.Header) error {
	name := h.Name
	switch h.Typeflag {
	case tar.TypeReg:
	case tar.TypeDir:
		name = strings.TrimSuffix(name, "/")
	case tar.TypeSymlink, tar.TypeLink:
		return refuse(RuleLink, h.Name, "links are not allowed")
	case tar.TypeGNUSparse:
		return refuse(RuleSparse, h.Name, "")
	default:
		return refuse(RuleSpecial, h.Name, "type %q is neither a file nor a folder", h.Typeflag)
	}
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return refuse(RuleSparse, h.Name, "")
		}
	}
	if h.Linkname != "" {
		return refuse(RuleLink, h.Name, "a link name on a %s", map[bool]string{true: "folder", false: "file"}[h.Typeflag == tar.TypeDir])
	}
	if err := checkName(name); err != nil {
		return err
	}
	if _, dup := rd.seen[name]; dup {
		return refuse(RuleDuplicate, name, "")
	}
	if dir := path.Dir(name); dir != "." {
		if isDir, ok := rd.seen[dir]; !ok || !isDir {
			return refuse(RuleNoParent, name, "its folder %q is not declared before it", dir)
		}
	}
	rd.files++
	if rd.files > m.Files {
		return refuse(RuleTooManyFiles, name, "more than the manifest's %d entries", m.Files)
	}
	isDir := h.Typeflag == tar.TypeDir
	rd.seen[name] = isDir
	if isDir {
		if h.Size != 0 {
			return refuse(RuleDirSize, name, "%d bytes", h.Size)
		}
		return rd.sink.Dir(name)
	}
	rd.bytes += h.Size
	if rd.bytes > m.UnpackedBytes {
		return refuse(RuleTooManyBytes, name, "more than the manifest's %d bytes", m.UnpackedBytes)
	}
	cr := &countReader{r: io.LimitReader(tr, h.Size)}
	if err := rd.sink.File(name, reduceMode(h.Mode), h.Size, cr); err != nil {
		var be *Error
		if errors.As(err, &be) {
			return err
		}
		if cr.err != nil {
			return tarErr(cr.err)
		}
		return err
	}
	// Whatever the sink left unread is read here, so a truncated file is found whatever the sink does.
	if _, err := io.Copy(io.Discard, cr); err != nil {
		return tarErr(err)
	}
	if cr.n != h.Size {
		return refuse(RuleTar, name, "%d of %d bytes", cr.n, h.Size)
	}
	return nil
}

// trailer accepts only zero padding after the archive's end, then the gzip member's end, then nothing at all.
func trailer(lz io.Reader, br *bufio.Reader) error {
	var buf [4096]byte
	total := 0
	for {
		n, err := lz.Read(buf[:])
		total += n
		if n > 0 && (total > maxPadding || !bytes.Equal(buf[:n], make([]byte, n))) {
			return refuse(RuleTrailing, "", "data after the archive's end")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return tarErr(err)
		}
	}
	if _, err := br.ReadByte(); err != io.EOF {
		return refuse(RuleTrailing, "", "data after the gzip member")
	}
	return nil
}

type capReader struct {
	r    io.Reader
	left int64
	over bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		c.over = true
		return 0, errors.New("decompressed stream over its cap")
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

type countReader struct {
	r   io.Reader
	n   int64
	err error
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

type discard struct{}

func (discard) Dir(string) error { return nil }
func (discard) File(_ string, _ fs.FileMode, _ int64, r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	return err
}

// Extract reads a bundle into dir, which must be empty, through dir's handle, so no entry can reach outside it. On
// an error dir holds part of the bundle and is the caller's to remove (the agent unpacks into a temporary folder
// and renames it only when Extract returns nil, arena plan P2.8 D13).
func Extract(r io.Reader, caps Caps, dir *os.Root) (Manifest, error) {
	return Read(r, caps, rootSink{dir})
}

type rootSink struct{ root *os.Root }

func (s rootSink) Dir(name string) error {
	if err := s.root.Mkdir(name, ModeDir); err != nil {
		return err
	}
	return s.root.Chmod(name, ModeDir)
}

func (s rootSink) File(name string, mode fs.FileMode, _ int64, r io.Reader) error {
	f, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
