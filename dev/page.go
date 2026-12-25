package dev

import (
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/runonflux/arena-oss/dev/platform"
)

// The page (page/index.html) is at http://localhost:<port>. Each player opens the game's own page at an address of its
// own, http://p1.localhost:<port> and on: a browser keeps what a page stores by its address, so two tabs are two players.

//go:embed page/index.html
var dashboard []byte

// Queue is the queue /arena.json names. Any other works as well.
const Queue = "default"

// site serves the page, the players' pages and the API, all on one port.
type site struct {
	folder string // the game's page, or ""
	api    *platform.Platform
	rep    *report
	opened atomic.Int64 // the highest player number whose page was opened
}

func (s *site) handler() http.Handler {
	api := s.api.Handler()
	return platform.LocalOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
		w.Header().Set("Cache-Control", "no-store") // a reload shows what was saved
		w.Header().Set("X-Content-Type-Options", "nosniff")
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/"):
			api.ServeHTTP(w, r)
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			http.Error(w, "arena dev: this address is only read", http.StatusMethodNotAllowed)
		case r.URL.Path == "/arena.json":
			s.config(w, r)
		case host != "localhost":
			s.player(w, r, host)
		case r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
			_, _ = w.Write(dashboard)
		case r.URL.Path == "/arena/state":
			after, _ := strconv.Atoi(r.URL.Query().Get("after")) // 0 for none
			st := s.rep.state(after)
			st.Waiting, st.Next, st.Page = s.api.Waiting(), int(s.opened.Load())+1, s.folder != ""
			reply(w, st)
		default:
			http.Error(w, "arena dev: nothing here. A player's page is at http://p1."+r.Host, http.StatusNotFound)
		}
	}))
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// config is /arena.json, which the game's page reads first: where the API is, the client key and the queue. A page on
// another port of this computer, as a bundler's own server has, may read it too.
func (s *site) config(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" { // it is local: platform.LocalOnly
		w.Header().Set("Access-Control-Allow-Origin", o)
		w.Header().Add("Vary", "Origin")
	}
	reply(w, map[string]string{"api": "http://" + r.Host, "clientKey": s.api.ClientKey(), "queue": Queue})
}

// types are set here, since Windows keeps its own table, in which a program may have made .js something no browser runs.
var types = map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json", ".wasm": "application/wasm", ".svg": "image/svg+xml"}

// player serves the game's own page to one player.
func (s *site) player(w http.ResponseWriter, r *http.Request, host string) {
	if s.folder == "" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "arena dev has no page of your game: start it with --page <folder>\n")
		return
	}
	for part := range strings.SplitSeq(r.URL.Path, "/") {
		if strings.HasPrefix(part, ".") { // .env, .git
			http.NotFound(w, r)
			return
		}
	}
	name := path.Clean(r.URL.Path)
	if name == "/" {
		if n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSuffix(host, ".localhost"), "p"), 10, 32); err == nil {
			for was := s.opened.Load(); n > was && !s.opened.CompareAndSwap(was, n); was = s.opened.Load() {
			}
		}
	}
	if t := types[strings.ToLower(path.Ext(name))]; t != "" {
		w.Header().Set("Content-Type", t)
	}
	http.FileServer(http.Dir(s.folder)).ServeHTTP(w, r)
}

const readHeader = 10 * time.Second
