package dev

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/dev/platform"
	"github.com/runonflux/arena-oss/sdk/go/api"
)

const testWait = time.Minute

// studio is a run of arena dev on a game in a folder of its own.
type studio struct {
	t      *testing.T
	dir    string
	events chan Event
	seen   []Event
	stop   context.CancelFunc
	ended  chan struct{}
	ok     bool
	err    error
}

func gameSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "game", "main.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, name, s string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// open starts arena dev on the game.
func open(t *testing.T, o Options) *studio {
	t.Helper()
	s := &studio{t: t, dir: t.TempDir(), events: make(chan Event, 1000), ended: make(chan struct{})}
	write(t, filepath.Join(s.dir, "go.mod"), "module example.com/game\n\ngo 1.27\n")
	write(t, filepath.Join(s.dir, "main.go"), gameSource(t))
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("ARENA_TOKEN", "ak_secret")
	r, w := io.Pipe()
	o.Dir, o.JSON, o.Out, o.Log, o.KeyFile = s.dir, true, w, t.Output(), filepath.Join(t.TempDir(), "key")
	if o.Matchmaking.Players == 0 {
		o.Matchmaking.Players = 1
	}
	ctx, stop := context.WithCancel(t.Context())
	s.stop = stop
	go func() {
		defer close(s.events)
		for d := json.NewDecoder(r); ; {
			var e Event
			if d.Decode(&e) != nil {
				return
			}
			s.events <- e
		}
	}()
	go func() {
		defer close(s.ended)
		defer func() { _ = w.Close() }()
		s.ok, s.err = Run(ctx, o)
	}()
	t.Cleanup(s.close)
	return s
}

func (s *studio) close() {
	s.stop()
	<-s.ended
}

// next waits for an event of the kind, from where the last one was found.
func (s *studio) next(kind string) Event {
	s.t.Helper()
	timeout := time.After(testWait)
	for {
		select {
		case e, more := <-s.events:
			if !more {
				s.t.Fatalf("it ended with no %s event: %v, after %+v", kind, s.err, s.seen)
			}
			s.seen = append(s.seen, e)
			if e.Event == kind {
				return e
			}
		case <-timeout:
			s.t.Fatalf("no %s event, after %+v", kind, s.seen)
		}
	}
}

// player queues a new player.
func (s *studio) player(page Event, device string) {
	s.t.Helper()
	c := api.New(api.Options{URL: page.API, ClientKey: page.ClientKey, DeviceID: device})
	if _, err := c.SignIn(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	if _, err := c.CreateTicket(s.t.Context(), page.Queue); err != nil {
		s.t.Fatal(err)
	}
}

// match plays one match, and answers its end.
func (s *studio) match(page Event, device string) Event {
	s.t.Helper()
	s.player(page, device)
	return s.next(platform.Ended)
}

// A saved change is played by the next match. A build that fails leaves the server as it is. The server before does not go
// on beside the new one, and nothing is left at the end.
func TestChange(t *testing.T) {
	s := open(t, Options{})
	page := s.next(evPage)
	s.next(evRunning)
	first := s.match(page, "a")
	if first.Results["version"] != "v1" || !*first.OK {
		t.Fatalf("the first match: %+v", first)
	}
	if first.Results["token"] != "" {
		t.Error("the server got the studio's ARENA_TOKEN")
	}

	source := filepath.Join(s.dir, "main.go")
	write(t, source, gameSource(t)+"\nthis is no Go\n")
	if e := s.next(evError); !strings.Contains(e.Message, "goes on") || !strings.Contains(strings.Join(e.Log, "\n"), "main.go") {
		t.Errorf("the failed build: %+v", e)
	}
	if e := s.match(page, "b"); e.Results["version"] != "v1" {
		t.Errorf("after a failed build: %+v", e)
	}

	write(t, source, strings.Replace(gameSource(t), `"v1"`, `"v2"`, 1))
	s.next(evRunning)
	second := s.match(page, "c")
	if second.Results["version"] != "v2" {
		t.Errorf("after the change: %+v", second)
	}
	if !runs(t, second) {
		t.Error("the new server does not say who it is, so this test cannot tell whether the one before is gone")
	}
	if runs(t, first) {
		t.Errorf("the server before still has port %v", first.Results["port"])
	}
	if old, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "arena-local-*", "bin", "*")); runtime.GOOS != "windows" && len(old) != 1 {
		t.Errorf("programs kept: %v", old)
	}

	s.close()
	if runs(t, second) {
		t.Error("the server outlived arena dev")
	}
	if left, _ := os.ReadDir(os.Getenv("TMPDIR")); slices.ContainsFunc(left, func(d os.DirEntry) bool { return strings.HasPrefix(d.Name(), "arena-local-") }) {
		t.Error("it left its files")
	}
}

// runs is whether the server that played e still has its port. Another program may have it since: the tests of other
// packages take the same ports.
func runs(t *testing.T, e Event) bool {
	t.Helper()
	port, _ := e.Results["port"].(string)
	pid, _ := e.Results["pid"].(string)
	if port == "" || pid == "" {
		t.Fatalf("the match does not name its server: %+v", e)
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	said, _ := io.ReadAll(c)
	return string(said) == pid
}

// A match in play ends with the server it is on, and says why.
func TestChangeEndsMatch(t *testing.T) {
	s := open(t, Options{Env: []string{"TURN=1h"}})
	page := s.next(evPage)
	s.next(evRunning)
	s.player(page, "a")
	s.next(platform.Formed)
	time.Sleep(time.Second) // the server confirms it
	write(t, filepath.Join(s.dir, "main.go"), strings.Replace(gameSource(t), `"v1"`, `"v2"`, 1))
	if e := s.next(platform.Ended); *e.OK || !strings.Contains(e.Reason, "new version") {
		t.Errorf("the match in play: %+v", e)
	}
	s.next(evRunning)
}

// A server that ends by itself is started again, and its last lines are told. Bots wait for one that plays.
func TestCrash(t *testing.T) {
	s := open(t, Options{Env: []string{"CRASH=1"}, NoWatch: true, Bots: 1, BotCmd: "exit 3"})
	for range 2 {
		if e := s.next(evStopped); !strings.Contains(e.Message, "exit status 7") || !slices.Contains(e.Log, "the last words") {
			t.Errorf("%+v", e)
		}
	}
	if slices.ContainsFunc(s.seen, func(e Event) bool { return e.Event == evError }) {
		t.Errorf("a bot started with no server to play on: %+v", s.seen)
	}
	for i, want := range []time.Duration{1, 2, 4, 8, 10, 10} {
		if got := backoff(i); got != want*time.Second {
			t.Errorf("wait %d is %s", i, got)
		}
	}
}

func TestNoHello(t *testing.T) {
	s := open(t, Options{Env: []string{"SILENT=1"}, helloWait: 300 * time.Millisecond})
	if e := s.next(evError); !strings.Contains(e.Message, "has not said hello") || !strings.Contains(e.Message, "AGENT_URL is http://127.0.0.1:") {
		t.Errorf("%+v", e)
	}
}

// A run with ExitAfter is good only when every match ended by itself. The server is started with a command, whose child it
// is.
func TestExitAfter(t *testing.T) {
	s := open(t, Options{Cmd: "go run .", ExitAfter: 2})
	page := s.next(evPage)
	s.match(page, "a")
	last := s.match(page, "b")
	<-s.ended
	if !s.ok || s.err != nil {
		t.Errorf("%v %v", s.ok, s.err)
	}
	if runs(t, last) {
		t.Error("the command's child outlived arena dev")
	}
	bad := open(t, Options{Env: []string{"CRASH=1"}, ExitAfter: 1})
	<-bad.ended
	if bad.ok {
		t.Error("a server that crashed is a good run")
	}
	late := open(t, Options{ExitAfter: 1, Timeout: 100 * time.Millisecond})
	<-late.ended
	if late.ok {
		t.Error("a run that timed out is a good one")
	}
}

func TestNotAServer(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go.mod"), "module example.com/x\n\ngo 1.27\n")
	write(t, filepath.Join(dir, "x.go"), "package x\n")
	for _, d := range []string{dir, filepath.Join(dir, "none"), t.TempDir()} {
		if _, err := Run(t.Context(), Options{Dir: d, Out: io.Discard, Log: io.Discard, KeyFile: filepath.Join(dir, "key")}); err == nil {
			t.Errorf("%s was taken for a server", d)
		}
	}
}
