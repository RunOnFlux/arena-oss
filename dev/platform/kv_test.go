package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestKeys (arena plan P2.4 T06): a player's keys here answer as the platform's do: any JSON as it was sent, names and prefixes
// taken for what they are, nobody else's, within the limits.
func TestKeys(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob, cy := b.guest("ann"), b.guest("bob"), b.guest("cy")
	at := func(g guest, key string) string { return "/v1/players/" + g.id + "/kv" + key }
	set := func(g guest, key, value string) (int, any) {
		status, out, _ := b.call("PUT", at(g, "/"+key), g.token, fmt.Sprintf(`{"json":%q}`, value))
		return status, out["code"]
	}
	entry := func(out map[string]any) map[string]any { e, _ := out["entry"].(map[string]any); return e }

	const value = `{"b": 9007199254740993, "a":[1.10,null]}`
	if status, code := set(ann, "a_b", value); status != 200 {
		t.Fatalf("set: %d %v", status, code)
	}
	set(ann, "aXb", "1")
	set(ann, "a_c", "2")
	if status, out, _ := b.call("GET", at(ann, "/a_b"), ann.token, ""); status != 200 || entry(out)["json"] != value || entry(out)["size"] != float64(len(value)) {
		t.Errorf("read: %d %v", status, out)
	}
	status, out, _ := b.call("GET", at(ann, "?prefix=a_&pageSize=1"), ann.token, "")
	first, _ := out["entries"].([]any)
	next, _ := out["nextPageToken"].(string)
	if status != 200 || len(first) != 1 || next == "" {
		t.Fatalf("a first page: %d %v", status, out)
	}
	if status, out, _ := b.call("GET", at(ann, "?prefix=a_&pageToken="+next), ann.token, ""); status != 200 || len(out["entries"].([]any)) != 1 || out["nextPageToken"] != nil {
		t.Errorf("the last page: %d %v", status, out)
	}
	for what, c := range map[string]struct {
		method, at, token, body string
		status                  int
	}{
		"another's":       {"GET", at(ann, "/a_b"), bob.token, "", 403},
		"another's list":  {"GET", at(ann, ""), bob.token, "", 403},
		"no such key":     {"GET", at(ann, "/none"), ann.token, "", 404},
		"a client key":    {"GET", at(ann, "/a_b"), b.p.ClientKey(), "", 401},
		"the studio's":    {"PUT", at(ann, "/server-coins"), ann.token, `{"json":"1"}`, 403},
		"not JSON":        {"PUT", at(ann, "/k"), ann.token, `{"json":"red"}`, 400},
		"no value":        {"PUT", at(ann, "/k"), ann.token, `{}`, 400},
		"a wildcard":      {"GET", at(ann, "?prefix=a%25"), ann.token, "", 400},
		"a deletion":      {"DELETE", at(ann, "/a_c"), ann.token, "", 204},
		"a value too big": {"PUT", at(ann, "/k"), ann.token, fmt.Sprintf(`{"json":%q}`, `"`+strings.Repeat("x", valueMaxBytes)+`"`), 429},
	} {
		if status, out, _ := b.call(c.method, c.at, c.token, c.body); status != c.status {
			t.Errorf("%s: %d %v, want %d", what, status, out, c.status)
		}
	}
	// Keys and saves use up one count of writes.
	for i := range writesPerPlayer {
		if status, code := set(cy, fmt.Sprint("k", i), "1"); status != 200 {
			t.Fatalf("write %d: %d %v", i, status, code)
		}
	}
	if status, code := set(cy, "k0", "2"); status != 429 || code != "writes_per_player" {
		t.Errorf("a write too many: %d %v", status, code)
	}
}

// TestLiveConfig (arena plan P2.4 T13): a client key reads the file, a version it holds already is not sent again, and a change of
// the file is a new version; a file with a mistake changes nothing.
func TestLiveConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{ "speed": 5 }`)
	b := newBed(t, Config{LiveConfig: file})
	poll := func(held int) map[string]any {
		t.Helper()
		status, out, _ := b.call("GET", fmt.Sprint("/v1/config?version=", held), b.p.ClientKey(), "")
		if status != 200 || out["pollSeconds"] == nil {
			t.Fatalf("%d %v", status, out)
		}
		return out
	}
	speed := func(out map[string]any) any { v, _ := out["values"].(map[string]any); return v["speed"] }
	if out := poll(0); out["version"] != 1.0 || speed(out) != 5.0 {
		t.Errorf("first: %v", out)
	}
	if out := poll(1); out["unchanged"] != true || out["values"] != nil {
		t.Errorf("held: %v", out)
	}
	write(`{ "speed": `)
	if out := poll(1); out["unchanged"] != true {
		t.Errorf("half a file: %v", out)
	}
	write(`{ "speed": 6 }`)
	if out := poll(1); out["version"] != 2.0 || speed(out) != 6.0 {
		t.Errorf("changed: %v", out)
	}
	none := newBed(t, Config{})
	if status, out, _ := none.call("GET", "/v1/config", none.p.ClientKey(), ""); status != 200 || out["version"] != nil || len(out["values"].(map[string]any)) != 0 {
		t.Errorf("without a file: %d %v", status, out)
	}
	if status, _, _ := b.call("GET", "/v1/config", "", ""); status != 401 {
		t.Errorf("no credential: %d", status)
	}
	for _, text := range []string{"[1]", "null", "x"} {
		write(text)
		if _, err := ReadLiveConfig(file); err == nil {
			t.Errorf("%s is taken for a live config", text)
		}
	}
}
