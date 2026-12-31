package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// arena.toml (arena plan P2.2 T14, D15) keeps what `arena deploy` is told on every run: the game, and under [build] the
// build's settings, by the names of their flags. Each value goes through its flag, so both are checked by the same code,
// and a flag given on the command line wins.
//
// It is read from the current folder alone. The API's address and the token are never read from it: a file that came
// with somebody's repository could otherwise send the token anywhere.
const settingsFile = "arena.toml"

// buildKeys are the keys under [build], each a flag of arena deploy.
var buildKeys = []string{"image", "upload", "port", "transport", "size", "players-per-match", "matches-per-server", "ports-per-match",
	"containers", "max-match", "between-matches", "readiness", "data-path", "env", "test-client", "framework", "settings-from"}

// listKeys take several values; the others take one. env is a table.
var listKeys = []string{"port", "transport"}

// fileError is a mistake in arena.toml.
type fileError struct {
	line int
	err  error
}

func (e *fileError) Error() string {
	if e.line == 0 {
		return settingsFile + ": " + e.err.Error()
	}
	return fmt.Sprintf("%s, line %d: %v", settingsFile, e.line, e.err)
}

func (e *fileError) Unwrap() error { return e.err }

// fileSettings is a read arena.toml; empty when the folder has none.
type fileSettings struct {
	project string
	build   map[string][]string
	lines   map[string]int  // each key's line
	used    map[string]bool // the flags set from it
}

// readSettings reads the current folder's arena.toml and refuses a key it does not know.
func readSettings() (*fileSettings, error) {
	f := &fileSettings{build: map[string][]string{}, used: map[string]bool{}}
	b, err := os.ReadFile(settingsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	// What Windows' editors and PowerShell's > put in front of a text.
	if bytes.HasPrefix(b, []byte("\xff\xfe")) || bytes.HasPrefix(b, []byte("\xfe\xff")) {
		return nil, &fileError{err: errors.New("it is saved as UTF-16: save it as UTF-8")}
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	var doc map[string]any
	if err := toml.Unmarshal(b, &doc); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			line, _ := de.Position()
			return nil, &fileError{line: line, err: errors.New(strings.TrimPrefix(de.Error(), "toml: "))}
		}
		return nil, &fileError{err: err}
	}
	f.lines = keyLines(b)
	for _, k := range f.inOrder(doc, "") {
		switch k {
		case "project":
			var ok bool
			if f.project, ok = doc[k].(string); !ok {
				return nil, f.wrong(k, `project is the game's ID in quotes: project = "prj_..."`)
			}
		case "build":
			build, ok := doc[k].(map[string]any)
			if !ok {
				return nil, f.wrong(k, "build is a table: write [build] on a line of its own, and its keys below it")
			}
			if err := f.readBuild(build); err != nil {
				return nil, err
			}
		default:
			return nil, f.unknown(k, "")
		}
	}
	return f, nil
}

// readFile reads the folder's arena.toml, once the flags are parsed: help needs no right file.
func (o *deployOptions) readFile() (err error) {
	o.file, err = readSettings()
	return err
}

func (f *fileSettings) readBuild(build map[string]any) error {
	for _, k := range f.inOrder(build, "build.") {
		at := "build." + k
		if !slices.Contains(buildKeys, k) {
			return f.unknown(k, "build.")
		}
		switch v := build[k].(type) {
		case map[string]any:
			if k != "env" {
				return f.wrong(at, k+" is not a table")
			}
			for _, name := range slices.Sorted(maps.Keys(v)) {
				s, ok := textOf(v[name])
				if !ok {
					return f.wrong(at, fmt.Sprintf("env's %s is neither text nor a whole number: put it in quotes", name))
				}
				f.build[k] = append(f.build[k], name+"="+s)
			}
		case []any:
			if !slices.Contains(listKeys, k) {
				return f.wrong(at, k+" takes one value, not a list")
			}
			for _, item := range v {
				s, ok := textOf(item)
				if !ok {
					return f.wrong(at, k+" is a list of texts in quotes")
				}
				f.build[k] = append(f.build[k], s)
			}
		default:
			s, ok := textOf(v)
			if k == "env" {
				return f.wrong(at, `env is a table: [build.env], and below it NAME = "value"`)
			}
			if !ok {
				return f.wrong(at, k+" is neither text nor a whole number: put it in quotes")
			}
			f.build[k] = []string{s}
		}
	}
	return nil
}

// textOf is a value as its flag takes it.
func textOf(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case int64:
		return strconv.FormatInt(v, 10), true
	}
	return "", false
}

// keyLines are the lines of the keys, by their path. A strict decode into a type with no fields but the table [build]
// names every other key with its place.
func keyLines(b []byte) map[string]int {
	var none struct {
		Build struct{} `toml:"build"`
	}
	lines := map[string]int{}
	var strict *toml.StrictMissingError
	var other *toml.DecodeError
	switch err := toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&none); {
	case errors.As(err, &strict):
		for _, e := range strict.Errors {
			lines[strings.Join(e.Key(), ".")], _ = e.Position()
		}
	case errors.As(err, &other): // build is no table
		lines["build"], _ = other.Position()
	}
	return lines
}

// line is the line of a key, or 0 when it is not known.
func (f *fileSettings) line(at string) int {
	if n, ok := f.lines[at]; ok {
		return n
	}
	return f.lines[strings.TrimPrefix(at, "build.")] // of build = { ... }, whose keys come without it
}

// inOrder are the keys of a table as the file has them, so that its first mistake is named first.
func (f *fileSettings) inOrder(table map[string]any, prefix string) []string {
	return slices.SortedFunc(maps.Keys(table), func(a, b string) int {
		if d := f.line(prefix+a) - f.line(prefix+b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
}

func (f *fileSettings) wrong(at, what string) error {
	return &fileError{line: f.line(at), err: errors.New(what)}
}

func (f *fileSettings) unknown(k, prefix string) error {
	what := fmt.Sprintf("%q is not a key it knows. ", k)
	switch {
	case k == "api":
		what += "The API's address comes from ARENA_API or --api, never from this file"
	case strings.Contains(strings.ToLower(k), "token"):
		what += "The token comes from ARENA_TOKEN: keep it out of files"
	case prefix == "" && slices.Contains(buildKeys, k):
		what += "Put it below a line [build]"
	case prefix != "":
		what += "Under [build] it knows " + strings.Join(buildKeys, ", ")
	default:
		what += "It knows project and [build]"
	}
	return f.wrong(prefix+k, what)
}

// projectOr is the game as the command line or ARENA_PROJECT names it, else the file's.
func (f *fileSettings) projectOr(given string) string {
	if given != "" || f.project == "" {
		return given
	}
	f.used["project"] = true
	return f.project
}

// fill sets the flags of arena deploy that were not given from the file. One of --image and --upload stands for both, and
// --env adds to the file's variables, or changes one.
func (f *fileSettings) fill(set *flag.FlagSet, env *envList, uploadOnly bool) error {
	given := map[string]bool{}
	set.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	given["image"] = given["image"] || given["upload"]
	given["upload"] = given["image"]
	named := map[string]bool{}
	for _, kv := range *env {
		name, _, _ := strings.Cut(kv, "=")
		named[name] = true
	}
	for _, k := range buildKeys {
		if given[k] && k != "env" || uploadOnly && k != "upload" && k != "framework" {
			continue
		}
		for _, v := range f.build[k] {
			if name, _, _ := strings.Cut(v, "="); k == "env" && named[name] {
				continue
			}
			f.used[k] = true
			if err := set.Set(k, v); err != nil {
				switch {
				case k == "max-match":
					err = fmt.Errorf(`--max-match %q: a duration such as "10m"`, v)
				case !strings.HasPrefix(err.Error(), "--"): // the flag package's own words
					err = fmt.Errorf("--%s %q: a whole number", k, v)
				}
				return f.from(k, err)
			}
		}
	}
	return nil
}

// from says that a flag's mistake is in the file, when its value came from there.
func (f *fileSettings) from(name string, err error) error {
	if err == nil || !f.used[name] {
		return err
	}
	return &fileError{line: f.line("build." + name), err: err}
}

// say names what was taken from the file.
func (f *fileSettings) say(log io.Writer) {
	if len(f.used) > 0 {
		_, _ = fmt.Fprintf(log, "from %s: %s\n", settingsFile, strings.Join(slices.Sorted(maps.Keys(f.used)), ", "))
	}
}
