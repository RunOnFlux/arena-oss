// Package dev is `arena dev` (arena plan P2.5-arena-dev): it builds and runs a game's server on the studio's own computer,
// stands in for FluxArena, and serves a page that opens players in browser tabs. Nothing is uploaded, and nothing listens
// beyond this computer.
package dev

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/dev/platform"
	"github.com/runonflux/arena-oss/dev/proc"
	"github.com/runonflux/arena-oss/framework/transport"
)

// The defaults of Options.
const (
	DefaultPort    = 8787
	DefaultMatches = 5
)

const (
	serverGrace  = 3 * time.Second // for a server that is stopped to end its matches and tell its players
	botGrace     = time.Second
	helloWait    = 10 * time.Second // then it is said that no hello came
	cmdHelloWait = time.Minute      // the same for a command, which may compile first, as go run does
	longest      = 10 * time.Second // between two starts of a program that ends again and again
	lastWords    = 500 * time.Millisecond
	removeTries  = 20 // Windows may hold a program's file for a moment after it ended
)

// backoff is the wait before a program that failed so many times in a row is started again: 1, 2, 4, 8, then 10 s.
func backoff(fails int) time.Duration {
	return min(time.Second<<min(fails, 4), longest) //nolint:mnd // past it, longest is less
}

// Options are what `arena dev` was asked.
type Options struct {
	// Dir is the game's folder: a Go main package, which is built, or where Cmd is run.
	Dir, Cmd string
	// Env are more variables for the server, KEY=VALUE.
	Env []string
	// Matchmaking is how matches form. Its Key and On are set here.
	Matchmaking platform.Config
	// Matches is how many matches the server plays at once; 0 is what it says itself, up to 5. MatchPorts are the ports of
	// each, one named game by default.
	Matches    int
	MatchPorts []platform.Port
	// Ways are how players connect. By default the framework's when Framework finds it, else udp, as for a build.
	Ways      []platform.Way
	Framework func(ctx context.Context) bool
	MaxMatch  time.Duration
	// Port is the page's (8787), Page the folder of the game's own page.
	Port int
	Page string
	// Bots is how many copies of BotCmd run.
	Bots   int
	BotCmd string
	// NoWatch leaves the server as it is when its sources change.
	NoWatch bool
	// ExitAfter ends the run after so many matches, or at the first thing that goes wrong. Timeout ends any run.
	ExitAfter int
	Timeout   time.Duration
	// JSON prints events on Out, a line each, and all else on Log.
	JSON     bool
	Out, Log io.Writer
	// KeyFile keeps the key of this computer's sessions; by default it is in the user's cache folder.
	KeyFile string

	helloWait time.Duration // shorter in tests
}

// runner is one run of arena dev.
type runner struct {
	o     Options
	rep   *report
	api   *platform.Platform
	url   string // the page's, and the API's
	work  string // the folder of all it writes
	watch *watcher

	exe      string // the server's program, of the last build that worked
	builds   int
	ways     []platform.Way
	waysFrom string
	fails    int // the server's, in a row
	ended    chan bool
	serves   chan struct{} // closed once a server was ready for the first time
}

// server is one run of the game's server.
type server struct {
	proc   *proc.Proc
	slot   *platform.Server
	agent  *http.Server
	url    string // the agent's
	exe    string
	began  time.Time
	before int // the log's last line before it
}

// Run runs the game until ctx ends, or as ExitAfter and Timeout say, and answers whether all went well. Its error is why
// it could not start. When it returns, every program it started has ended and what it wrote is removed.
func Run(ctx context.Context, o Options) (ok bool, err error) {
	if o.helloWait == 0 {
		o.helloWait = helloWait
		if o.Cmd != "" {
			o.helloWait = cmdHelloWait
		}
	}
	if o.Dir, err = filepath.Abs(o.Dir); err != nil {
		return false, err
	}
	if fi, err := os.Stat(o.Dir); err != nil {
		return false, err
	} else if !fi.IsDir() {
		return false, fmt.Errorf("%s is no folder", o.Dir)
	}
	if o.Page != "" {
		if o.Page, err = filepath.Abs(o.Page); err != nil {
			return false, err
		}
		if _, err := os.Stat(filepath.Join(o.Page, "index.html")); err != nil {
			return false, fmt.Errorf("--page: %w", err)
		}
	}
	if f := &o.Matchmaking.LiveConfig; *f != "" {
		if *f, err = filepath.Abs(*f); err != nil {
			return false, err
		}
		if _, err := platform.ReadLiveConfig(*f); err != nil {
			return false, fmt.Errorf("--live-config: %w", err)
		}
	}
	if o.Cmd == "" {
		if err := needsGo(ctx, o.Dir); err != nil {
			return false, err
		}
	}
	r := &runner{o: o, rep: &report{out: o.Out, log: o.Log, json: o.JSON, server: "starting"}, ended: make(chan bool, 1), serves: make(chan struct{})}
	if r.work, err = os.MkdirTemp("", "arena-local-"); err != nil {
		return false, err
	}
	defer func() { remove(r.work) }()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	r.o.Matchmaking.Key, r.o.Matchmaking.On = computerKey(o.KeyFile), r.heard()
	if r.api, err = platform.New(ctx, r.o.Matchmaking); err != nil {
		return false, err
	}
	listeners, port, err := listenPage(o.Port)
	if err != nil {
		return false, err
	}
	r.url = "http://localhost:" + strconv.Itoa(port)
	page := &http.Server{Handler: (&site{folder: r.o.Page, api: r.api, rep: r.rep}).handler(), ReadHeaderTimeout: readHeader}
	defer func() { _ = page.Close() }()
	for _, l := range listeners {
		go func() { _ = page.Serve(l) }()
	}
	if o.Port != 0 && port != o.Port {
		r.rep.note(fmt.Sprintf("port %d is taken: the page is on %d. --port <n> asks for another", o.Port, port))
	}
	r.rep.say(Event{Event: evPage, URL: r.url, API: r.url, ClientKey: r.api.ClientKey(), Queue: Queue})
	return r.run(ctx), nil
}

// computerKey is a key made once for this computer, so that browser tabs left open go on after arena dev is started again.
// Where it can't be kept, each run has its own.
func computerKey(file string) []byte {
	const size = 32
	if file == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return nil
		}
		file = filepath.Join(dir, "fluxarena", "arena-dev.key")
	}
	if b, err := os.ReadFile(file); err == nil && len(b) == size { //nolint:gosec // its own file
		return b
	}
	b := make([]byte, size)
	_, _ = rand.Read(b)
	if os.MkdirAll(filepath.Dir(file), 0o700) == nil {
		_ = os.WriteFile(file, b, 0o600)
	}
	return b
}

// heard turns the matches' events into the report's, and counts how they ended.
func (r *runner) heard() func(platform.Event) {
	over := 0
	serves := sync.OnceFunc(func() { close(r.serves) })
	return func(e platform.Event) {
		out := Event{Event: e.Type, MatchID: e.MatchID, Queue: e.Queue, Players: e.Players, How: e.How, Reason: e.Reason, Results: e.Results}
		switch e.Type {
		case platform.Hello:
			if e.Matches == 0 {
				r.wrong("the server says level 0 in its hello. arena dev follows matches by what a server of level 1 tells, so it gives this one none: try it on staging")
			}
			return
		case platform.Ready:
			many := fmt.Sprintf("%d matches at once", e.Matches)
			if e.Matches == 1 {
				many = "one match at a time"
			}
			r.rep.say(Event{Event: evRunning, Message: many + ". Players connect by " + r.waysFrom})
			serves()
			return
		case platform.Logged:
			for _, l := range e.Lines {
				r.rep.line("game", l)
			}
			return
		case platform.Ended:
			ok := !e.Bad
			out.OK, out.DurationS = &ok, &e.DurationS
			over++
		}
		r.rep.say(out)
		if e.Type == platform.Ended && (e.Bad || over == r.o.ExitAfter) {
			r.finish(!e.Bad)
		}
	}
}

// finish ends a run with ExitAfter.
func (r *runner) finish(ok bool) {
	if r.o.ExitAfter == 0 {
		return
	}
	select {
	case r.ended <- ok:
	default:
	}
}

// wrong says what went wrong, which ends a run with ExitAfter.
func (r *runner) wrong(message string, log ...string) {
	r.rep.say(Event{Event: evError, Message: message, Log: log})
	r.finish(false)
}

// run builds, starts and replaces the server until ctx ends.
func (r *runner) run(ctx context.Context) bool {
	changes := make(chan string, 1)
	if !r.o.NoWatch && r.o.ExitAfter == 0 {
		r.watch = &watcher{}
		r.sources(ctx)
		go r.watch.run(ctx, changes)
	}
	var timeout <-chan time.Time
	if r.o.Timeout > 0 {
		timeout = time.After(r.o.Timeout)
	}
	botsCtx, stopBots := context.WithCancel(ctx)
	defer stopBots()

	var (
		cur   *server
		again <-chan time.Time // when a server that ended is started again
		hello <-chan time.Time // when its hello is late
	)
	start := func() {
		again = nil
		var err error
		if cur, err = r.start(); err != nil {
			r.wrong("the server could not be started: " + err.Error())
			again = time.After(backoff(r.fails))
			r.fails++
			return
		}
		hello = time.After(r.o.helloWait)
	}
	stop := func(reason string) {
		if cur != nil {
			r.stop(cur, reason)
			cur = nil
		}
		again, hello = nil, nil
	}
	if r.build(ctx) {
		start()
	}
	if r.o.Bots > 0 {
		all := r.bots(botsCtx, func() { r.finish(false) })
		defer all.Wait()
		defer stopBots()
	}
	defer func() { stop("arena dev ended") }()
	for {
		var gone <-chan struct{}
		var broken <-chan string
		if cur != nil {
			gone, broken = cur.proc.Done(), cur.slot.Broken()
		}
		select {
		case <-ctx.Done():
			return r.o.ExitAfter == 0
		case <-timeout:
			r.rep.say(Event{Event: evError, Message: fmt.Sprintf("it is not over after %s (--timeout)", r.o.Timeout)})
			return false
		case ok := <-r.ended:
			time.Sleep(lastWords) // what the programs still print
			return ok
		case file := <-changes:
			if rel, err := filepath.Rel(r.o.Dir, file); err == nil {
				file = rel
			}
			r.rep.note(file + " changed")
			if !r.build(ctx) {
				continue
			}
			stop("replaced by the new version")
			r.fails = 0
			start()
		case <-again:
			start()
		case <-hello:
			hello = nil
			if !cur.slot.SaidHello() {
				r.wrong(fmt.Sprintf("the server has not said hello in %s: it calls POST <AGENT_URL>/v1/hello, and its AGENT_URL is %s. A server that says nothing (level 0) plays on staging only", r.o.helloWait, cur.url),
					r.rep.tail("game", cur.before)...)
			}
		case why := <-broken:
			r.wrong("the server is started again: " + why)
			stop("the server did not answer")
			start()
		case <-gone:
			ended := cur.proc.Err()
			if time.Since(cur.began) >= longest {
				r.fails = 0
			}
			wait := backoff(r.fails)
			r.fails++
			how, tail := "it ended by itself, with exit code 0", []string(nil)
			if ended != nil {
				how, tail = "it ended by itself: "+ended.Error(), r.rep.tail("game", cur.before)
			}
			stop("the server stopped")
			r.rep.say(Event{Event: evStopped, Message: fmt.Sprintf("%s. It is started again in %s", how, wait), Log: tail})
			if ended != nil {
				r.finish(false)
			}
			again = time.After(wait)
		}
	}
}

// build makes the server's program, and says whether there is one to start. A build that fails leaves the one there is.
func (r *runner) build(ctx context.Context) bool {
	if r.o.Cmd != "" {
		r.findWays(ctx)
		return true
	}
	r.rep.doing("building")
	began := time.Now()
	r.builds++
	// A name of its own for each: Windows can't replace a program that runs.
	out := filepath.Join(r.work, "bin", exe("server-"+strconv.Itoa(r.builds)))
	_, err := goCmd(ctx, r.o.Dir, "build", "-trimpath", "-o", out, ".")
	r.sources(ctx)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		message := "the build failed"
		if r.exe != "" {
			message += ": the server before goes on"
			r.rep.doing("running the version before the last change")
		} else {
			r.rep.doing("not built")
		}
		r.wrong(message, strings.Split(err.Error(), "\n")...)
		return false
	}
	r.exe = out
	r.findWays(ctx)
	r.rep.say(Event{Event: evBuilt, DurationMs: time.Since(began).Milliseconds()})
	return true
}

// findWays settles how players connect, as a build of the server gets it.
func (r *runner) findWays(ctx context.Context) {
	if r.ways != nil {
		return
	}
	from := ""
	switch {
	case len(r.o.Ways) > 0:
		r.ways = r.o.Ways
	case r.o.Framework != nil && r.o.Framework(ctx):
		r.ways, from = []platform.Way{{Type: "webtransport", Path: transport.DefaultPath}, {Type: "ws", Path: transport.DefaultPath}}, " (our framework's default)"
	default:
		r.ways, from = []platform.Way{{Type: "udp"}}, " (nothing was said: --transport names others)"
	}
	names := make([]string, len(r.ways))
	for i, w := range r.ways {
		names[i] = w.String()
	}
	r.waysFrom = strings.Join(names, ", ") + from
}

// sources looks at what the server is made of now.
func (r *runner) sources(ctx context.Context) {
	if r.watch == nil {
		return
	}
	if r.o.Cmd != "" {
		r.watch.follow(treeLook(r.o.Dir, r.o.Page))
		return
	}
	folders, files := goSources(ctx, r.o.Dir)
	if len(folders) == 0 { // it does not read as it is: the folder itself is where it is mended
		folders = []string{r.o.Dir}
	}
	r.watch.follow(goLook(folders, files))
}

// start runs the server as on a slot: with its agent, its ports and its folder.
func (r *runner) start() (*server, error) {
	volume := filepath.Join(r.work, "volume")
	home := filepath.Join(volume, "home")
	if err := os.RemoveAll(filepath.Join(volume, ".arena")); err != nil { // the server before's
		return nil, err
	}
	for _, dir := range []string{home, filepath.Join(volume, "logs"), filepath.Join(volume, "crash")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
	}
	matches, each := r.o.Matches, max(len(r.o.MatchPorts), 1)
	if matches == 0 {
		matches = DefaultMatches
	}
	ports, err := gamePorts(matches * each)
	if err != nil {
		return nil, err
	}
	slot, err := r.api.Serve(platform.ServerConfig{DataDir: volume, Ports: ports, MatchPorts: r.o.MatchPorts, Matches: matches,
		Given: r.o.Matches > 0, Ways: r.ways, MaxMatch: r.o.MaxMatch})
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		slot.Close("")
		return nil, err
	}
	s := &server{slot: slot, exe: r.exe, began: time.Now(), before: r.rep.lastLine(), url: "http://" + l.Addr().String(),
		agent: &http.Server{Handler: onlyPrograms(l.Addr().String(), slot.Handler()), ReadHeaderTimeout: readHeader}}
	go func() { _ = s.agent.Serve(l) }()
	list := make([]string, len(ports))
	for i, p := range ports {
		list[i] = strconv.Itoa(p)
	}
	env := append(r.env(), "AGENT_URL="+s.url, "ARENA_PORTS="+strings.Join(list, ","), "ARENA_DATA_DIR="+home,
		"GAME_LOG_DIR="+filepath.Join(volume, "logs"), "GAME_DUMP_DIR="+filepath.Join(volume, "crash"), transport.ListenEnv+"=127.0.0.1")
	o := proc.Options{Path: r.exe, Dir: home, Env: append(env, r.o.Env...), Line: func(line string) { r.rep.line("game", line) }}
	if r.o.Cmd != "" {
		o.Path, o.Shell, o.Dir = "", r.o.Cmd, r.o.Dir
	}
	r.rep.doing("starting the server")
	if s.proc, err = proc.Start(o); err != nil {
		slot.Close("")
		_ = s.agent.Close()
		return nil, err
	}
	return s, nil
}

// onlyPrograms keeps pages from the agent's address: it is the server's alone.
func onlyPrograms(addr string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr || r.Header.Get("Origin") != "" {
			http.Error(w, "this is the game server's address, not a page's", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// env is the studio's environment without what no server or bot has on FluxArena: its own token. quic-go's advice on the
// system's buffers is for servers with many players, and would come with every start.
func (r *runner) env() []string {
	out := []string{"QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING=true"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ARENA_TOKEN=") {
			out = append(out, kv)
		}
	}
	return out
}

// stop ends a server, and with it its matches.
func (r *runner) stop(s *server, reason string) {
	s.slot.Drain(reason)
	s.proc.Stop(serverGrace)
	s.slot.Close(reason)
	_ = s.agent.Close()
	if s.exe != "" && s.exe != r.exe {
		remove(s.exe)
	}
}

// remove deletes a file or folder of a program that has just ended.
func remove(name string) {
	for range removeTries {
		if err := os.RemoveAll(name); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(lookEvery)
	}
}
