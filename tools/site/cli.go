package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// command is one form of an arena command, as the CLI prints it.
type command struct {
	title string
	ask   []string // the arguments that make it print its flags
	about string
}

// commands are the CLI's, in the order a game meets them. The CLI's usage must name no other (cliReference).
var commands = []command{
	{"arena init", []string{"init", "-h"}, "Makes a new game's folder from a template: a server, a page, a bot and tests that work. `web-game` is the one template so far. Guide: [Make the server](../docs/ai-agents.md#2-make-the-server)."},
	{"arena dev", []string{"dev", "-h"}, "Runs a game's server on your computer with a stand-in for FluxArena, and opens players in browser tabs. It needs no account and no Docker. Guide: [Your game on your own computer](../docs/arena-dev.md)."},
	{"arena build", []string{"build", "-h"}, "Compiles a Go server for FluxArena's machines, or checks a Linux server that your own tools built, and packs it into one `.arenabundle` file. Guide: [Code or image](../docs/deploy.md#code-or-image)."},
	{"arena check", []string{"check", "-h"}, "Plays test matches with your server code in Docker, as FluxArena does before a release, and says what does not pass. Guide: [Check it first](../docs/deploy.md#check-it-first)."},
	{"arena deploy", []string{"deploy", "-h"}, "Adds a build of your game: your server's code with `--upload`, or an image in your registry with `--image`. It releases nothing. An [`arena.toml`](../docs/deploy.md#keep-the-settings-in-arenatoml) keeps its flags. Guide: [Deploying your game server](../docs/deploy.md)."},
	{"arena deploy --web", []string{"deploy", "--web", "x", "-h"}, "Uploads a browser game's files and publishes them on the game's own link. Guide: [Your browser game](../docs/deploy.md#your-browser-game)."},
	{"arena release", []string{"release", "-h"}, "Releases a build to staging or production, or goes back to an earlier one. Guide: [Release it](../docs/deploy.md#release-it)."},
	{"arena contract test", []string{"contract", "test", "-h"}, "Checks a server image against the Arena Contract in Docker, and says which level it passes. Guide: [Test it on your machine](../docs/game-server.md#test-it-on-your-machine)."},
}

// variables are what the CLI reads from the environment; TestCLIReference finds each in the CLI's source.
var variables = [][2]string{
	{"ARENA_TOKEN", "The token `arena deploy` and `arena release` act with: a member's or an AI agent's. There is no flag for it, so that it stays out of your shell's history"},
	{"ARENA_API", "The API's address, as `--api`"},
	{"ARENA_PROJECT", "The game's ID, as `--project`; it wins over `arena.toml`"},
	{"ARENA_IMAGES", "The repository of FluxArena's images, as `--images` of `arena check`"},
	{"ARENA_MOCKAGENT_IMAGE", "The mock agent's image, as `--agent-image` of `arena contract test`"},
}

// cliReference is the page of the CLI: what it prints about itself, built from the checkout at root.
func cliReference(root string) (string, error) {
	tmp, err := os.MkdirTemp("", "arena-docs")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	arena := filepath.Join(tmp, "arena")
	build := exec.Command("go", "build", "-o", arena, "./cli") //nolint:gosec // this repository's
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build ./cli: %w\n%s", err, out)
	}
	usage := usages(ask(arena))
	var b strings.Builder
	b.WriteString("# The arena CLI\n\nEvery command of `arena` with its flags, as `arena <command> -h` prints them.\n\n" +
		"Install it with Go, in the version [`go.mod`](../go.mod) names or newer: [how](../docs/ai-agents.md#2-make-the-server). " +
		"Flags may be written with one dash or two. A command exits with 0 when all went well, 1 when the work failed, and 2 when it was " +
		"called wrongly or could not start; [what its messages mean](../docs/errors.md#the-arena-cli).\n")
	for _, c := range commands {
		name := strings.TrimPrefix(c.title, "arena ")
		forms := usage[name]
		delete(usage, name)
		flags := readFlags(ask(arena, c.ask...))
		if len(forms) == 0 || len(flags) == 0 {
			return "", fmt.Errorf("%s prints no usage, or no flag", c.title)
		}
		fmt.Fprintf(&b, "\n## %s\n\n%s\n\n```usage\n%s\n```\n\n| Flag | What |\n| --- | --- |\n", c.title, c.about, strings.Join(forms, "\n"))
		for _, f := range flags {
			fmt.Fprintf(&b, "| `%s` | %s |\n", cell(f[0]), cell(sentence(f[1])))
		}
	}
	for form := range usage {
		return "", fmt.Errorf("the command %q is new: describe it in tools/site/cli.go", form)
	}
	b.WriteString("\n## Environment variables\n\n| Variable | What |\n| --- | --- |\n")
	for _, v := range variables {
		fmt.Fprintf(&b, "| `%s` | %s |\n", v[0], v[1])
	}
	return b.String(), nil
}

// ask runs the CLI with nothing of this shell's environment: a flag's default may be a variable's value.
func ask(arena string, args ...string) string {
	cmd := exec.Command(arena, args...) //nolint:gosec // built above
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir()}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		return err.Error()
	}
	return out.String() // -h and no command at all exit with 2
}

var aUsage = regexp.MustCompile(`^(?:usage: |       )arena ([a-z]+(?: test| --web)?)`)

// usages are the forms of each command, from what the CLI prints when it is given none.
func usages(text string) map[string][]string {
	found := map[string][]string{}
	name := ""
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\n")
		if m := aUsage.FindStringSubmatch(line); m != nil {
			name = m[1]
			found[name] = append(found[name], strings.TrimSpace(strings.TrimPrefix(line, "usage: ")))
			continue
		}
		if forms := found[name]; len(forms) > 0 && strings.HasPrefix(line, "        ") { // it goes on
			forms[len(forms)-1] += " " + strings.TrimSpace(line)
			continue
		}
		name = "" // a note, such as what [build settings] are: the flags below have it
	}
	return found
}

var aFlag = regexp.MustCompile(`^  -([a-z][a-z-]*)(?: (\S+))?(?:\t(.*))?$`)

// readFlags reads what Go's flag package prints for -h: each flag with its kind of value, and what it does.
func readFlags(help string) (flags [][2]string) {
	for line := range strings.Lines(help) {
		line = strings.TrimRight(line, "\n")
		if m := aFlag.FindStringSubmatch(line); m != nil {
			dashes := "--"
			if len(m[1]) == 1 {
				dashes = "-"
			}
			name := dashes + m[1]
			if m[2] != "" {
				name += " <" + m[2] + ">"
			}
			flags = append(flags, [2]string{name, m[3]})
		} else if n := len(flags); n > 0 && strings.HasPrefix(line, "    \t") {
			flags[n-1][1] = strings.TrimSpace(flags[n-1][1] + " " + strings.TrimSpace(line))
		}
	}
	return flags
}

var literal = regexp.MustCompile("`[^`]*`|<[^<>]*>(?:[\\[:<][^ ,]*)?|--[a-z][a-z-]*(?:=[^ ,]+)?|\\bARENA_[A-Z_]+|\\bKEY=VALUE|(?:webtransport|ws):/[a-z]+|\\btcp-tls\\b")

// sentence starts a flag's description with a capital, and shows what is typed as it stands, such as <values> and other flags, as code.
func sentence(s string) string {
	s = literal.ReplaceAllStringFunc(s, func(m string) string { return "`" + strings.Trim(m, "`") + "`" })
	if s != "" && s[0] >= 'a' && s[0] <= 'z' && !strings.HasPrefix(s, "arena ") {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}

// cell makes a text fit a table's cell.
func cell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", `\|`)
}
