package schema_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/bundle/schema"
)

// TestManifestSchema (arena plan P2.8 T01): the schema accepts what bundle.ParseManifest accepts and refuses what it
// refuses, case by case, and accepts the manifest of a bundle bundle.Write wrote.
func TestManifestSchema(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"format": 1, "runtime": "go", "runtimeApi": 1, "entry": "server", "args": []string{"-x"},
			"files": 1, "unpackedBytes": 10, "tool": map[string]any{"name": "arena build", "version": "0.6.0"}}
	}
	cases := []struct {
		name   string
		change func(m map[string]any)
		raw    string
	}{
		{name: "good", change: func(map[string]any) {}},
		{name: "nested-entry", change: func(m map[string]any) { m["entry"] = "bin/server" }},
		{name: "dotfile-entry", change: func(m map[string]any) { m["entry"] = ".bin/..x/server" }},
		{name: "no-args", change: func(m map[string]any) { delete(m, "args") }},
		{name: "no-unpacked", change: func(m map[string]any) { delete(m, "unpackedBytes") }},
		{name: "format-2", change: func(m map[string]any) { m["format"] = 2 }},
		{name: "runtime", change: func(m map[string]any) { m["runtime"] = "python" }},
		{name: "runtime-api-0", change: func(m map[string]any) { m["runtimeApi"] = 0 }},
		{name: "runtime-api-big", change: func(m map[string]any) { m["runtimeApi"] = 1 << 17 }},
		{name: "entry-absolute", change: func(m map[string]any) { m["entry"] = "/server" }},
		{name: "entry-dotdot", change: func(m map[string]any) { m["entry"] = "../server" }},
		{name: "entry-dot", change: func(m map[string]any) { m["entry"] = "./server" }},
		{name: "entry-inner-dotdot", change: func(m map[string]any) { m["entry"] = "a/../server" }},
		{name: "entry-slash-end", change: func(m map[string]any) { m["entry"] = "bin/" }},
		{name: "entry-double-slash", change: func(m map[string]any) { m["entry"] = "bin//server" }},
		{name: "entry-backslash", change: func(m map[string]any) { m["entry"] = `bin\server` }},
		{name: "entry-control", change: func(m map[string]any) { m["entry"] = "ser\nver" }},
		{name: "entry-manifest", change: func(m map[string]any) { m["entry"] = bundle.ManifestName }},
		{name: "entry-empty", change: func(m map[string]any) { m["entry"] = "" }},
		{name: "entry-component-255", change: func(m map[string]any) { m["entry"] = strings.Repeat("a", 255) }},
		{name: "entry-component-256", change: func(m map[string]any) { m["entry"] = strings.Repeat("a", 256) }},
		{name: "entry-path-4097", change: func(m map[string]any) { m["entry"] = strings.Repeat("abcdefg/", 512) + "a" }},
		{name: "args-65", change: func(m map[string]any) { m["args"] = make([]string, 65) }},
		{name: "arg-long", change: func(m map[string]any) { m["args"] = []string{strings.Repeat("a", 1025)} }},
		{name: "arg-control", change: func(m map[string]any) { m["args"] = []string{"a\x00b"} }},
		{name: "files-0", change: func(m map[string]any) { m["files"] = 0 }},
		{name: "unpacked-negative", change: func(m map[string]any) { m["unpackedBytes"] = -1 }},
		{name: "tool-name", change: func(m map[string]any) { m["tool"] = map[string]any{"name": "<script>", "version": "1"} }},
		{name: "tool-version", change: func(m map[string]any) { m["tool"] = map[string]any{"name": "arena build", "version": "1 2"} }},
		{name: "unknown-field", change: func(m map[string]any) { m["extra"] = true }},
		{name: "trailing", raw: `{"format":1,"runtime":"go","runtimeApi":1,"entry":"server","files":1,"tool":{"name":"a","version":"1"}} {}`},
		{name: "not-object", raw: `[1]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := []byte(c.raw)
			if c.raw == "" {
				m := good()
				c.change(m)
				var err error
				if b, err = json.Marshal(m); err != nil {
					t.Fatal(err)
				}
			}
			_, perr := bundle.ParseManifest(b)
			serr := schema.Check(b)
			if (perr == nil) != (serr == nil) {
				t.Errorf("ParseManifest: %v; the schema: %v", perr, serr)
			}
		})
	}
	t.Run("written", func(t *testing.T) {
		var buf bytes.Buffer
		m, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server",
			Tool: bundle.Tool{Name: "arena build", Version: "dev"}}, fstest.MapFS{"server": {Data: []byte("x"), Mode: 0o755}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Check(b); err != nil {
			t.Errorf("the manifest Write wrote: %v", err)
		}
	})
}
