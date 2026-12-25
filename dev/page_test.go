package dev

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/dev/platform"
)

func newSite(t *testing.T, folder string) *site {
	t.Helper()
	p, err := platform.New(t.Context(), platform.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return &site{folder: folder, api: p, rep: &report{out: t.Output(), log: t.Output()}}
}

func (s *site) get(t *testing.T, host, path string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+path, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	return w
}

func TestPage(t *testing.T) {
	dir := t.TempDir()
	for name, s := range map[string]string{"index.html": "<p>my game", "game.js": "1", ".env": "secret", "arena.json": `{"api":"live"}`} {
		write(t, filepath.Join(dir, name), s)
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".git", "config"), "secret")
	s := newSite(t, dir)
	for _, c := range []struct {
		host, path, holds string
		status            int
	}{
		{"localhost:8787", "/", "Add a player", 200},
		{"p1.localhost:8787", "/", "my game", 200},
		{"p1.localhost:8787", "/game.js", "1", 200},
		{"p1.localhost:8787", "/.env", "", 404},
		{"p1.localhost:8787", "/.git/config", "", 404},
		{"p1.localhost:8787", "/..%2f..%2fetc/passwd", "", 404},
		{"localhost:8787", "/game.js", "", 404},
		{"p2.localhost:8787", "/arena.json", `"api":"http://p2.localhost:8787"`, 200}, // not the folder's own
		{"192.168.1.5:8787", "/", "", 403},
		{"game.example", "/arena.json", "", 403},
	} {
		w := s.get(t, c.host, c.path)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.holds) {
			t.Errorf("%s%s: %d %.80s", c.host, c.path, w.Code, w.Body)
		}
	}
	if got := s.get(t, "p1.localhost", "/game.js").Header().Get("Content-Type"); !strings.HasPrefix(got, "text/javascript") {
		t.Errorf("game.js is %s", got)
	}
	w := s.get(t, "localhost:8787", "/arena.json", "Origin", "http://localhost:3000")
	if w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Error("a page on another port can't read /arena.json")
	}
	if w := s.get(t, "localhost:8787", "/arena.json", "Origin", "https://evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("another site reads /arena.json: %d", w.Code)
	}
	if w := newSite(t, "").get(t, "p1.localhost", "/"); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "--page") {
		t.Errorf("without a page: %d %s", w.Code, w.Body)
	}
}

// Each player added opens an address no tab has: the same one twice is one player.
func TestNextPlayer(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "index.html"), "game")
	s := newSite(t, dir)
	next := func() int {
		var st state
		if err := json.Unmarshal(s.get(t, "localhost:8787", "/arena/state").Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st.Next
	}
	for want := 1; want < 4; want++ {
		if got := next(); got != want {
			t.Fatalf("player %d opens p%d", want, got)
		}
		s.get(t, "p"+strconv.Itoa(want)+".localhost:8787", "/")
	}
	s.get(t, "p1.localhost:8787", "/") // a reload
	if got := next(); got != 4 {
		t.Errorf("after a reload: p%d", got)
	}
}

// The page listens on both addresses of this computer, and moves off a port that is taken.
func TestListenPage(t *testing.T) {
	first, port, err := listenPage(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range first {
		if a := l.Addr().String(); !strings.HasPrefix(a, "127.0.0.1:") && !strings.HasPrefix(a, "[::1]:") {
			t.Errorf("it listens on %s", a)
		}
	}
	second, other, err := listenPage(port)
	if err != nil || other == port {
		t.Errorf("a taken port: %d, %v", other, err)
	}
	for _, l := range append(first, second...) {
		_ = l.Close()
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"node_modules", ".git", "src"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(dir, "src", "a.js"), "1")
	w := &watcher{}
	w.follow(treeLook(dir, ""))
	out := make(chan string, 10)
	go w.run(t.Context(), out)
	for i := range 5 { // several files at once are one change
		write(t, filepath.Join(dir, "src", strconv.Itoa(i)+".js"), "1")
		time.Sleep(quiet / 5)
	}
	select {
	case name := <-out:
		if filepath.Base(name) != "0.js" {
			t.Errorf("told %s", name)
		}
	case <-time.After(testWait):
		t.Fatal("a change was not told")
	}
	write(t, filepath.Join(dir, "node_modules", "x.js"), "1")
	write(t, filepath.Join(dir, ".git", "x"), "1")
	write(t, filepath.Join(dir, "game.log"), "1")
	select {
	case name := <-out:
		t.Errorf("told %s", name)
	case <-time.After(3 * quiet):
	}
	if err := os.Remove(filepath.Join(dir, "src", "a.js")); err != nil {
		t.Fatal(err)
	}
	if name := <-out; filepath.Base(name) != "a.js" {
		t.Errorf("a removed file: %s", name)
	}
}
