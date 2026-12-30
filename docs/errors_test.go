package docs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Where a studio's codes are written. What is left out holds none: generated code, and the sandbox's system calls.
var (
	codeFolders = []string{"agent", "cli", "dev/platform", "framework", "launcher", "sdk/go"}
	noCodes     = []string{"agent/natsapi", "launcher/sandbox", "launcher/hostile", "launcher/internal"}
	webFolder   = "sdk/web/src"
	unityFolder = "sdk/unity/Runtime"
)

// notCodes are snake case strings that are no code a studio sees.
var notCodes = []string{
	"late_join",                // how a ticket joined
	"no_answer",                // the agent to the platform: a kick was not confirmed; the studio reads it in words
	"not_alone", "not_started", // the agent to the platform: why a match's end was refused; the studio reads match_not_alone, or to try again
	"match_score", "match_wins", // where a leaderboard's scores come from
	"window_s", "max_players", // of a match's policy
	"not_clean",    // a server given back between two games was not empty: it gets no other, and FluxArena sees to it
	"other_tenant", // a match came for the game that a server had before: FluxArena finds it another server
}

var (
	snake = regexp.MustCompile(`^[a-z]+(_[a-z0-9]+)+$`)
	// reasons is how the comment of a group of codes starts, so one-word codes are found too.
	reasons     = regexp.MustCompile(`^(The reasons|The rules a bundle|Why a |\w+ is (the reason|why) )`)
	unityErrors = regexp.MustCompile(`new (?:ConnectException\(|ArenaException\(0, )"([a-z_]+)"`)
	webErrors   = regexp.MustCompile(`new ConnectError\("([a-z_]+)"|"([a-z]+(?:_[a-z]+)+)"`)
)

// TestErrorCodes (arena plan P2.10 T36): every code this repository's code answers is on errors.md. A new one fails here
// until its cause and fix are written.
func TestErrorCodes(t *testing.T) {
	found := map[string]string{} // the code and where it is
	for _, dir := range codeFolders {
		walk(t, dir, ".go", func(path string) { goCodes(t, path, found) })
	}
	walk(t, webFolder, ".ts", func(path string) {
		b, err := os.ReadFile(path) //nolint:gosec // this repository's own source
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range webErrors.FindAllStringSubmatch(string(b), -1) {
			found[m[1]+m[2]] = path
		}
	})
	walk(t, unityFolder, ".cs", func(path string) {
		b, err := os.ReadFile(path) //nolint:gosec // this repository's own source
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range unityErrors.FindAllStringSubmatch(string(b), -1) {
			found[m[1]] = path
		}
	})
	for _, known := range []string{"bad_entry", "full", "crashed", "no_usable_transport", "wrong_certificate", "unsupported_contract", "dot-dot"} {
		if found[known] == "" {
			t.Errorf("%s is not found in the code: the search is broken", known)
		}
	}
	page := ErrorCodes()
	for code, path := range found {
		if !page[code] && !slices.Contains(notCodes, code) {
			t.Errorf("%s (%s) is not in docs/errors.md: add its cause and fix, or list it in notCodes when no studio sees it", code, path)
		}
	}
}

func walk(t *testing.T, dir, ext string, f func(path string)) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join("..", dir), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(filepath.ToSlash(p), "../")
		if d.IsDir() && slices.Contains(noCodes, rel) {
			return fs.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ext) && !strings.HasSuffix(p, "_test.go") {
			f(p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// goCodes adds a file's snake case strings, and every string of a group of constants whose comment says it holds reasons.
func goCodes(t *testing.T, path string, found map[string]string) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	all := false
	add := func(n ast.Node) bool {
		if _, ok := n.(*ast.ImportSpec); ok {
			return false
		}
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
			if s, err := strconv.Unquote(l.Value); err == nil && (all || snake.MatchString(s)) {
				found[s] = path
			}
		}
		return true
	}
	for _, d := range file.Decls {
		g, ok := d.(*ast.GenDecl)
		all = ok && g.Tok == token.CONST && reasons.MatchString(g.Doc.Text())
		ast.Inspect(d, add)
	}
}
