package docscheck

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const root = "../.."

// repo is this repository, read once, with the arena CLI built from it.
var repo = sync.OnceValues(func() (*Repo, error) {
	dir, err := os.MkdirTemp("", "docscheck")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	arena := filepath.Join(dir, "arena.exe") // any system runs it by this name
	build := exec.Command("go", "build", "-o", arena, "./cli")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build arena: %w\n%s", err, out)
	}
	return Open(root, arena)
})

func open(t *testing.T) *Repo {
	t.Helper()
	r, err := repo()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func read(t *testing.T, path string) Page {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	return Page{path, string(b)}
}

func report(t *testing.T, bad []Problem) {
	t.Helper()
	for _, b := range bad {
		t.Errorf("%s:%d: %s", b.Page, b.Line, b.What)
	}
}

// TestDocsLinks (arena plan P2.10 T22): every link into this repository leads to a file, and to a heading that is there.
func TestDocsLinks(t *testing.T) {
	r := open(t)
	pages, linksOnly := r.Pages()
	links := 0
	for _, path := range append(pages, linksOnly...) {
		p := read(t, path)
		_, l := p.inline()
		links += len(l)
		report(t, r.Links(p))
	}
	if links < 200 {
		t.Errorf("only %d links found: the search is broken", links)
	}
}

// TestDocsNames: every command, flag, file, variable, setting, tool, API path and error code a page names exists.
func TestDocsNames(t *testing.T) {
	r := open(t)
	pages, _ := r.Pages()
	for _, path := range pages {
		report(t, r.Names(read(t, path)))
	}
}

// TestDocsSamples: every sample builds.
func TestDocsSamples(t *testing.T) {
	r := open(t)
	pages, _ := r.Pages()
	for _, path := range pages {
		p := read(t, path)
		blocks, _, _ := p.parse()
		for _, b := range blocks {
			t.Run(fmt.Sprintf("%s:%d-%s", strings.ReplaceAll(path, "/", "."), b.line, b.lang), func(t *testing.T) {
				t.Parallel()
				if err := r.sample(p, b); errors.Is(err, errNoWeb) {
					t.Skip(err)
				} else if err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// TestBrokenPages breaks a page in each way the checks know, one at a time: each is found, on its line, and nothing else.
func TestBrokenPages(t *testing.T) {
	r := open(t)
	links, names, samples := r.Links, r.Names, r.Samples
	for name, c := range map[string]struct {
		check func(Page) []Problem
		text  string
		want  string // what is said; empty: the page is right
	}{
		"right links": {links, "See [deploy](deploy.md#check-it-first), [this](#here), `[x](y.md)`, [it](https://example.com/x),\n" +
			"[ours](https://github.com/RunOnFlux/arena-oss/blob/main/docs/web-sdk.md#keys).\n## Here", ""},
		"no such page":            {links, "See [it](deploi.md).", "there is no docs/deploi.md"},
		"no such folder":          {links, "See [it](../examples/coin).", "there is no examples/coin"},
		"no such heading":         {links, "See [it](deploy.md#check-it-last).", "docs/deploy.md has no such heading"},
		"no such heading here":    {links, "See [it](#there).\n## Here", "this page has no such heading"},
		"ours, outside the pages": {links, "[it](https://github.com/RunOnFlux/arena-oss/blob/main/docs/gone.md)", "there is no docs/gone.md"},
		"a reference":             {links, "See [it][1].\n\n[1]: gone.md", "there is no docs/gone.md"},

		"right names": {names, "`arena dev . --page page`, `--max-match 30m`, `POST /v1/ready`, `ARENA_PORTS`, `create_game`, `framework/slot`,\n" +
			"`examples/coins/main.go`, `main.go`, `version_conflict`, `make gen`, `Slot.Join`, `<my_own_name>`\n" +
			"```sh\nARENA_API=x bin/arena deploy --upload . --project <prj_...> \\\n  --size s && go test ./examples/coins -run TestCoins # why\n```\n" +
			"```http\nPOST <api>/v1/matchmaking/tickets\n```", ""},
		"command":               {names, "Run `arena publish .`", "arena has no command publish"},
		"command in a block":    {names, "```sh\nbin/arena biuld .\n```", "arena has no command biuld"},
		"contract's command":    {names, "Run `arena contract check --image x`", "arena has no command contract check"},
		"flag":                  {names, "Run `arena dev . --pages page`", "arena dev has no flag --pages"},
		"another command's":     {names, "Run `arena build . --page page`", "arena build has no flag --page"},
		"flag by itself":        {names, "With `--uplaod` it goes.", "no arena command has the flag --uplaod"},
		"flag on the next line": {names, "```sh\nbin/arena deploy --upload . \\\n  --sise s\n```", "arena deploy has no flag --sise"},
		"flag on Windows":       {names, "```powershell\nbin\\arena.exe dev . --bot 2\n```", "arena dev has no flag --bot"},
		"a folder too many":     {names, "```sh\nbin/arena deploy . --project <prj_...>\n```", "arena deploy does not take ."},
		"another program":       {names, "```sh\narana dev .\n```", "unknown command arana"},
		"make's target":         {names, "Run `make image-agnet`.", "make has no target image-agnet"},
		"go's folder":           {names, "```sh\ngo test ./examples/coin\n```", "there is no folder examples/coin"},
		"go's test":             {names, "```sh\ngo test ./examples/coins -run TestCoinz\n```", "there is no test TestCoinz"},
		"file":                  {names, "See `examples/coins/mian.go`.", "there is no such file"},
		"folder":                {names, "See `framework/slots`.", "there is no such file"},
		"file by its name":      {names, "See `coinz.js`.", "no file here has this name"},
		"variable":              {names, "Set `ARENA_PORT_LIST`.", "ARENA_PORT_LIST is not in this repository's source"},
		"setting":               {names, "Send `matchesPerServers`.", "matchesPerServers is not in this repository's source"},
		"Go name":               {names, "Call `Slot.JoinPlayer`.", "JoinPlayer is not in this repository's source"},
		"tool":                  {names, "Call `make_game`.", "make_game is not in this repository's source"},
		"module":                {names, "Enable `playerdatas`.", "playerdatas is not in this repository's source"},
		"error code":            {names, "It answers `no_ready_servers`.", "no_ready_servers is not in this repository's source"},
		"API path":              {names, "Call `POST /v1/redy`.", "the API has no such call"},
		"API method":            {names, "```http\nDELETE <api>/v1/matchmaking/tickets\n```", "the API has no such call"},
		"image":                 {names, "Take `arena:mockagent-0.0.1`.", "images/mockagent/VERSION says"},

		"right samples": {samples, "```go\nm, err := s.Join(ctx, a, b, c)\nif slot.Reason(err) == slot.NoMatch {\n\treturn\n}\n```\n" +
			"```js\nimport { Auth } from \"./sdk/index.js\";\nconst auth = new Auth(game);\nawait auth.signIn();\n```\n" +
			"```json\n{\"port\": <public port>, \"more\": [...]}\n```\n```sh\narena dev <folder>\n```\n```text\nanything\n```", ""},
		"a whole program":  {samples, "```go compile\npackage main\n\nfunc main() { undefined() }\n```", "undefined: undefined"},
		"Go that is none":  {samples, "```go\nif x {\n```", "syntax error"},
		"a Go name":        {samples, "```go\nif slot.Reason(err) == slot.NoMatches {\n\treturn\n}\n```", "undefined: slot.NoMatches"},
		"TypeScript":       {samples, "```ts compile\nimport { Auth } from \"@fluxarena/sdk\";\nnew Auth({ api: \"x\" });\n```", "clientKey"},
		"part of a page":   {samples, "```js\nimport { Auth } from \"./sdk/index.js\";\nnew Auth(game).signin();\n```", "signin"},
		"JSON":             {samples, "```json\n{\"a\": 1,}\n```", "invalid character"},
		"arena.toml":       {samples, "```toml\n[build]\nsise = \"s\"\n```", "no setting sise"},
		"a request's JSON": {samples, "```http\nPOST <api>/v1/ready\n\n{\"a\": }\n```", "invalid character"},
		"shell":            {samples, "```sh\nif true; then echo x\n```", "syntax error"},
		"no language":      {samples, "```\nx\n```", "names no language"},
		"another language": {samples, "```rust\nx\n```", "not checked"},
		"C# elsewhere":     {samples, "```csharp\nx\n```", "nothing compiles it"},
		"a mark":           {samples, "```sh compile\nx\n```", "says nothing here"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bad := c.check(Page{"docs/broken.md", "# Broken\n\n" + c.text + "\n"})
			switch {
			case len(bad) == 1 && strings.Contains(bad[0].What, errNoWeb.Error()):
				t.Skip(errNoWeb)
			case c.want == "" && len(bad) > 0:
				t.Errorf("found on a page that is right: %v", bad)
			case c.want != "" && (len(bad) != 1 || !strings.Contains(bad[0].What, c.want) || bad[0].Line < 3):
				t.Errorf("found %v, want %q", bad, c.want)
			}
		})
	}
	page := Page{"docs/errors.md", "| Code | Cause |\n| --- | --- |\n| `version_conflict` | x |\n| `no_such_code` | x |\n"}
	if bad := names(page); len(bad) != 1 || bad[0].Line != 4 || !strings.Contains(bad[0].What, "no_such_code is no code") {
		t.Errorf("a code nobody answers: %v", bad)
	}
}
