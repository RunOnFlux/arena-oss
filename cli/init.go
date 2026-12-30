package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/runonflux/arena-oss/templates"
	"github.com/runonflux/arena-oss/tools"
)

// `arena init <template> <folder>` (arena plan P2.10 T26): a new game from a template, on the version of FluxArena's
// framework and SDKs that this command is a release of. It writes files and runs `go mod tidy`; it calls nothing of FluxArena.

const initUsage = "usage: arena init <template> <new folder> [--module <Go module path>] [--sdk <version or arena-oss checkout>]"

// tidy downloads the modules a new game needs and writes its go.sum, but in tests.
var tidy = func(ctx context.Context, dir string) error {
	cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOWORK=off") // the folder is a module of its own
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go mod tidy: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f := flag.NewFlagSet("arena init", flag.ContinueOnError)
	f.SetOutput(stderr)
	module := f.String("module", "", "the game's Go module path (default example.com/<the folder's name>)")
	sdk := f.String("sdk", "", "the version of FluxArena's framework and SDKs to build on, such as v0.17.1 (default this command's own), or the folder of an arena-oss checkout")
	var names []string // before or after the flags
	for rest := args; ; {
		if err := f.Parse(rest); err != nil {
			return 2
		}
		if f.NArg() == 0 {
			break
		}
		names, rest = append(names, f.Arg(0)), f.Args()[1:]
	}
	wrong := func(what string) int {
		_, _ = fmt.Fprintf(stderr, "arena init: %s\n%s\n%s", what, initUsage, templateList())
		return 2
	}
	if len(names) != 2 {
		return wrong("name a template and a new folder")
	}
	t, ok := templates.Get(names[0])
	if !ok {
		return wrong(fmt.Sprintf("no template %q", names[0]))
	}
	if err := newGame(ctx, t, names[1], *module, *sdk, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "arena init:", err)
		return 1
	}
	return 0
}

func templateList() string {
	var b strings.Builder
	b.WriteString("templates:\n")
	for _, t := range templates.All() {
		_, _ = fmt.Fprintf(&b, "  %-10s %s\n", t.Name, t.About)
	}
	return b.String()
}

// newGame writes the template's files into dir. Whatever could be wrong is found before the first is written.
func newGame(ctx context.Context, t templates.Template, dir, module, sdk string, stdout io.Writer) error {
	if _, err := exec.LookPath("go"); err != nil {
		return errors.New("the Go toolchain (go) is not on PATH: install it from https://go.dev/dl/, open a new shell and try again")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	name := gameName(abs)
	if module == "" {
		module = "example.com/" + name
	}
	if !aModule.MatchString(module) || path.Clean(module) != module || module == templates.Module {
		return fmt.Errorf("--module %q is no Go module path: write one such as example.com/%s", module, name)
	}
	require, version, err := requirement(sdk)
	if err != nil {
		return err
	}
	files, err := t.Files(name, module)
	if err != nil {
		return err
	}
	files = append(files, templates.File{Path: "go.mod", Data: []byte("module " + module + "\n\ngo " + goNeeded() + "\n\n" + require)})
	if err := empty(abs); err != nil {
		return err
	}
	for _, x := range files {
		to := filepath.Join(abs, filepath.FromSlash(x.Path))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil { //nolint:gosec // the studio's own source
			return err
		}
		if err := os.WriteFile(to, x.Data, 0o644); err != nil { //nolint:gosec // the studio's own source
			return err
		}
	}
	_, _ = fmt.Fprintf(stdout, "%s: %d files, a %s on FluxArena %s\n", abs, len(files), t.Name, version)
	if err := tidy(ctx, abs); err != nil {
		return fmt.Errorf("the files are written, but the Go modules they need are not there yet. Run go mod tidy in %s, with a network\n%w", abs, err)
	}
	return next(stdout, dir)
}

// goNeeded is the oldest Go that FluxArena's module builds with, as its go.mod says: the first of the toolchain's series.
func goNeeded() string {
	v := tools.GoVersion()
	return v[:strings.LastIndex(v, ".")] + ".0"
}

// aModule is what a Go module path may be made of, which its imports quote as they are.
var aModule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9_~][A-Za-z0-9._~-]*)*$`)

var notName = regexp.MustCompile(`[^a-z0-9]+`)

// gameName makes a name of a folder's, by either system's separators: C:\Games\My Game is my-game.
func gameName(dir string) string {
	parts := strings.FieldsFunc(dir, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) > 0 {
		if n := strings.Trim(notName.ReplaceAllString(strings.ToLower(parts[len(parts)-1]), "-"), "-"); n != "" {
			return n
		}
	}
	return "my-game"
}

// requirement is go.mod's line for FluxArena's module, and the version in words: the one asked for, else this command's own.
func requirement(sdk string) (line, version string, err error) {
	if sdk == "" {
		if sdk = release(); sdk == "" {
			return "", "", errors.New("this arena is no release, so it has no version for the game to build on: name one with --sdk, " +
				"such as --sdk v0.17.1, or the folder of the arena-oss checkout it was built from")
		}
	}
	if releaseVersion.MatchString(sdk) {
		return "require " + templates.Module + " " + sdk + "\n", sdk, nil
	}
	abs, err := filepath.Abs(sdk)
	if err != nil {
		return "", "", err
	}
	mod, err := os.ReadFile(filepath.Join(abs, "go.mod")) //nolint:gosec // the folder the user named
	if err != nil || !strings.HasPrefix(string(mod), "module "+templates.Module) {
		return "", "", fmt.Errorf("--sdk %q is no version such as v0.17.1, and no arena-oss checkout", sdk)
	}
	return fmt.Sprintf("require %s v0.0.0\n\nreplace %s => %q\n", templates.Module, templates.Module, filepath.ToSlash(abs)), "from " + abs, nil
}

// empty refuses a folder that holds anything, so that no file of the studio's is ever overwritten.
func empty(dir string) error {
	// Asked first: Windows says of a file that is listed that its path does not exist.
	if at, err := os.Stat(dir); err == nil && !at.IsDir() {
		return fmt.Errorf("%s is no folder that can be used: it is a file", dir)
	}
	in, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("%s is no folder that can be used: %w", dir, err)
	case len(in) > 0:
		return fmt.Errorf("%s is not empty (it has %s): name a new folder", dir, in[0].Name())
	}
	return nil
}

// next prints what to do now, each line as it is typed.
func next(stdout io.Writer, dir string) error {
	arena := called(runtime.GOOS)
	_, err := fmt.Fprintf(stdout, `
Go there, and play it in browser tabs: open the address, add two players, and press Play in both.

  cd %[2]s
  %[1]s dev . --page web --late-join

A match of two bots, without a browser:

  %[1]s dev . --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1 --timeout 2m

Then check it (needs Docker) and send it, with a token in ARENA_TOKEN and the API's address in ARENA_API:

  %[1]s check .
  %[1]s deploy --upload . --project <prj_...>
  %[1]s deploy --web web --project <prj_...> --client-key <ck_...> --queue default

README.md says what each file is, and AGENTS.md what an AI agent needs to know.
`, arena, quoted(dir))
	return err
}

// called is how to run this command again from another folder: by its name where that finds it, else by its path.
func called(system string) string {
	exe, err := os.Executable()
	if err != nil || strings.Contains(exe, "go-build") { // go run's, which is gone when it ends
		return "arena"
	}
	if found, err := exec.LookPath("arena"); err == nil {
		a, errA := os.Stat(found)
		b, errB := os.Stat(exe)
		if errA == nil && errB == nil && os.SameFile(a, b) {
			return "arena"
		}
	}
	return program(exe, system)
}

// program is a path as the start of a command. PowerShell takes a quoted one for a text, unless & is before it.
func program(p, system string) string {
	if q := quoted(p); q != p && system == "windows" {
		return "& " + q
	}
	return quoted(p)
}

func quoted(p string) string {
	if strings.ContainsAny(p, " '&()") {
		return `"` + p + `"`
	}
	return p
}
