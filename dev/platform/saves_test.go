package platform

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestSaves (arena plan P2.4 T35): players' saves here answer as the platform's do. arena's script compares the two call
// by call; this holds the rules it does not reach.
func TestSaves(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob := b.guest("ann"), b.guest("bob")
	at := func(g guest, slot string) string { return "/v1/players/" + g.id + "/saves/" + slot }
	put := func(slot, over, content string) (int, map[string]any) {
		status, out, _ := b.call("PUT", at(ann, slot), ann.token, fmt.Sprintf(`{"blob":%q,%s}`, base64.StdEncoding.EncodeToString([]byte(content)), over))
		return status, out
	}
	is := func(what string, status int, out map[string]any, want int, code string) {
		t.Helper()
		if got, _ := out["code"].(string); status != want || got != code {
			t.Errorf("%s: %d %v, want %d %s", what, status, out, want, code)
		}
	}
	version := func(out map[string]any) any { s, _ := out["save"].(map[string]any); return s["version"] }

	status, out := put("main", `"expectedVersion":0`, "one")
	is("a first save", status, out, 200, "")
	status, out = put("main", `"expectedVersion":0`, "lost")
	is("a second first save", status, out, 409, "version_conflict")
	status, out = put("main", `"expectedVersion":1`, "two")
	is("the next", status, out, 200, "")
	status, out, _ = b.call("GET", at(ann, "main"), ann.token, "")
	is("read", status, out, 200, "")
	if s := out["save"].(map[string]any); s["version"] != 2.0 || s["blob"] != base64.StdEncoding.EncodeToString([]byte("two")) || s["size"] != 3.0 {
		t.Errorf("read: %v", s)
	}
	status, out, _ = b.call("GET", at(ann, "main"), bob.token, "")
	is("another's", status, out, 403, "permission_denied")
	status, out, _ = b.call("DELETE", at(ann, "main")+"?expectedVersion=1", ann.token, "")
	is("a stale deletion", status, out, 409, "version_conflict")
	status, out, _ = b.call("DELETE", at(ann, "main")+"?expectedVersion=2", ann.token, "")
	is("a deletion", status, out, 204, "")
	if status, out = put("main", `"expectedVersion":0`, "three"); status != 200 || version(out) != 3.0 {
		t.Errorf("made again: %d %v, want version 3", status, out)
	}
	status, out = put("big", `"overwrite":true`, strings.Repeat("x", saveMaxBytes+1))
	is("too large", status, out, 429, "saves_max_bytes")
	for i := range savesPerPlayer - 1 {
		status, out = put(fmt.Sprint("s", i), `"overwrite":true`, "x")
		is("one more", status, out, 200, "")
	}
	status, out = put("last", `"overwrite":true`, "x")
	is("too many", status, out, 429, "saves_max_per_player")
	for i := 0; status != 429 || out["code"] != "writes_per_player"; i++ {
		if status, out = put("main", `"overwrite":true`, "x"); i > writesPerPlayer {
			t.Fatalf("no write refused after %d in a minute", i)
		}
	}

	// Names are used up by deleted saves too.
	s, now := newSaves(), time.Now()
	for i := range slotsPerPlayer {
		now = now.Add(writesWindow)
		v, no := s.put("p", fmt.Sprint("s", i), nil, expect{overwrite: true}, now)
		if no != nil {
			t.Fatal(no)
		}
		v.deleted = true
	}
	if _, no := s.put("p", "new", nil, expect{overwrite: true}, now); no == nil || no.code != "saves_max_slots" {
		t.Errorf("a name too many: %v", no)
	}
}

// TestSavesFromAPage: a page's PUT is asked about first, and allowed.
func TestSavesFromAPage(t *testing.T) {
	b := newBed(t, Config{})
	status, _, h := b.call("OPTIONS", "/v1/players/p_1/saves/main", "", "", "Origin", "http://p1.localhost:8787", "Access-Control-Request-Method", "PUT")
	if status != 204 || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "PUT") {
		t.Errorf("%d, methods %q", status, h.Get("Access-Control-Allow-Methods"))
	}
}
