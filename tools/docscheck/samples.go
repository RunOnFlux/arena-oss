package docscheck

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// plain are the languages of blocks that are read and not run: what a command prints, a diagram.
var plain = []string{"text", "mermaid", "dockerfile", "powershell"}

// Samples finds the blocks of a page that do not build. "```go compile" and "```ts compile" are whole programs, compiled as
// a studio's are; any other Go, TypeScript or JavaScript block is a part of one, compiled too, where only a name the block
// takes from the program around it may be missing. JSON must read, an arena.toml names flags of
// arena deploy, and shell lines parse.
func (r *Repo) Samples(p Page) []Problem {
	var bad []Problem
	blocks, _, _ := p.parse()
	for _, b := range blocks {
		if err := r.sample(p, b); err != nil {
			bad = append(bad, Problem{p.Path, b.line, fmt.Sprintf("the %s sample: %v", b.lang, err)})
		}
	}
	return bad
}

func (r *Repo) sample(p Page, b block) error {
	if b.mark != "" && b.mark != "compile" || b.mark == "compile" && b.lang != "go" && b.lang != "ts" {
		return fmt.Errorf("%q says nothing here: compile, for a whole program in go or ts", b.mark)
	}
	switch b.lang {
	case "go":
		return r.goSample(b.text, b.mark == "compile")
	case "ts", "js":
		return r.webSample(b)
	case "json":
		return jsonError(b.text)
	case "toml":
		return r.settingsFile(b.text)
	case "http":
		if _, body, ok := strings.Cut(b.text, "\n\n"); ok {
			return jsonError(body)
		}
		return nil
	case "sh", "bash":
		return output(exec.Command("bash", "-n", "-c", placeholder.ReplaceAllString(b.text, "x"))) //nolint:gosec // read only, not run
	case "csharp":
		if p.Path == "docs/unity.md" {
			return nil // sdk/unity-tests/Tests/GuideTests.cs compiles them
		}
		return fmt.Errorf("nothing compiles it: only docs/unity.md's are (sdk/unity-tests)")
	case "":
		return fmt.Errorf("the block names no language: text, for what a command prints")
	}
	if !slices.Contains(plain, b.lang) {
		return fmt.Errorf("a language that is not checked: teach docscheck, or call it text")
	}
	return nil
}

// settingsFile holds an arena.toml to the flags of arena deploy, whose names its keys under [build] are.
func (r *Repo) settingsFile(text string) error {
	var file struct {
		Project string         `toml:"project"`
		Build   map[string]any `toml:"build"`
	}
	if err := toml.NewDecoder(strings.NewReader(text)).DisallowUnknownFields().Decode(&file); err != nil {
		return err
	}
	for k := range file.Build {
		if _, ok := r.commands["deploy"][k]; !ok {
			return fmt.Errorf("arena deploy has no setting %s", k)
		}
	}
	return nil
}

func output(cmd *exec.Cmd) error {
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// packages are what a part of a Go program may take names from without saying where they are.
var packages = map[string]string{
	"slot": framework + "slot", "slotcert": framework + "slotcert", "transport": framework + "transport", "match": framework + "match",
	"netcode": framework + "netcode", "slottest": framework + "slottest", "play": module + "sdk/go/play", "api": module + "sdk/go/api",
	"websocket": "github.com/coder/websocket", "http3": "github.com/quic-go/quic-go/http3", "webtransport": "github.com/quic-go/webtransport-go",
	"bufio": "bufio", "context": "context", "errors": "errors", "hex": "encoding/hex", "http": "net/http", "json": "encoding/json", "net": "net",
	"sha256": "crypto/sha256", "slices": "slices", "strconv": "strconv", "time": "time", "tls": "crypto/tls", "x509": "crypto/x509",
}

const (
	module    = "github.com/runonflux/arena-oss/"
	framework = module + "framework/"
)

var (
	goComment = regexp.MustCompile(`(?m)//.*$`)
	qualified = regexp.MustCompile(`\b([a-z][a-z0-9]*)\.[A-Z]`)
	// fromAround are the Go compiler's errors about what the program around a part has.
	fromAround = regexp.MustCompile(`: (undefined: \w+|declared and not used: \w+|too many errors)$`)
	goError    = regexp.MustCompile(`^\S+\.go:\d+:\d+: `)
	// webAround are TypeScript's: a name that is not found, by itself or as a property's short form.
	webAround = regexp.MustCompile(`error TS(2304|2552|18004|7005|7006|7031|7034):`)
)

func (r *Repo) goSample(text string, whole bool) error {
	dir, err := os.MkdirTemp("", "docscheck")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if !whole {
		imports, code := "", goComment.ReplaceAllString(text, "")
		for name, from := range packages {
			if slices.ContainsFunc(qualified.FindAllStringSubmatch(code, -1), func(m []string) bool { return m[1] == name }) {
				imports += fmt.Sprintf("import %s %q\n", name, from)
			}
		}
		body := "package main\n" + imports + "func main() {}\n" + text
		if _, err := parser.ParseFile(token.NewFileSet(), "", body, 0); err != nil { // statements, and no declarations
			body = "package main\n" + imports + "func main() {\n" + text + "\n}\n"
		}
		text = body
	}
	file := filepath.Join(dir, "main.go")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		return err
	}
	cmd := exec.Command("go", "build", "-gcflags=-e", "-o", filepath.Join(dir, "out"), file) //nolint:gosec // a page of this repository
	cmd.Dir = r.root
	return but(cmd, whole, goError, fromAround)
}

// webSample checks the types against the SDK's source: by the package's name, as a bundler finds it, or as sdk/ beside a page.
func (r *Repo) webSample(b block) error {
	root, err := filepath.Abs(r.root)
	if err != nil {
		return err
	}
	sdk := filepath.Join(root, "sdk/web")
	tsc := filepath.Join(sdk, "node_modules/typescript/bin/tsc")
	if _, err := os.Stat(tsc); err != nil {
		return errNoWeb
	}
	dir, err := os.MkdirTemp("", "docscheck")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.Symlink(filepath.Join(sdk, "src"), filepath.Join(dir, "sdk")); err != nil {
		return err
	}
	name := "sample." + b.lang
	config := fmt.Sprintf(`{"extends":%q,"compilerOptions":{"noEmit":true,"declaration":false,"rootDir":"/","types":[],"allowJs":true,"checkJs":true,"strict":%t,
		"paths":{"@fluxarena/sdk":[%q],"@fluxarena/sdk/*":[%q]}},"include":[%q]}`, sdk+"/tsconfig.json", b.lang == "ts", sdk+"/src/index.ts", sdk+"/src/*.ts", name)
	for f, text := range map[string]string{name: b.text + "\nexport {};\n", "tsconfig.json": config} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o600); err != nil {
			return err
		}
	}
	return but(exec.Command("node", tsc, "-p", filepath.Join(dir, "tsconfig.json")), b.mark == "compile", regexp.MustCompile(`: error TS\d+: `), webAround) //nolint:gosec // this repository's own compiler
}

// errNoWeb says that TypeScript is not installed.
var errNoWeb = fmt.Errorf("sdk/web is not installed (npm ci in it), which its compiler comes with")

// but runs a compiler and answers its errors, for a part of a program without those about the rest.
func but(cmd *exec.Cmd, whole bool, isError, around *regexp.Regexp) error {
	out, err := cmd.CombinedOutput()
	if err == nil || whole {
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, out)
		}
		return err
	}
	var left []string
	some := false
	for l := range strings.Lines(string(out)) {
		if l = strings.TrimSpace(l); isError.MatchString(l) {
			if some = true; !around.MatchString(l) {
				left = append(left, l)
			}
		}
	}
	switch {
	case !some:
		return fmt.Errorf("%w\n%s", err, out)
	case len(left) > 0:
		return fmt.Errorf("%s", strings.Join(left, "\n"))
	}
	return nil
}
