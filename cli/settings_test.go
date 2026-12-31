package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// inFolder makes a new folder the current one, with an arena.toml in it unless text is empty.
func inFolder(t *testing.T, text string) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("ARENA_PROJECT", "")
	if text != "" {
		if err := os.WriteFile(settingsFile, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestArenaToml (arena plan P2.2 T14, D15): what arena.toml may say, and what is said of a mistake in it.
func TestArenaToml(t *testing.T) {
	const whole = "# The duel server.\nproject = \"prj_A\"\n\n[build]\nimage = \"acme/duel:1.4.2\"\nport = [7001, \"7002/udp:query\"]\n" +
		"players-per-match = 4\nmax-match = \"10m\"\n\n[build.env]\nMODE = \"duel\"\nLEVEL = 3\n"
	for name, text := range map[string]string{
		"read":                    whole,
		"saved on Windows":        "\ufeff" + strings.ReplaceAll(whole, "\n", "\r\n"),
		"with the table in a row": "project = \"prj_A\"\nbuild = { image = \"acme/duel:1.4.2\", port = [7001, \"7002/udp:query\"], players-per-match = 4, max-match = \"10m\", env = { MODE = \"duel\", LEVEL = 3 } }\n",
	} {
		t.Run(name, func(t *testing.T) {
			inFolder(t, text)
			f, err := readSettings()
			if err != nil {
				t.Fatal(err)
			}
			if f.project != "prj_A" || !slices.Equal(f.build["port"], []string{"7001", "7002/udp:query"}) || !slices.Equal(f.build["players-per-match"], []string{"4"}) ||
				!slices.Equal(f.build["env"], []string{"LEVEL=3", "MODE=duel"}) || !slices.Equal(f.build["image"], []string{"acme/duel:1.4.2"}) {
				t.Errorf("%+v", f)
			}
		})
	}
	t.Run("none", func(t *testing.T) {
		inFolder(t, "")
		if f, err := readSettings(); err != nil || f.project != "" || len(f.build) != 0 {
			t.Errorf("%+v %v", f, err)
		}
	})
	for name, c := range map[string]struct{ text, want string }{
		"wrong key":           {"project = \"prj_A\"\n[build]\nimage = \"a:1\"\nplayers = 4\n", `arena.toml, line 4: "players" is not a key it knows. Under [build] it knows image, upload, port,`},
		"wrong key in a row":  {"\nbuild = { image = \"a:1\", players = 4 }\n", `arena.toml, line 2: "players" is not a key it knows`},
		"wrong table":         {"[build]\nimage = \"a:1\"\n\n[bild]\nsize = \"s\"\n", `arena.toml, line 4: "bild" is not a key it knows. It knows project and [build]`},
		"the first of two":    {"[build]\nzoom = 1\nangle = 2\n", `arena.toml, line 2: "zoom"`},
		"not below [build]":   {"project = \"prj_A\"\nsize = \"s\"\n", `line 2: "size" is not a key it knows. Put it below a line [build]`},
		"the API's address":   {"api = \"https://evil.example\"\n", "line 1: \"api\" is not a key it knows. The API's address comes from ARENA_API or --api"},
		"a token":             {"[build]\ntoken = \"ak_secret\"\n", `line 2: "token" is not a key it knows. The token comes from ARENA_TOKEN`},
		"not TOML":            {"project = \"prj_A\"\n[build]\nimage = acme/duel:1\n", "arena.toml, line 3: "},
		"twice":               {"project = \"a\"\nproject = \"b\"\n", "arena.toml, line 2: key project is already defined"},
		"project not a text":  {"project = 4\n", "line 1: project is the game's ID in quotes"},
		"build not a table":   {"build = \"x\"\n", "line 1: build is a table: write [build] on a line of its own"},
		"a list for one":      {"[build]\nsize = [\"s\"]\n", "line 2: size takes one value, not a list"},
		"env not a table":     {"[build]\nenv = \"A=1\"\n", "line 2: env is a table: [build.env]"},
		"a truth":             {"[build.env]\nDEBUG = true\n", "line 1: env's DEBUG is neither text nor a whole number: put it in quotes"},
		"a port not a number": {"project = \"prj_A\"\n[build]\nimage = \"a:1\"\nport = [\"game\"]\n", "line 4: --port \"game\": an image's port is <number>"},
		"a wrong size":        {"project = \"prj_A\"\n[build]\nimage = \"a:1\"\n\nsize = \"xl\"\n", "line 5: --size \"xl\": a server is s, m or l"},
		"not a number":        {"[build]\nimage = \"a:1\"\nplayers-per-match = \"four\"\n", "line 3: --players-per-match \"four\": a whole number"},
		"not a duration":      {"[build]\nimage = \"a:1\"\nmax-match = 600\n", "line 3: --max-match \"600\": a duration such as \"10m\""},
		"image and upload":    {"project = \"prj_A\"\n[build]\nimage = \"a:1\"\nupload = \".\"\n", "arena.toml, line 3: --image and --upload"},
		"UTF-16":              {"\xff\xfep\x00", "arena.toml: it is saved as UTF-16: save it as UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			inFolder(t, c.text)
			s := newStandIn(t)
			code, _, errOut := deployCmd(t, s)
			if code != 2 || !strings.Contains(errOut, c.want) || strings.Contains(errOut, "usage") || strings.Contains(errOut, "ak_secret") || len(s.auth) != 0 {
				t.Errorf("exit %d, %d calls:\n%s\nwant %s", code, len(s.auth), errOut, c.want)
			}
		})
	}
	// Code and a browser game take the game from it too, and code its settings.
	t.Run("upload", func(t *testing.T) {
		p, _ := testBundle(t, 1<<10)
		inFolder(t, "project = \"prj_A\"\n[build]\nimage = \"acme/duel:1\"\nsize = \"s\"\nport = [\"udp:game\"]\n")
		s := newStandIn(t)
		if code, out, errOut := deployCmd(t, s, "--upload", p); code != 0 || s.added["repotag"] != nil || s.added["settings"].(map[string]any)["size"] != "SIZE_S" ||
			!strings.Contains(errOut, "from arena.toml: port, project, size\n") {
			t.Errorf("exit %d, added %v\n%s%s", code, s.added, out, errOut)
		}
		if code, out, errOut := deployCmd(t, newStandIn(t), "--upload", p, "--upload-only"); code != 0 || !strings.HasPrefix(out, "cv_1\n") {
			t.Errorf("the code alone: exit %d\n%s%s", code, out, errOut)
		}
	})
	t.Run("web", func(t *testing.T) {
		dir := webFolder(t)
		inFolder(t, "project = \"prj_A\"\n")
		a := newWebAPI(t)
		t.Setenv("ARENA_TOKEN", "x")
		t.Setenv("ARENA_API", a.srv.URL)
		var out, errOut strings.Builder
		if code := run(t.Context(), []string{"deploy", "--web", dir, "--web-env", "none"}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "wv_1") {
			t.Errorf("exit %d\n%s%s", code, out.String(), errOut.String())
		}
	})
}

// refused is a stand-in whose addBuild answers an error.
func refused(t *testing.T, status int, code string) *standIn {
	s := newStandIn(t)
	s.refuse, s.code = status, code
	return s
}
