package docscheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	placeholder = regexp.MustCompile(`<[^<>|&]*>`)
	aName       = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+|[a-z]+[a-z0-9]*[A-Z][A-Za-z0-9]*|(?:[A-Z]+[a-z0-9]+){2,}[A-Z]*)$`)
	oneWord     = regexp.MustCompile(`^[a-z]{3,}$`)
	aPath       = regexp.MustCompile(`^[A-Za-z0-9_.~@-]*(?:/[A-Za-z0-9_.~@-]+)*/?$`)
	extension   = regexp.MustCompile(`\.(go|js|mjs|ts|cs|csproj|json|yaml|yml|toml|md|sh|html|pem|txt|env)$`)
	apiPath     = regexp.MustCompile(`/v1/[A-Za-z0-9_/<>{}.*-]+`)
	apiCall     = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) \S*?(/v1/\S+)`)
	image       = regexp.MustCompile(`\barena:([a-z-]+?)-(\d+\.\d+\.\d+)\b`)
	aTest       = regexp.MustCompile(`^(?:Test|Fuzz)[A-Z]\w*`)
	aShellVar   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*=`)
	assigned    = regexp.MustCompile(`"\$\([^"]*\)"`)
)

// programs are what a sample's shell lines may start with, besides arena, make and go. A misspelled one is a problem.
var programs = strings.Fields("[ cd chmod cp curl docker dotnet echo exit export git gofmt mkdir mv npm rm sha256sum tar unzip wait web-game")

// Names finds the names on a page that are nowhere: commands, flags, files, variables, settings, tools, API paths, error codes.
func (r *Repo) Names(p Page) []Problem {
	var bad []Problem
	say := func(line int, format string, args ...any) {
		bad = append(bad, Problem{p.Path, line, fmt.Sprintf(format, args...)})
	}
	codes, _ := p.inline()
	onErrors := p.Path == "docs/errors.md"
	lines := strings.Split(p.Text, "\n")
	for _, c := range codes {
		if onErrors && slices.Contains(errorRow(lines[c.line-1]), c.text) {
			continue // held to more below
		}
		for _, what := range r.span(p, c.text) {
			say(c.line, "`%s`: %s", c.text, what)
		}
	}
	if onErrors {
		for i, l := range lines {
			for _, c := range errorRow(l) {
				if !r.quoted[c] && !strings.HasPrefix(r.outside[c], "error") {
					say(i+1, "%s is no code of this repository, and docs/outside.txt names no such error", c)
				}
			}
		}
	}
	blocks, _, _ := p.parse()
	for _, b := range blocks {
		switch b.lang {
		case "sh", "bash", "powershell":
			for _, c := range commands(b.text) {
				for _, what := range r.command(p, c.text) {
					say(b.line+c.line, "%s", what)
				}
			}
		case "http":
			first, _, _ := strings.Cut(b.text, "\n")
			if m := apiCall.FindStringSubmatch(first); m == nil || !r.serves(m[1], m[2]) {
				say(b.line, "%s: the API has no such call", first)
			}
		}
		for i, l := range strings.Split(b.text, "\n") {
			for _, what := range r.images(l) {
				say(b.line+i, "%s", what)
			}
		}
	}
	return bad
}

var (
	codeCell = regexp.MustCompile("^\\| (`[^|]+`) \\|")
	aCode    = regexp.MustCompile("`([a-z0-9_-]+)`")
)

// errorRow are the codes a row of errors.md explains, as docs.ErrorCodes reads them.
func errorRow(line string) (codes []string) {
	if cell := codeCell.FindStringSubmatch(line); cell != nil {
		for _, m := range aCode.FindAllStringSubmatch(cell[1], -1) {
			codes = append(codes, m[1])
		}
	}
	return codes
}

// images finds an image of ours at a version that is not this tree's.
func (r *Repo) images(text string) (bad []string) {
	for _, m := range image.FindAllStringSubmatch(text, -1) {
		name := strings.TrimSuffix(m[1], "-client")
		if v := r.version(name); v != m[2] {
			bad = append(bad, fmt.Sprintf("%s: images/%s/VERSION says %q", m[0], name, v))
		}
	}
	return bad
}

// span is what is wrong with one piece of inline code.
func (r *Repo) span(p Page, text string) (bad []string) {
	bad = r.images(text)
	first, _, _ := strings.Cut(text, " ")
	switch name := path.Base(first); {
	case name == "arena" && first != text, name == "make" && first != text, first == "go" && slices.Contains(goVerbs, second(text)):
		return append(bad, r.command(p, text)...)
	case first != text && slices.Contains(programs, first):
		return bad
	}
	for _, f := range strings.Fields(text) {
		if name, ok := strings.CutPrefix(f, "--"); ok {
			if name, _, _ = strings.Cut(name, "="); !r.anyFlag(name) && r.outside["--"+name] == "" {
				bad = append(bad, "no arena command has the flag --"+name)
			}
		}
	}
	if m := apiPath.FindString(text); m != "" && !strings.HasPrefix(text, "http") {
		method := ""
		if c := apiCall.FindStringSubmatch(text); c != nil {
			method = c[1]
		}
		if !r.serves(method, strings.TrimRight(m, ".")) {
			bad = append(bad, "the API has no such call")
		}
		return bad
	}
	if what, is := r.file(p, text); is {
		if what != "" {
			bad = append(bad, what)
		}
		return bad
	}
	if strings.HasPrefix(text, "/") || strings.Contains(text, "://") {
		return bad
	}
	if oneWord.MatchString(text) && !r.known(text) {
		return append(bad, text+" is not in this repository's source, and docs/outside.txt does not name it")
	}
	for _, w := range word.FindAllString(placeholder.ReplaceAllString(text, " "), -1) {
		if aName.MatchString(w) && !r.known(w) {
			bad = append(bad, w+" is not in this repository's source, and docs/outside.txt does not name it")
		}
	}
	return bad
}

func second(text string) string {
	if f := strings.Fields(text); len(f) > 1 {
		return f[1]
	}
	return ""
}

func (r *Repo) anyFlag(name string) bool {
	for _, flags := range r.commands {
		if _, ok := flags[name]; ok {
			return true
		}
	}
	return false
}

// file says whether text names a file, by a path into this repository or by its name alone, and what is wrong with it.
func (r *Repo) file(p Page, text string) (wrong string, is bool) {
	if !aPath.MatchString(text) || !strings.ContainsAny(text, "/.") || strings.Contains(text, "...") {
		return "", false
	}
	top, _, deep := strings.Cut(text, "/")
	switch at := path.Join(path.Dir(p.Path), text); {
	case strings.HasPrefix(text, "/"), strings.HasPrefix(text, "~"): // on a server, or the reader's own
		return "", false
	case r.files[at], r.files[path.Clean(text)], r.quoted[text], r.outside[text] == "file", r.project(p, text):
		return "", true
	case !deep:
		if !extension.MatchString(text) {
			return "", false
		}
		if !r.bases[text] {
			return "no file here has this name", true
		}
		return "", true
	case r.files[top] && top != ".", top == "..", extension.MatchString(text):
		return "there is no such file", true
	}
	return "", false
}

// project says whether a path is one of the reader's own project: a copy of an example, its page, or a file the page says
// to save.
func (r *Repo) project(p Page, name string) bool {
	name = path.Clean(name)
	for _, at := range []string{"examples/coins", "examples/coins/page", "examples/web-game"} {
		if r.files[path.Join(at, name)] {
			return true
		}
	}
	return strings.Contains(p.Text, "as `"+name+"`") || strings.Contains(p.Text, "as `"+name+"/")
}

var goVerbs = strings.Fields("build get install list mod run test tool vet")

// commands are a shell block's commands with the line each starts on: joined where a line goes on, cut where one ends.
func commands(text string) (out []span) {
	start, whole := 0, ""
	for i, l := range strings.Split(text, "\n") {
		if whole == "" {
			start = i
		}
		if more, ok := strings.CutSuffix(strings.TrimRight(l, " "), "\\"); ok {
			whole += more + " "
			continue
		}
		whole += l
		if at := strings.Index(" "+whole, " #"); at >= 0 {
			whole = whole[:at]
		}
		for _, c := range splitCommands(whole) {
			out = append(out, span{c, start})
		}
		whole = ""
	}
	return out
}

// splitCommands cuts at ;, && and | outside quotes and placeholders.
func splitCommands(l string) (out []string) {
	var quote rune
	deep, from := 0, 0
	cut := func(i, n int) {
		if s := strings.TrimSpace(l[from:i]); s != "" {
			out = append(out, s)
		}
		from = i + n
	}
	for i, c := range l {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '<' || c == '{' || c == '(' || c == '[':
			deep++
		case c == '>' || c == '}' || c == ')' || c == ']':
			deep = max(deep-1, 0)
		case deep > 0:
		case c == ';' || c == '|':
			cut(i, 1)
		case strings.HasPrefix(l[i:], "&&"):
			cut(i, 2)
		}
	}
	cut(len(l), 0)
	return out
}

// fields are a command's words, a quoted one or a placeholder whole.
func fields(c string) (out []string) {
	c = placeholder.ReplaceAllStringFunc(c, func(s string) string { return strings.ReplaceAll(s, " ", "_") })
	var quote rune
	word, in := "", false
	for _, x := range c {
		switch {
		case quote != 0 && x == quote:
			quote = 0
		case quote == 0 && (x == '\'' || x == '"'):
			quote, in = x, true
		case quote == 0 && x == ' ':
			if in || word != "" {
				out = append(out, word)
			}
			word, in = "", false
		default:
			word += string(x)
		}
	}
	if in || word != "" {
		out = append(out, word)
	}
	return out
}

// command is what is wrong with one command line.
func (r *Repo) command(p Page, line string) []string {
	args := fields(assigned.ReplaceAllString(line, "x"))
	for len(args) > 0 && aShellVar.MatchString(args[0]) {
		args = args[1:]
	}
	if len(args) == 0 {
		return nil
	}
	name := strings.ReplaceAll(args[0], `\`, "/")
	switch base := strings.TrimSuffix(path.Base(name), ".exe"); {
	case base == "arena":
		return r.arena(args[1:])
	case name == "make":
		var bad []string
		for _, a := range args[1:] {
			if !strings.Contains(a, "=") && !strings.HasPrefix(a, "-") && !r.targets[a] {
				bad = append(bad, "make has no target "+a)
			}
		}
		return bad
	case name == "go":
		return r.goCommand(p, args[1:])
	case strings.HasPrefix(name, "$"), slices.Contains(programs, name), strings.Contains(name, "-") && name[0] >= 'A' && name[0] <= 'Z': // $env:X = …, Copy-Item
		return nil
	}
	return []string{"unknown command " + args[0]}
}

// arena holds a command line of the CLI to the CLI's own flags.
func (r *Repo) arena(args []string) (bad []string) {
	line := "arena " + strings.Join(args, " ")
	if len(args) == 0 {
		return nil
	}
	name, rest := args[0], args[1:]
	if name == "contract" && len(rest) > 0 {
		name, rest = name+" "+rest[0], rest[1:]
	}
	flags, ok := r.commands[name]
	if !ok {
		return []string{fmt.Sprintf("%s: arena has no command %s", line, name)}
	}
	given := map[string]bool{}
	var others []string
	for i := 0; i < len(rest); i++ {
		a := strings.Trim(rest[i], "[]")
		f, _, eq := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		if !strings.HasPrefix(a, "-") {
			if a != "" && !strings.HasPrefix(a, "...") {
				others = append(others, a)
			}
			continue
		}
		value, known := flags[f]
		if !known {
			bad = append(bad, fmt.Sprintf("arena %s has no flag --%s", name, f))
			continue
		}
		if given[f] = true; value && !eq {
			i++
		}
	}
	most := 1 // a folder, or a bundle
	switch name {
	case "deploy", "contract test":
		most = 0
	case "init": // the template and the folder
		most = 2
	}
	if len(bad) == 0 && len(others) > most {
		bad = append(bad, fmt.Sprintf("%s: arena %s does not take %s", line, name, strings.Join(others, " ")))
	}
	return bad
}

// goCommand holds what go is told to run, build or test to the tree.
func (r *Repo) goCommand(p Page, args []string) (bad []string) {
	for i, a := range args {
		if a == "-run" && i+1 < len(args) {
			if t := aTest.FindString(args[i+1]); !r.words[t] {
				bad = append(bad, "there is no test "+args[i+1])
			}
		}
		dir, ok := strings.CutPrefix(a, "./")
		if dir = strings.TrimSuffix(strings.TrimSuffix(dir, "..."), "/"); !ok || dir == "" {
			continue
		}
		if !r.files[dir] && !r.project(p, dir) {
			bad = append(bad, "there is no folder "+dir)
		}
	}
	return bad
}

// version is what images/<name>/VERSION says, or nothing.
func (r *Repo) version(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.root, "images", name, "VERSION")) //nolint:gosec // this repository
	return strings.TrimSpace(string(b))
}

var (
	inString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	dots     = regexp.MustCompile(`\[\.\.\.\]`)
)

// jsonError is why a JSON block is none, with a value for each <placeholder> outside a string.
func jsonError(text string) error {
	at, clean := 0, ""
	fill := func(s string) string { return dots.ReplaceAllString(placeholder.ReplaceAllString(s, "0"), "[]") }
	for _, m := range inString.FindAllStringIndex(text, -1) {
		clean += fill(text[at:m[0]]) + text[m[0]:m[1]]
		at = m[1]
	}
	var v any
	return json.Unmarshal([]byte(clean+fill(text[at:])), &v)
}
