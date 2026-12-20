// Package bundle writes and reads a FluxArena code bundle (arena plan P2.8 D3, D25): the file `arena build` makes,
// `artifacts` stores as bytes and the agent unpacks beside a game on a Flux node.
//
// A bundle is one gzip member holding one tar archive. Its first entry is the manifest, arena-bundle.json; after it
// come regular files and folders only, each folder before what it holds. A version is named by the SHA-256 of the
// bundle's bytes, which this package does not compute: the caller hashes what it reads or writes.
//
// The reader faces hostile input (arena plan P2.8 TM9): it is a stream with caps, it never follows or makes a link,
// and it refuses every entry that is not a plain file or folder with a clean relative name. Its refusals are *Error
// values naming the rule that was broken, so the agent can report bad_bundle with the rule.
package bundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Format limits (arena plan P2.8 D25). They are part of the format, not tunables: a bundle that keeps them is read
// the same everywhere. The caller's caps (Caps) are the tunables.
const (
	// FormatVersion is the manifest's format this package writes and reads.
	FormatVersion = 1
	// ManifestName is the first entry of every bundle.
	ManifestName = "arena-bundle.json"
	// Extension is the file name extension `arena build` gives a bundle.
	Extension = ".arenabundle"

	maxManifestBytes  = 64 << 10 // the manifest is a few hundred bytes; 64 KiB leaves room for args
	maxComponentBytes = 255      // NAME_MAX on Linux
	maxPathBytes      = 4096     // PATH_MAX on Linux
	maxArgs           = 64       // arguments in the manifest
	maxArgBytes       = 1024     // bytes in one argument
	maxRuntimeAPI     = 1 << 16  // a sanity bound on runtimeApi
	// headerAllowance is the tar overhead allowed per entry on top of the files' bytes when the decompressed stream
	// is capped: a 512-byte header plus a PAX record for a long name, rounded up.
	headerAllowance = 8 << 10
	// maxPadding is the zero padding accepted after the archive's end (GNU tar pads to 10 KiB records).
	maxPadding = 64 << 10
)

// The runtimes a bundle may name (arena plan P2.8 F8).
const (
	RuntimeGo     = "go"
	RuntimeTS     = "ts"
	RuntimeNative = "native"
)

// Manifest is arena-bundle.json (arena plan P2.8 D3, D25).
type Manifest struct {
	// Format is FormatVersion.
	Format int `json:"format"`
	// Runtime is go, ts or native.
	Runtime string `json:"runtime"`
	// RuntimeAPI is the major version of what the bundle relies on in its runtime image (D8).
	RuntimeAPI int `json:"runtimeApi"`
	// Entry is the path, inside the bundle, of what the launcher starts.
	Entry string `json:"entry"`
	// Args are the entry's arguments.
	Args []string `json:"args,omitempty"`
	// Files is the number of entries after the manifest: files and folders.
	Files int `json:"files"`
	// UnpackedBytes is the sum of the files' sizes.
	UnpackedBytes int64 `json:"unpackedBytes"`
	// Tool is what wrote the bundle.
	Tool Tool `json:"tool"`
}

// Tool names what wrote a bundle, for support and audit only.
type Tool struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// The rules a bundle can break: Error.Rule is one of them.
const (
	RuleGzip          = "gzip"               // not one valid gzip member
	RuleTar           = "tar"                // a damaged or truncated tar archive
	RuleManifestFirst = "manifest-first"     // the first entry is not the manifest
	RuleManifestSize  = "manifest-size"      // the manifest is over maxManifestBytes
	RuleManifest      = "manifest"           // the manifest is not valid
	RuleLink          = "link"               // a symbolic or hard link
	RuleSpecial       = "special"            // a device, pipe or other entry that is neither a file nor a folder
	RuleSparse        = "sparse"             // a sparse file
	RuleAbsolute      = "absolute"           // a name starting with /
	RuleDotDot        = "dot-dot"            // a name with a .. component
	RuleName          = "name"               // a name that is not clean, or holds a backslash or control character
	RuleComponent     = "component-too-long" // a name component over 255 bytes
	RulePath          = "path-too-long"      // a name over 4096 bytes
	RuleDuplicate     = "duplicate"          // a name used twice
	RuleNoParent      = "no-parent"          // an entry whose folder was not declared before it
	RuleDirSize       = "dir-size"           // a folder with bytes
	RuleTooManyFiles  = "too-many-files"     // more entries than the manifest says
	RuleTooManyBytes  = "too-many-bytes"     // more bytes than the manifest says
	RuleCountMismatch = "count-mismatch"     // fewer entries or bytes than the manifest says
	RuleEntryMissing  = "entry-missing"      // the manifest's entry is not a file of the bundle
	RuleTrailing      = "trailing-data"      // anything after the archive's end
	RuleCapFiles      = "cap-files"          // more entries than the caller allows
	RuleCapBytes      = "cap-bytes"          // more bytes than the caller allows
)

// Error is a refused bundle: the rule it broke, the entry if there is one, and what was found.
type Error struct {
	Rule   string
	Name   string
	Detail string
}

func (e *Error) Error() string {
	s := "bad bundle: " + e.Rule
	if e.Name != "" {
		s += fmt.Sprintf(" (%q)", e.Name)
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

func refuse(rule, name, format string, a ...any) *Error {
	return &Error{Rule: rule, Name: name, Detail: fmt.Sprintf(format, a...)}
}

var (
	toolNameRe    = regexp.MustCompile(`^[a-z][a-z0-9 ._-]{0,63}$`)
	toolVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
)

// Validate checks a manifest's fields against the format (arena plan P2.8 D3, TM8). It is what `artifacts` checks
// of a declared manifest at createCodeUpload, and what Read checks of the real one.
func (m *Manifest) Validate() error {
	bad := func(format string, a ...any) error { return refuse(RuleManifest, "", format, a...) }
	if m.Format != FormatVersion {
		return bad("format %d is not %d", m.Format, FormatVersion)
	}
	switch m.Runtime {
	case RuntimeGo, RuntimeTS, RuntimeNative:
	default:
		return bad("runtime %q is not go, ts or native", truncate(m.Runtime))
	}
	if m.RuntimeAPI < 1 || m.RuntimeAPI > maxRuntimeAPI {
		return bad("runtimeApi %d is out of range", m.RuntimeAPI)
	}
	if err := checkName(m.Entry); err != nil {
		return bad("entry: %s", err.Rule)
	}
	if m.Entry == ManifestName {
		return bad("entry is the manifest")
	}
	if len(m.Args) > maxArgs {
		return bad("%d args, at most %d", len(m.Args), maxArgs)
	}
	for i, a := range m.Args {
		if len(a) > maxArgBytes || !printable(a) {
			return bad("args[%d] is over %d bytes or holds a control character", i, maxArgBytes)
		}
	}
	if m.Files < 1 {
		return bad("files %d: the entry at least", m.Files)
	}
	if m.UnpackedBytes < 0 {
		return bad("unpackedBytes %d", m.UnpackedBytes)
	}
	if !toolNameRe.MatchString(m.Tool.Name) || !toolVersionRe.MatchString(m.Tool.Version) {
		return bad("tool name or version is not in the allowed characters")
	}
	return nil
}

// ParseManifest decodes and validates a manifest: unknown fields, a second value or trailing bytes are refused.
func ParseManifest(b []byte) (Manifest, error) {
	var m Manifest
	if len(b) > maxManifestBytes {
		return m, refuse(RuleManifestSize, ManifestName, "%d bytes, at most %d", len(b), maxManifestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, refuse(RuleManifest, ManifestName, "%v", err)
	}
	if strings.TrimLeft(string(b[dec.InputOffset():]), " \t\r\n") != "" {
		return m, refuse(RuleManifest, ManifestName, "data after the manifest's object")
	}
	return m, m.Validate()
}

func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

func truncate(s string) string {
	if len(s) > 32 {
		return s[:32] + "…"
	}
	return s
}

// checkName applies the name rules of D3 and D25 to an entry's name, without a folder's trailing slash.
func checkName(n string) *Error {
	switch {
	case n == "":
		return refuse(RuleName, n, "empty")
	case strings.HasPrefix(n, "/"):
		return refuse(RuleAbsolute, n, "")
	case len(n) > maxPathBytes:
		return refuse(RulePath, truncate(n), "%d bytes, at most %d", len(n), maxPathBytes)
	}
	for c := range strings.SplitSeq(n, "/") {
		if c == ".." {
			return refuse(RuleDotDot, n, "")
		}
	}
	if !printable(n) || strings.ContainsRune(n, '\\') {
		return refuse(RuleName, n, "a control character, a backslash or invalid UTF-8")
	}
	for c := range strings.SplitSeq(n, "/") {
		if c == "" || c == "." {
			return refuse(RuleName, n, "not clean")
		}
		if len(c) > maxComponentBytes {
			return refuse(RuleComponent, truncate(n), "a component of %d bytes, at most %d", len(c), maxComponentBytes)
		}
	}
	if path.Clean(n) != n {
		return refuse(RuleName, n, "not clean")
	}
	return nil
}
