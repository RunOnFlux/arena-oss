package code

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

// makeBundle writes a Go bundle whose server is body, and returns its bytes and SHA-256.
func makeBundle(t *testing.T, body []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	if _, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server",
		Args: []string{"-x"}, Tool: bundle.Tool{Name: "arena build", Version: "test"}},
		fstest.MapFS{"server": {Data: body, Mode: 0o755}, "assets/map.txt": {Data: []byte("map")}}); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(s[:])
}

func randomBytes(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// store is the links' side: artifacts behind edge, as the agent sees it.
type store struct {
	mu      sync.Mutex
	blobs   map[string][]byte // by sha
	tokens  map[string]token
	n       int
	links   atomic.Int32
	gets    atomic.Int32
	ranged  atomic.Int32
	cutOnce map[string]int // sha: serve only this many bytes on the next GET, then end the link
	stall   map[string]int // sha: serve only this many bytes on the next GET, then hang until the agent goes
	stalled chan struct{}  // a stalled GET has sent its bytes
	ttl     time.Duration
	srv     *httptest.Server
}

type token struct {
	sha     string
	expires time.Time
}

func newStore(t *testing.T) *store {
	s := &store{blobs: map[string][]byte{}, tokens: map[string]token{}, cutOnce: map[string]int{}, ttl: time.Minute,
		stall: map[string]int{}, stalled: make(chan struct{}, 1)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *store) serve(w http.ResponseWriter, r *http.Request) {
	s.gets.Add(1)
	s.mu.Lock()
	tok, ok := s.tokens[strings.TrimPrefix(r.URL.Path, "/blob/")]
	b := s.blobs[tok.sha]
	cut, isCut := s.cutOnce[tok.sha]
	if isCut {
		delete(s.cutOnce, tok.sha)
	}
	stall, isStall := s.stall[tok.sha]
	if isStall {
		delete(s.stall, tok.sha)
	}
	s.mu.Unlock()
	if !ok || time.Now().After(tok.expires) {
		http.Error(w, `{"code":"bad_token"}`, http.StatusUnauthorized)
		return
	}
	from := 0
	if rg := r.Header.Get("Range"); rg != "" {
		s.ranged.Add(1)
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		if err != nil || n >= len(b) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		from = n
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(b)-1, len(b)))
		w.Header().Set("Content-Length", strconv.Itoa(len(b)-n))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(http.StatusOK)
	}
	body := b[from:]
	if isStall && stall < len(body) {
		_, _ = w.Write(body[:stall])
		w.(http.Flusher).Flush()
		s.stalled <- struct{}{}
		<-r.Context().Done()
		return
	}
	if isCut && cut < len(body) {
		_, _ = w.Write(body[:cut])
		// The link expires mid-download: the connection ends short of Content-Length.
		hj, ok := w.(http.Hijacker)
		if ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
			}
		}
		return
	}
	_, _ = w.Write(body)
}

func (s *store) link(_ context.Context, sha string) (*natsapi.CodeLink, error) {
	s.links.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blobs[sha]; !ok {
		return &natsapi.CodeLink{Error: "not_current"}, nil
	}
	s.n++
	tok := "t" + strconv.Itoa(s.n)
	s.tokens[tok] = token{sha: sha, expires: time.Now().Add(s.ttl)}
	return &natsapi.CodeLink{Url: s.srv.URL + "/blob/" + tok}, nil
}

func (s *store) put(b []byte) string {
	h := sha256.Sum256(b)
	sha := hex.EncodeToString(h[:])
	s.mu.Lock()
	s.blobs[sha] = b
	s.mu.Unlock()
	return sha
}

// slotCode is a slot config's code for a version of b.
func slotCode(sha string, b []byte) *natsapi.SlotCode {
	return &natsapi.SlotCode{BuildId: "bld_x", CodeVersionId: "cv_x", Sha256: sha, Bytes: uint64(len(b)), Runtime: "go",
		RuntimeApi: 1, Env: []string{"MODE=duel"}, MaxFiles: 100, MaxUnpackedBytes: 64 << 20, CacheBytes: 256 << 20,
		GoMemLimit: "100MiB", GoMaxProcs: 1, Retry: durationpb.New(50 * time.Millisecond),
		LauncherLost: durationpb.New(time.Hour),
		Launcher: &natsapi.LauncherSettings{UserFirst: 210000, UserLast: 219999, StopGrace: durationpb.New(time.Second),
			BackoffFirst: durationpb.New(time.Second), BackoffMax: durationpb.New(time.Minute), CrashLoopCount: 5,
			CrashLoopWindow: durationpb.New(time.Minute), Processes: 256, OpenFiles: 1024,
			KillEvery: durationpb.New(10 * time.Millisecond), LogLineBytes: 4096, LogQueueLines: 1000}}
}

type harness struct {
	t      *testing.T
	m      *Manager
	st     *store
	game   string
	cache  string
	idle   atomic.Bool
	held   atomic.Bool
	logs   chan launcherapi.LogLine
	key    []byte
	api    *httptest.Server
	cancel context.CancelFunc
	done   chan struct{}
	now    func() time.Time
}

func start(t *testing.T, st *store, cache string) *harness {
	t.Helper()
	return startIn(t, st, cache, t.TempDir())
}

// startIn is start on a game's volume that is there already; "" for a new one.
func startIn(t *testing.T, st *store, cache, game string) *harness {
	t.Helper()
	if game == "" {
		game = t.TempDir()
	}
	h := &harness{t: t, st: st, game: game, cache: cache, logs: make(chan launcherapi.LogLine, 100),
		key: bytes.Repeat([]byte{7}, launcherapi.KeyBytes), now: time.Now}
	if h.cache == "" {
		h.cache = t.TempDir()
	}
	h.idle.Store(true)
	m, err := New(Config{CacheDir: h.cache, GameDir: h.game, Link: st.link, Idle: h.idle.Load,
		Hold: h.held.Store, Logs: func(_ string, ls []launcherapi.LogLine) {
			for _, l := range ls {
				h.logs <- l
			}
		}, Ports: []int{7001}, Now: func() time.Time { return h.now() }, PollHold: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	m.SetKey(h.key)
	h.api = httptest.NewServer(m.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	go func() { m.Run(ctx); close(h.done) }()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) stop() {
	h.cancel()
	<-h.done
	h.api.Close()
}

// launcher is a launcher that reports every desired state as running, as the real one does once the game starts.
func (h *harness) launcher(ctx context.Context, state launcherapi.State) {
	c := &launcherapi.Client{URL: h.api.URL, Key: hex.EncodeToString(h.key)}
	var after uint64
	for ctx.Err() == nil {
		d, err := c.Desired(ctx, after)
		if err != nil {
			continue
		}
		after = d.Generation
		a := launcherapi.Actual{Generation: d.Generation, State: state, Version: d.Version, PID: 42, Landlock: 4}
		if state == launcherapi.StateFailed {
			a.Reason, a.Detail = launcherapi.ReasonCrashLoop, "5 crashes in 1m0s"
		}
		_ = c.Report(ctx, a)
		_ = c.Logs(ctx, []launcherapi.LogLine{{Source: launcherapi.SourceStdout, At: time.Now(), Text: "listening on 7001"}})
	}
}

// cleaningLauncher is a launcher that runs what it is told and cleans when asked, unless dirty; it counts the cleans.
func (h *harness) cleaningLauncher(ctx context.Context, dirty *atomic.Bool, cleans *atomic.Int32) {
	c := &launcherapi.Client{URL: h.api.URL, Key: hex.EncodeToString(h.key)}
	var after uint64
	for ctx.Err() == nil {
		d, err := c.Desired(ctx, after)
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		after = d.Generation
		a := launcherapi.Actual{Generation: d.Generation, State: launcherapi.StateIdle}
		switch {
		case d.Action == launcherapi.ActionRun:
			a.State, a.Version, a.PID = launcherapi.StateRunning, d.Version, 42
		case d.Action == launcherapi.ActionClean && dirty.Load():
			a.State, a.Reason, a.Detail = launcherapi.StateFailed, launcherapi.ReasonNotClean, "processes left"
		case d.Action == launcherapi.ActionClean:
			cleans.Add(1)
			a.State = launcherapi.StateClean
		}
		_ = c.Report(ctx, a)
	}
}

// wait waits until the announced state is st for sha.
func (h *harness) wait(sha string, st natsapi.CodeState_State) *natsapi.CodeState {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := h.m.State()
		if s.GetSha256() == sha && s.GetState() == st {
			return s
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("state %v, want %.8s %s", s, sha, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAgentCode(t *testing.T) {
	t.Run("fetch-and-run", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("#!server"))
		st.put(b)
		h := start(t, st, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		if !h.held.Load() {
			t.Error("the slot is not held before its code runs")
		}
		s := h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		if s.GetRunning() != sha || s.GetLandlock() != 4 || len(s.GetCached()) != 1 {
			t.Errorf("announced %v", s)
		}
		if h.held.Load() {
			t.Error("the slot is held while its code runs")
		}
		got, err := os.ReadFile(filepath.Join(h.game, ".arena", "code", sha, "server"))
		if err != nil || string(got) != "#!server" {
			t.Fatalf("the code in the game's volume: %q %v", got, err)
		}
		if fi, err := os.Stat(filepath.Join(h.game, ".arena", "code", sha, "server")); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("the entry's mode: %v %v", fi, err)
		}
		d, _ := backend{h.m}.Desired(context.Background(), 0)
		if d.Entry != "server" || d.Args[0] != "-x" || d.UID < 210000 || d.UID > 219999 || d.Env[0] != "MODE=duel" ||
			d.Ports[0] != 7001 || d.GoMemLimit != "100MiB" || d.Settings.CrashLoopCount != 5 {
			t.Errorf("desired %+v", d)
		}
		d.AgentURL, d.AppName = "http://agent:7070", "game" // the launcher's own, as its client fills them
		if err := d.Validate(); err != nil {
			t.Errorf("the desired state breaks the launcher's rules: %v", err)
		}
		select {
		case l := <-h.logs:
			if l.Text != "listening on 7001" {
				t.Errorf("log %v", l)
			}
		case <-time.After(5 * time.Second):
			t.Error("the game's output did not reach the slot's logs")
		}
	})

	t.Run("no-key", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		h := start(t, st, "")
		h.m.SetKey(nil)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_FAILED)
		if s := h.m.State(); s.GetReason() != reasonNoKey {
			t.Fatalf("%v", s)
		}
		c := &launcherapi.Client{URL: h.api.URL, Key: hex.EncodeToString(h.key)}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := c.Desired(ctx, 0); !errors.Is(err, launcherapi.ErrUnauthorized) {
			t.Errorf("a launcher served by an agent with no key: %v", err)
		}
		// The key arrives with the secrets: the version comes up.
		h.m.SetKey(h.key)
		h.m.Poke()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
	})

	t.Run("hash-mismatch", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		other := append([]byte(nil), b...)
		other[len(other)-1] ^= 1
		st.mu.Lock()
		st.blobs[sha] = other // the store serves other bytes under the version's name
		st.mu.Unlock()
		h := start(t, st, "")
		h.m.Configure(slotCode(sha, b))
		s := h.wait(sha, natsapi.CodeState_STATE_FAILED)
		if s.GetReason() != reasonHashMismatch || st.links.Load() != 2 {
			t.Fatalf("%v after %d links (once more, then failed)", s, st.links.Load())
		}
		if _, err := os.Stat(filepath.Join(h.game, ".arena", "code", sha)); err == nil {
			t.Error("bytes of another hash reached the game's volume")
		}
		if es, _ := os.ReadDir(h.cache); len(es) != 0 && (len(es) != 1 || es[0].Name() != tenancyFile) {
			t.Errorf("the cache keeps %v", es)
		}
	})

	t.Run("bad-bundle", func(t *testing.T) {
		st := newStore(t)
		b := []byte("not a gzip tar")
		sha := st.put(b)
		h := start(t, st, "")
		h.m.Configure(slotCode(sha, b))
		if s := h.wait(sha, natsapi.CodeState_STATE_FAILED); s.GetReason() != reasonBadBundle {
			t.Fatalf("%v", s)
		}
		// Failed for good: not fetched again until the config changes.
		n := st.links.Load()
		time.Sleep(300 * time.Millisecond)
		if st.links.Load() != n {
			t.Errorf("a bad bundle is fetched again and again")
		}
	})

	t.Run("too-large", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, randomBytes(t, 4096))
		st.put(b)
		h := start(t, st, "")
		sc := slotCode(sha, b)
		sc.MaxUnpackedBytes = 1000
		h.m.Configure(sc)
		if s := h.wait(sha, natsapi.CodeState_STATE_FAILED); s.GetReason() != reasonTooLarge {
			t.Fatalf("%v", s)
		}
		// More bytes than the config says the version has are refused while downloading.
		st2 := newStore(t)
		b2, sha2 := makeBundle(t, randomBytes(t, 4096))
		st2.put(b2)
		h2 := start(t, st2, "")
		sc2 := slotCode(sha2, b2)
		sc2.Bytes = uint64(len(b2) - 10)
		h2.m.Configure(sc2)
		deadline := time.Now().Add(5 * time.Second)
		for h2.m.State().GetReason() != reasonTooLarge {
			if time.Now().After(deadline) {
				t.Fatalf("%v", h2.m.State())
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("link-expired", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, randomBytes(t, 300<<10))
		st.put(b)
		st.cutOnce[sha] = 100 << 10 // the first link ends after 100 KiB
		h := start(t, st, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		if st.links.Load() < 2 || st.ranged.Load() < 1 {
			t.Fatalf("%d links, %d ranged: the download did not resume with a fresh link", st.links.Load(), st.ranged.Load())
		}
	})

	t.Run("resume", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, randomBytes(t, 200<<10))
		st.put(b)
		cache := t.TempDir()
		// An agent that stopped mid-download left part of the version in its cache.
		if err := os.WriteFile(filepath.Join(cache, sha+".part"), b[:50<<10], 0o600); err != nil {
			t.Fatal(err)
		}
		h := start(t, st, cache)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		if st.ranged.Load() != 1 || st.gets.Load() != 1 {
			t.Fatalf("%d gets, %d ranged: the download did not go on from its part", st.gets.Load(), st.ranged.Load())
		}
	})

	// An agent restarted mid-download goes on from the part its predecessor received, with a fresh link.
	t.Run("restart-mid-download", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, randomBytes(t, 400<<10))
		st.put(b)
		st.stall[sha] = 150 << 10
		cache := t.TempDir()
		h := start(t, st, cache)
		h.m.Configure(slotCode(sha, b))
		<-st.stalled
		part := filepath.Join(cache, sha+".part")
		deadline := time.Now().Add(5 * time.Second)
		for fi, err := os.Stat(part); err != nil || fi.Size() < 150<<10; fi, err = os.Stat(part) {
			if time.Now().After(deadline) {
				t.Fatalf("the part never held what was sent: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		h.stop()
		h2 := start(t, st, cache)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h2.launcher(ctx, launcherapi.StateRunning)
		h2.m.Configure(slotCode(sha, b))
		h2.wait(sha, natsapi.CodeState_STATE_RUNNING)
		if st.ranged.Load() != 1 || st.links.Load() != 2 {
			t.Fatalf("%d ranged GETs, %d links: the restarted agent did not go on from the part", st.ranged.Load(),
				st.links.Load())
		}
	})

	// A slot whose code runs costs the agent nearly nothing: no links, no downloads, no busy loop.
	t.Run("idle-cpu", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		h := start(t, st, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		links, gets := st.links.Load(), st.gets.Load()
		before := cpuTime(t)
		time.Sleep(2 * time.Second)
		used := cpuTime(t) - before
		if st.links.Load() != links || st.gets.Load() != gets {
			t.Errorf("a running slot asked for %d links and made %d GETs", st.links.Load()-links, st.gets.Load()-gets)
		}
		if used > 200*time.Millisecond {
			t.Errorf("the process used %s of CPU in 2s with a running slot", used)
		}
	})

	t.Run("cache-hit", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		cache := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h := start(t, st, cache)
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		h.stop()
		n := st.gets.Load()
		uid := h.m.Tenancy()
		// A restarted agent (its cache kept) runs the version without a download, as the same user.
		h2 := start(t, st, cache)
		go h2.launcher(ctx, launcherapi.StateRunning)
		h2.m.Configure(slotCode(sha, b))
		h2.wait(sha, natsapi.CodeState_STATE_RUNNING)
		if st.gets.Load() != n {
			t.Error("a cached version was downloaded again")
		}
		if h2.m.Tenancy() != uid {
			t.Errorf("the tenancy's user changed from %d to %d", uid, h2.m.Tenancy())
		}
	})

	t.Run("cache-evicts", func(t *testing.T) {
		st := newStore(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h := start(t, st, "")
		go h.launcher(ctx, launcherapi.StateRunning)
		var shas []string
		for i := range 3 {
			b, sha := makeBundle(t, randomBytes(t, 100<<10+i))
			st.put(b)
			sc := slotCode(sha, b)
			sc.CacheBytes, sc.MaxUnpackedBytes = 250<<10, 110<<10
			h.m.Configure(sc)
			h.wait(sha, natsapi.CodeState_STATE_RUNNING)
			shas = append(shas, sha)
		}
		cached := h.m.State().GetCached()
		if len(cached) != 2 || contains(cached, shas[0]) || !contains(cached, shas[2]) {
			t.Fatalf("cached %v, want the two newest of %v", cached, shas)
		}
		// Only the running version stays in the game's volume.
		es, _ := os.ReadDir(filepath.Join(h.game, ".arena", "code"))
		if len(es) != 1 || es[0].Name() != shas[2] {
			t.Errorf("the volume holds %v", es)
		}
	})

	t.Run("cache-full", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, randomBytes(t, 100<<10))
		st.put(b)
		h := start(t, st, "")
		sc := slotCode(sha, b)
		sc.CacheBytes = 50 << 10
		h.m.Configure(sc)
		if s := h.wait(sha, natsapi.CodeState_STATE_FAILED); s.GetReason() != reasonCacheFull || st.gets.Load() != 0 {
			t.Fatalf("%v after %d downloads", s, st.gets.Load())
		}
	})

	t.Run("switch-between-matches", func(t *testing.T) {
		st := newStore(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h := start(t, st, "")
		go h.launcher(ctx, launcherapi.StateRunning)
		b1, sha1 := makeBundle(t, []byte("one"))
		b2, sha2 := makeBundle(t, []byte("two"))
		st.put(b1)
		st.put(b2)
		h.m.Configure(slotCode(sha1, b1))
		h.wait(sha1, natsapi.CodeState_STATE_RUNNING)
		h.idle.Store(false) // a match is running
		h.m.Configure(slotCode(sha2, b2))
		s := h.wait(sha2, natsapi.CodeState_STATE_WAITING)
		if s.GetRunning() != sha1 || !h.held.Load() {
			t.Fatalf("while the match runs: %v, held %v", s, h.held.Load())
		}
		d, _ := backend{h.m}.Desired(context.Background(), 0)
		if d.Version != sha1 {
			t.Fatal("the launcher was told to switch during a match")
		}
		h.idle.Store(true)
		h.m.Poke() // the match ended
		h.wait(sha2, natsapi.CodeState_STATE_RUNNING)
	})

	t.Run("crash-loop", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		h := start(t, st, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateFailed)
		h.m.Configure(slotCode(sha, b))
		s := h.wait(sha, natsapi.CodeState_STATE_FAILED)
		if s.GetReason() != launcherapi.ReasonCrashLoop || !h.held.Load() {
			t.Fatalf("%v, held %v", s, h.held.Load())
		}
	})

	t.Run("keeps-running-offline", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		h := start(t, st, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(sha, b))
		h.wait(sha, natsapi.CodeState_STATE_RUNNING)
		before, _ := backend{h.m}.Desired(context.Background(), 0)
		// fleet and the links are gone (NATS down), and the same config comes again: the running game is left as it
		// is, nothing is fetched, and the launcher is told nothing new.
		st.srv.Close()
		n := st.links.Load()
		h.m.Configure(slotCode(sha, b))
		time.Sleep(200 * time.Millisecond)
		after, _ := backend{h.m}.Desired(context.Background(), 0)
		if s := h.m.State(); s.GetState() != natsapi.CodeState_STATE_RUNNING || s.GetRunning() != sha ||
			after.Generation != before.Generation || st.links.Load() != n {
			t.Fatalf("%v, generation %d then %d", s, before.Generation, after.Generation)
		}
	})

	t.Run("launcher-lost", func(t *testing.T) {
		st := newStore(t)
		b, sha := makeBundle(t, []byte("x"))
		st.put(b)
		h := start(t, st, "")
		sc := slotCode(sha, b)
		sc.LauncherLost = durationpb.New(300 * time.Millisecond)
		h.m.Configure(sc) // no launcher ever calls
		if s := h.wait(sha, natsapi.CodeState_STATE_FAILED); s.GetReason() != reasonLauncherLost {
			t.Fatalf("%v", s)
		}
	})

	t.Run("image-slot-not-held", func(t *testing.T) {
		h := start(t, newStore(t), "")
		h.held.Store(true)
		h.m.Configure(nil)
		if h.held.Load() || h.m.State() != nil {
			t.Fatal("a slot of an image build is held, or announces code")
		}
	})
}

// TestNeighboursUsers (arena plan P2.8 container lending D39): two containers' games never run as one user, also when one is
// drawn anew.
func TestNeighboursUsers(t *testing.T) {
	ls := &natsapi.LauncherSettings{UserFirst: 300000, UserLast: 300001} // two, so a draw that does not look fails half the time
	for range 20 {
		cache := &Cache{}
		var ms [2]*Manager
		for i := range ms {
			m, err := New(Config{CacheDir: t.TempDir(), KeepDir: t.TempDir(), Cache: cache, GameDir: t.TempDir(), Link: (&store{}).link, Log: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			ms[i] = m
		}
		a, err := ms[0].User(ls)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ms[1].User(ls)
		if err != nil {
			t.Fatal(err)
		}
		if a == b {
			t.Fatalf("both games run as %d", a)
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// cpuTime is this process's CPU time, user and system.
func cpuTime(t *testing.T) time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
