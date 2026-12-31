package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/runonflux/arena-oss/docs"
)

const root = "../.."

var built = sync.OnceValues(func() (*site, error) { return newSite(root, "/docs/") })

func theSite(t *testing.T) files {
	t.Helper()
	s, err := built()
	if err != nil {
		t.Fatal(err)
	}
	return files(s.files)
}

func none(t *testing.T, what string, bad []string) {
	t.Helper()
	for _, b := range bad {
		t.Errorf("%s: %s", what, b)
	}
}

// TestSite: the site builds, with a page for each guide and each part of the reference, and holds to its checks (check_test.go).
func TestSite(t *testing.T) {
	f := theSite(t)
	want := []string{"404.html", "cli.html", "contract-agent-api.html", "contract-control-api.html", "index.html"}
	for _, p := range docs.Pages() {
		want = append(want, strings.TrimSuffix(p.File, ".md")+".html")
	}
	if slices.Sort(want); !slices.Equal(f.names(".html"), want) {
		t.Errorf("pages %v, want %v", f.names(".html"), want)
	}
	none(t, "links", deadLinks(f, "/docs/"))
	none(t, "navigation", notInNav(f))
	none(t, "markdown", withoutMarkdown(f))
	none(t, "other hosts", otherHosts(f))
	for _, p := range docs.Pages() { // the guide's own words, but for links that leave docs/
		if first, _, _ := strings.Cut(p.Text, "]("); !strings.HasPrefix(string(f[p.File]), first) {
			t.Errorf("%s is not the guide", p.File)
		}
	}
}

// TestBrokenSite: each check finds a site broken on purpose.
func TestBrokenSite(t *testing.T) {
	whole := theSite(t)
	for name, c := range map[string]struct {
		file, old, new string // old: "" removes the file
		check          func(files) []string
		says           string
	}{
		"a page is gone":        {"deploy.html", "", "", func(f files) []string { return deadLinks(f, "/docs/") }, "leads to deploy.html"},
		"an anchor is gone":     {"web-sdk.html", `id="keys"`, `id="kees"`, func(f files) []string { return deadLinks(f, "/docs/") }, "web-sdk.html has no such anchor"},
		"an anchor twice":       {"web-sdk.html", `id="keys"`, `id="saves"`, func(f files) []string { return deadLinks(f, "/docs/") }, "saves is there 2 times"},
		"a link from the root":  {"web-sdk.html", `href="deploy.html"`, `href="/deploy.html"`, func(f files) []string { return deadLinks(f, "/docs/") }, "starts at the root"},
		"404 without base":      {"404.html", `href="/docs/assets/site.css`, `href="assets/site.css`, func(f files) []string { return deadLinks(f, "/docs/") }, "does not start with /docs/"},
		"a dead Markdown link":  {"arena-dev.md", "](ai-agents.md)", "](agents.md)", func(f files) []string { return deadLinks(f, "/docs/") }, "leads to agents.md"},
		"not in the navigation": {"billing.html", `<a href="webhooks.html">Webhooks</a>`, "", notInNav, "billing.html: its navigation has no webhooks.html"},
		"no Markdown":           {"cli.md", "", "", withoutMarkdown, "cli.md is not there"},
		"not in llms.txt":       {"llms.txt", "](errors.md)", "]()", withoutMarkdown, "llms.txt does not name errors.md"},
		"a script of others":    {"index.html", "</head>", `<script src="https://cdn.example.com/x.js"></script></head>`, otherHosts, "cdn.example.com"},
		"a font of others":      {"assets/site.css", `url("fonts/inter-400.woff2")`, `url(//fonts.example.com/inter.woff2)`, otherHosts, "fonts.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			f := maps.Clone(whole)
			if c.old == "" {
				delete(f, c.file)
			} else {
				if !bytes.Contains(f[c.file], []byte(c.old)) {
					t.Fatalf("%s has no %s", c.file, c.old)
				}
				f[c.file] = bytes.ReplaceAll(f[c.file], []byte(c.old), []byte(c.new))
			}
			if bad := c.check(f); !slices.ContainsFunc(bad, func(b string) bool { return strings.Contains(b, c.says) }) {
				t.Errorf("not found: %q in %v", c.says, bad)
			}
		})
	}
}

// TestGuideInNoGroup: a guide that is in no group of the navigation, or a group's page that is gone, stops the build.
func TestGuideInNoGroup(t *testing.T) {
	whole := nav
	defer func() { nav = whole }()
	nav = []group{whole[0]}
	if _, err := newSite(root, "/"); err == nil || !strings.Contains(err.Error(), "is in no group") {
		t.Errorf("a guide in no group: %v", err)
	}
	nav = append(slices.Clone(whole), group{"New", []entry{{"new", "New", "", ""}}})
	if _, err := newSite(root, "/"); err == nil || !strings.Contains(err.Error(), "names new") {
		t.Errorf("a page that is not there: %v", err)
	}
}

// TestSearch asks the site's own search (assets/search.js), in Node, for words a developer would type.
func TestSearch(t *testing.T) {
	dir := t.TempDir()
	s, err := built()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(filepath.Join(dir, "site")); err != nil {
		t.Fatal(err)
	}
	const ask = `
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const [dir, ...queries] = process.argv.slice(2);
const { open, search, excerpt } = await import(pathToFileURL(dir + "/assets/search.js"));
const index = open(JSON.parse(readFileSync(dir + "/search.json")));
console.log(JSON.stringify(queries.map((q) => search(index, q).map((f) => ({ at: f.slug + "#" + f.anchor, says: excerpt(f.text, q) })))));
`
	script := filepath.Join(dir, "ask.mjs")
	if err := os.WriteFile(script, []byte(ask), 0o600); err != nil {
		t.Fatal(err)
	}
	// Each query with where its answer stands, among the first three found.
	cases := [][2]string{
		{"spend_cap_reached", "errors#code-spend_cap_reached"},
		{"leaderboards", "web-sdk#leaderboards"},
		{"countdown", "framework#a-countdown"},
		{"kick player", "game-server#kicked-players"},
		{"heartbeat", "contract-agent-api#post-v1heartbeat"},
		{"--late-join", "cli#flag-late-join"},
		{"Unity", "unity#"},
		{"voice and text", "framework#voice-and-text"},
		{"glibc", "deploy#a-native-linux-server"},
		{"WEBTRANSPORT", "transports#webtransport"},
		{"live conf", "web-sdk#live-config"},
	}
	args := []string{script, filepath.Join(dir, "site")}
	for _, c := range cases {
		args = append(args, c[0])
	}
	args = append(args, "zxqv", "leaderboards zxqv", "  ")
	out, err := exec.Command("node", args...).Output() //nolint:gosec // the script above
	if err != nil {
		t.Fatalf("node (make bootstrap installs it): %v", err)
	}
	var found [][]struct{ At, Says string }
	if err := json.Unmarshal(out, &found); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		first := found[i][:min(3, len(found[i]))]
		if !slices.ContainsFunc(first, func(f struct{ At, Says string }) bool { return f.At == c[1] }) {
			t.Errorf("%q finds %v, not %s", c[0], first, c[1])
		}
	}
	rest := found[len(cases):]
	if len(rest[0]) != 0 || len(rest[2]) != 0 {
		t.Errorf("words that are nowhere find %v, nothing finds %v", rest[0], rest[2])
	}
	if len(rest[1]) == 0 || rest[1][0].At != "web-sdk#leaderboards" {
		t.Errorf("one word that is there and one that is not: %v", rest[1])
	}
}

// TestSamples: each sample on the contract's pages is one its specification allows, with the fields that are required.
func TestSamples(t *testing.T) {
	for _, sp := range specs {
		raw, err := os.ReadFile(filepath.Join(root, sp.file))
		if err != nil {
			t.Fatal(err)
		}
		var node yaml.Node
		var plainDoc any
		if err := yaml.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, &plainDoc); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(plainDoc)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if err := c.AddResource("https://spec.invalid/x", doc); err != nil {
			t.Fatal(err)
		}
		a := api{node.Content[0]}
		page, err := reference(root, sp)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		each(get(a.doc, "components", "schemas"), func(name string, s *yaml.Node) {
			schema, err := c.Compile("https://spec.invalid/x#/components/schemas/" + name)
			if err != nil {
				t.Fatal(err)
			}
			text, err := a.json("", s)
			if err != nil {
				t.Fatal(err)
			}
			v, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
			if err != nil {
				t.Fatal(err)
			}
			if value(s, "type") != "object" { // a word or a number, never sent by itself
				return
			}
			if err := schema.Validate(v); err != nil {
				t.Errorf("%s: %s is no %s: %v", sp.file, text, name, err)
			}
			if strings.Contains(page, "\n"+text+"\n```") {
				n++
			}
		})
		if n < 7 {
			t.Errorf("%s: only %d of these samples are on its page", sp.file, n)
		}
		each(get(a.doc, "paths"), func(path string, item *yaml.Node) {
			each(item, func(verb string, _ *yaml.Node) {
				if !strings.Contains(page, "\n### "+strings.ToUpper(verb)+" /v1"+path+"\n") {
					t.Errorf("%s: its page has no %s %s", sp.file, verb, path)
				}
			})
		})
		if left := regexp.MustCompile(`arena plan|milestone|Architecture`).FindString(page); left != "" {
			t.Errorf("%s: its page says %q, which means nothing to a reader", sp.file, left)
		}
	}
}

// TestCLIReference: the page has what the CLI prints, and each variable it names is one the CLI reads.
func TestCLIReference(t *testing.T) {
	page := string(theSite(t)["cli.md"])
	for _, want := range []string{"## arena init\n", "## arena deploy --web\n", "| `--late-join` | Let later players into a match that runs |",
		"| `-o <string>` | ", "| `--players <int>` | A full match, which starts at once (default 2) |", "arena build <dir> --runtime native --entry <file>"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q on the page", want)
		}
	}
	var source strings.Builder
	names, _ := filepath.Glob(root + "/cli/*.go")
	for _, n := range names {
		b, err := os.ReadFile(n) //nolint:gosec // this repository
		if err != nil {
			t.Fatal(err)
		}
		_, _ = source.Write(b)
	}
	for _, v := range variables {
		if !strings.Contains(source.String(), `os.Getenv("`+v[0]+`")`) {
			t.Errorf("the CLI does not read %s", v[0])
		}
	}
	if _, bad := usages("usage: arena fly [far]\n                 [--high]\n")["fly"]; !bad {
		t.Error("a new command's usage is not read")
	}
}

// TestHandler: `make docs-serve` answers as a host of plain files does, with the site's page for a wrong address at any depth.
func TestHandler(t *testing.T) {
	s, err := built()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "docs")
	if err := s.write(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.write(dir); err != nil { // again, over its own
		t.Error(err)
	}
	if err := os.Remove(filepath.Join(dir, marker)); err != nil {
		t.Fatal(err)
	}
	if err := s.write(dir); err == nil {
		t.Error("it replaced a folder it did not write")
	}
	srv := httptest.NewServer(handler(dir, "/docs/"))
	defer srv.Close()
	for path, want := range map[string]struct {
		status      int
		kind, holds string
	}{
		"/docs/":              {200, "text/html", "Build multiplayer games on FluxArena"},
		"/docs/web-sdk.html":  {200, "text/html", "The Web SDK"},
		"/docs/web-sdk.md":    {200, "text/markdown", "# The Web SDK"},
		"/docs/llms.txt":      {200, "text/plain", "](web-sdk.md)"},
		"/docs/a/b/none.html": {404, "text/html", `href="/docs/assets/site.css`},
	} {
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != want.status || !strings.HasPrefix(r.Header.Get("Content-Type"), want.kind) || !strings.Contains(string(b), want.holds) {
			t.Errorf("%s: %d %s, want %d %s with %q", path, r.StatusCode, r.Header.Get("Content-Type"), want.status, want.kind, want.holds)
		}
	}
}
