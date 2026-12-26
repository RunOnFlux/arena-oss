package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// webFolder writes a browser game, with what must not be published beside it.
func webFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"index.html": "<p>duel</p>", "js/game.js": strings.Repeat("play();", 200), "logo.png": "\x89PNG",
		".env": "ARENA_TOKEN=secret", ".git/config": "[remote]", ".well-known/x.txt": "x"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// webAPI stands in for the public API's web operations: two parts, the first PUT of the second failing.
type webAPI struct {
	mu        sync.Mutex // parts come beside each other
	srv       *httptest.Server
	parts     [2][]byte
	puts      int
	published map[string]string // the PUT's path and body
	known     bool              // the version is stored already
	refuse    bool              // publishing is
}

func newWebAPI(t *testing.T) *webAPI {
	a := &webAPI{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		version := map[string]string{"webVersionId": "wv_1"}
		const up = "/v1/projects/prj_A/web-uploads"
		switch at := r.Method + " " + r.URL.Path; {
		case at == "POST "+up:
			var in struct{ Bytes string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			n, _ := strconv.Atoi(in.Bytes)
			if a.known {
				answer(map[string]any{"upload": map[string]any{}, "webVersion": version})
				return
			}
			half := n / 2
			answer(map[string]any{"upload": map[string]any{"uploadId": "upl_1", "parts": []map[string]any{
				{"index": 0, "bytes": strconv.Itoa(half), "path": "/blob/0"},
				{"index": 1, "offset": strconv.Itoa(half), "bytes": strconv.Itoa(n - half), "path": "/blob/1"}}}})
		case strings.HasPrefix(at, "PUT /blob/"):
			a.puts++
			b, _ := io.ReadAll(r.Body)
			i := int(at[len(at)-1] - '0')
			if i == 1 && a.parts[1] == nil {
				a.parts[1] = []byte{}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			a.parts[i] = b
			w.WriteHeader(http.StatusNoContent)
		case at == "POST "+up+"/upl_1/complete":
			answer(map[string]any{"webVersion": version})
		case strings.HasPrefix(at, "PUT /v1/projects/prj_A/environments/"):
			if a.refuse {
				w.WriteHeader(http.StatusForbidden)
				answer(map[string]string{"code": "no_right"})
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&a.published)
			a.published["path"] = strings.TrimPrefix(r.URL.Path, "/v1/projects/prj_A/environments/")
			answer(map[string]any{"site": map[string]string{"url": "https://duel-ab12c-staging.play.test"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(a.srv.Close)
	t.Setenv("ARENA_TOKEN", "a_token")
	t.Setenv("ARENA_API", a.srv.URL)
	t.Setenv("ARENA_PROJECT", "prj_A")
	return a
}

func TestDeployWeb(t *testing.T) {
	dir := webFolder(t)
	run := func(args ...string) (int, string, string) {
		var out, log bytes.Buffer
		code := runDeploy(context.Background(), args, &out, &log)
		return code, out.String(), log.String()
	}
	t.Run("published on staging", func(t *testing.T) {
		a := newWebAPI(t)
		code, out, log := run("--web", dir, "--client-key", "ck_1", "--queue", "duel")
		if code != 0 || out != "wv_1\n  staging    https://duel-ab12c-staging.play.test\n" || a.puts != 3 {
			t.Fatalf("exit %d, %d PUTs:\n%s%s", code, a.puts, out, log)
		}
		if p := a.published; p["path"] != "staging/web" || p["webVersionId"] != "wv_1" || p["clientKey"] != "ck_1" || p["queue"] != "duel" {
			t.Errorf("published %v", p)
		}
		b := bytes.Join(a.parts[:], nil)
		z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range z.File {
			names = append(names, f.Name)
		}
		if got := strings.Join(names, " "); got != ".well-known/x.txt index.html js/game.js logo.png" {
			t.Errorf("the ZIP holds %s", got)
		}
		if !strings.Contains(log, "left out 2 items") {
			t.Errorf("not told of what was left out:\n%s", log)
		}
		again, err := webZip(dir, io.Discard)
		if err != nil || !bytes.Equal(again, b) {
			t.Errorf("the same folder makes another ZIP (%v)", err)
		}
	})
	t.Run("known, on production, as JSON", func(t *testing.T) {
		a := newWebAPI(t)
		a.known = true
		code, out, _ := run("--web="+dir, "--web-env", "production", "--json")
		var d webDeployed
		if err := json.Unmarshal([]byte(out), &d); err != nil || code != 0 || d.Env != "production" || d.WebVersionID != "wv_1" || a.puts != 0 {
			t.Errorf("exit %d, %d PUTs: %s %v", code, a.puts, out, err)
		}
		if _, ok := a.published["clientKey"]; ok || a.published["path"] != "production/web" {
			t.Errorf("published %v", a.published)
		}
	})
	t.Run("upload only", func(t *testing.T) {
		a := newWebAPI(t)
		if code, out, _ := run("--web", dir, "--web-env", "none"); code != 0 || out != "wv_1\n" || a.published != nil {
			t.Errorf("exit %d: %s, published %v", code, out, a.published)
		}
	})
	t.Run("uploaded, not published", func(t *testing.T) {
		a := newWebAPI(t)
		a.refuse = true
		if code, _, log := run("--web", dir); code != 1 || !strings.Contains(log, "wv_1 is uploaded, but not published") {
			t.Errorf("exit %d: %s", code, log)
		}
	})
	t.Run("refused before anything is sent", func(t *testing.T) {
		a := newWebAPI(t)
		linked := webFolder(t)
		if err := os.Symlink("/etc/hosts", filepath.Join(linked, "hosts")); err != nil {
			t.Skip(err)
		}
		for want, args := range map[string][]string{"has no index.html": {"--web", t.TempDir()}, "is a link": {"--web", linked},
			"starts with ck_": {"--web", dir, "--client-key", "sk_1"}, "staging, production or none": {"--web", dir, "--web-env", "prod"}} {
			if code, _, log := run(args...); code == 0 || !strings.Contains(log, want) {
				t.Errorf("%v: exit %d: %s", args, code, log)
			}
		}
		if a.puts != 0 || a.published != nil {
			t.Error("something was sent")
		}
	})
}
