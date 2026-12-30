package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/runonflux/arena-oss/contract/conformance"
)

// initCmd runs arena init, and answers its exit code and what it said.
func initCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(t.Context(), append([]string{"init"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

var (
	shBlock = regexp.MustCompile("(?s)```sh\n(.*?)```")
	word    = regexp.MustCompile(`"[^"]*"|\S+`)
)

// commands are the lines of the sh blocks of a page, as words.
func commands(page string) (all [][]string) {
	page = strings.NewReplacer("<prj_...>", "prj_A", "<ck_...>", "ck_1").Replace(page)
	for _, block := range shBlock.FindAllStringSubmatch(page, -1) {
		for line := range strings.Lines(block[1]) {
			var words []string
			for _, w := range word.FindAllString(line, -1) {
				words = append(words, strings.Trim(w, `"`))
			}
			if len(words) > 0 {
				all = append(all, words)
			}
		}
	}
	return all
}

// TestInit (arena plan P2.10 T26): each template makes a game that builds, passes its tests, plays with arena dev and
// deploys as code, by the very commands its README and AGENTS.md give, in a folder outside this repository.
func TestInit(t *testing.T) {
	t.Run("web-game", func(t *testing.T) {
		repo, err := filepath.Abs("..")
		if err != nil {
			t.Fatal(err)
		}
		builds, _, err := goCmd(t.Context(), ".", "0", "env", "GOCACHE") // what was compiled stays where it is
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOCACHE", strings.TrimSpace(string(builds)))
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		t.Chdir(t.TempDir())
		code, out, errOut := initCmd(t, "web-game", "My Game", "--sdk", repo)
		if code != 0 || !strings.Contains(out, "cd \"My Game\"\n") {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		t.Chdir("My Game")
		var pages string
		for _, name := range []string{"README.md", "AGENTS.md"} {
			b, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			pages += string(b)
		}
		if !strings.HasPrefix(pages, "# my-game\n") {
			t.Errorf("the README is of another game: %.60s", pages)
		}
		if b, err := os.ReadFile("CLAUDE.md"); err != nil || string(b) != "@AGENTS.md\n" {
			t.Errorf("CLAUDE.md: %q, %v", b, err)
		}
		ran := map[string]bool{}
		for _, c := range append(commands(pages), []string{"gofmt", "-l", "."}) {
			line := strings.Join(c, " ")
			if ran[line] {
				continue
			}
			ran[line] = true
			t.Run(line, func(t *testing.T) { runs(t, c) })
		}
		for _, want := range []string{"dev", "build", "check", "deploy"} {
			if !slices.ContainsFunc(commands(pages), func(c []string) bool { return c[0] == "arena" && c[1] == want }) {
				t.Errorf("no page shows arena %s", want)
			}
		}
	})
}

// runs runs one command of a page in the current folder.
func runs(t *testing.T, c []string) {
	if c[0] != "arena" {
		out, err := exec.CommandContext(t.Context(), c[0], c[1:]...).CombinedOutput() //nolint:gosec // of our own page
		if err != nil || c[0] == "gofmt" && len(out) > 0 {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	args, want := c[1:], ""
	switch {
	case args[0] == "dev":
		args = append(slices.Clone(args), "--port", "0")
		if !slices.Contains(args, "--exit-after") { // it would play until someone stops it
			args = append(args, "--bots", "2", "--bot-cmd", "go run ./bot -for 2s", "--exit-after", "1", "--timeout", "2m")
		}
		want = "ended after"
	case args[0] == "check":
		path := os.Getenv("PATH")
		fakeDocker(t, "[ \"$1\" = version ] && echo linux; exit 0")
		t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+path)
		was := runSuite
		t.Cleanup(func() { runSuite = was })
		runSuite = func(_ context.Context, o conformance.Options) (*conformance.Report, error) {
			if o.Bundle == "" || o.Matches != 5 || len(o.Ports) != 5 {
				t.Errorf("checked as %+v", o)
			}
			return &conformance.Report{Level: 1}, nil
		}
	case slices.Contains(args, "--web"):
		newWebAPI(t)
		want = "https://duel-ab12c-staging.play.test"
	case args[0] == "deploy":
		s := newStandIn(t)
		t.Setenv("ARENA_TOKEN", "ak_agent_secret")
		t.Setenv("ARENA_API", s.srv.URL)
		want = "bld_1"
	}
	var out, errOut bytes.Buffer
	if code := run(t.Context(), args, &out, &errOut); code != 0 || !strings.Contains(out.String(), want) {
		t.Errorf("exit %d\n%s%s", code, out.String(), errOut.String())
	}
}

// TestInitRefuses: nothing is written over, and nothing is written at all when a name is wrong.
func TestInitRefuses(t *testing.T) {
	was, wasTidy := release, tidy
	t.Cleanup(func() { release, tidy = was, wasTidy })
	release = func() string { return "v0.18.0" }
	tidy = func(context.Context, string) error { return nil }
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("full", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("full/README.md", []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		code int
		says string
	}{
		{[]string{"web-game", "full"}, 1, "is not empty (it has README.md)"},
		{[]string{"web-game", "full/README.md"}, 1, "is no folder"},
		{[]string{"web-game"}, 2, "templates:\n  web-game"},
		{[]string{"chess", "new"}, 2, `no template "chess"`},
		{[]string{"web-game", "new", "more"}, 2, "name a template and a new folder"},
		{[]string{"web-game", "new", "--module", "my game"}, 1, "is no Go module path"},
		{[]string{"web-game", "new", "--module", "a/../b"}, 1, "is no Go module path"},
		{[]string{"web-game", "new", "--sdk", "latest"}, 1, "is no version such as"},
		{[]string{"web-game", "new", "--no-such"}, 2, "no-such"},
	} {
		if code, _, said := initCmd(t, c.args...); code != c.code || !strings.Contains(said, c.says) {
			t.Errorf("%v: exit %d, %s", c.args, code, said)
		}
	}
	if in, err := os.ReadDir("full"); err != nil || len(in) != 1 {
		t.Errorf("the full folder has %v, %v", in, err)
	}
	if b, err := os.ReadFile("full/README.md"); err != nil || string(b) != "mine" {
		t.Errorf("the studio's file: %q, %v", b, err)
	}
	if _, err := os.Stat("new"); !os.IsNotExist(err) {
		t.Errorf("a wrong command left a folder: %v", err)
	}
	release = func() string { return "" }
	if code, _, said := initCmd(t, "web-game", "new"); code != 1 || !strings.Contains(said, "this arena is no release") {
		t.Errorf("no release: exit %d, %s", code, said)
	}
}

// TestInitPins: a game is built on the version that the command is a release of, whatever is newest; an empty folder that
// exists is used, and the module's name is the folder's or the one given.
func TestInitPins(t *testing.T) {
	was, wasTidy := release, tidy
	t.Cleanup(func() { release, tidy = was, wasTidy })
	release = func() string { return "v0.18.0" }
	tidy = func(context.Context, string) error { return nil }
	dir := t.TempDir() // empty
	if code, out, said := initCmd(t, "--module", "github.com/studio/duel", "web-game", dir); code != 0 || !strings.Contains(out, "on FluxArena v0.18.0") {
		t.Fatalf("exit %d\n%s%s", code, out, said)
	}
	oss, err := os.ReadFile("../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	goLine := regexp.MustCompile(`(?m)^go \S+`).FindString(string(oss))
	want := "module github.com/studio/duel\n\n" + goLine + "\n\nrequire github.com/runonflux/arena-oss v0.18.0\n"
	if b, err := os.ReadFile(filepath.Join(dir, "go.mod")); err != nil || string(b) != want {
		t.Errorf("go.mod %q, %v; want %q", b, err, want)
	}
	b, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || !strings.Contains(string(b), `"github.com/studio/duel/game"`) {
		t.Errorf("main.go: %v\n%s", err, b)
	}
}

// TestInitOnWindows: what depends on the system is right for a Windows folder. The files themselves are written by
// windows-check.yml, on Windows.
func TestInitOnWindows(t *testing.T) {
	for dir, want := range map[string]string{`C:\Games\My Game`: "my-game", `C:\Games\duel_2\`: "duel-2", "/home/x/Space  Race!": "space-race",
		`\\server\share\Dots`: "dots", `C:\ゲーム`: "my-game", "/": "my-game"} {
		if got := gameName(dir); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
	for _, c := range [][3]string{{`C:\Users\Ann Lee\bin\arena.exe`, "windows", `& "C:\Users\Ann Lee\bin\arena.exe"`},
		{`C:\bin\arena.exe`, "windows", `C:\bin\arena.exe`}, {"/opt/my tools/arena", "linux", `"/opt/my tools/arena"`}} {
		if got := program(c[0], c[1]); got != c[2] {
			t.Errorf("%s on %s: %s", c[0], c[1], got)
		}
	}
	if runtime.GOOS != "windows" && strings.HasPrefix(called(runtime.GOOS), "&") {
		t.Error("a PowerShell call on " + runtime.GOOS)
	}
}
