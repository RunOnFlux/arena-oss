// Package code is the agent's part of a slot that runs server code on a runtime image (arena plan P2.8 D12, D13,
// T10): it fetches the slot's code version by a short-lived link fleet gives, checks its SHA-256, unpacks it with the
// bundle reader under the slot's caps into its cache, copies it into the game's volume at .arena/code/<sha256>/ (root's;
// the game reads and executes it, never writes it), and serves the launcher its desired state over /launcher/v1/
// (launcher/api/launcher.yaml) with the slot's LAUNCHER_KEY. It switches versions only while the slot holds no
// match, and reports what it and the launcher do in the slot's announce (agent.v1.CodeState).
//
// The cache is the agent's own volume (StateDir/code), never the game's: a version is kept unpacked under its
// SHA-256, the least recently used evicted past the slot's cache size, never the one in use.
package code

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

// Config is what the code side runs with.
type Config struct {
	// CacheDir is the cache of unpacked versions, in the agent's own volume.
	CacheDir string
	// Cache is what the code sides of a slot's units share over one CacheDir (arena plan P2.11 T33); nil: this one alone.
	Cache *Cache
	// KeepDir is where the tenancy is kept; empty: the cache folder. Each unit has a volume and a user of its own.
	KeepDir string
	// GameDir is the game's volume as the agent sees it: versions are copied to its .arena/code/<sha256>/.
	GameDir string
	// Link asks fleet for a link to a version's bytes (slot.<id>.code).
	Link func(ctx context.Context, sha string) (*natsapi.CodeLink, error)
	// HTTP downloads; nil means a client with no timeout of its own (each read is bounded by Stall).
	HTTP *http.Client
	// Idle reports whether the slot holds no match: a new version is started only then.
	Idle func() bool
	// Hold keeps the slot from announcing itself Ready while on: no code is running, or a switch waits.
	Hold func(on bool)
	// Changed is called when the state to announce changed.
	Changed func()
	// Vacate removes what the agent itself keeps of the last game, its secrets first, once the launcher has cleaned the
	// server (tenancy.go). Cleaned is called after it: the new secrets are to be written, then Settled called.
	Vacate  func() error
	Cleaned func()
	// Exited is told when the game's process last ended, with each of the launcher's reports that says so.
	Exited func(at time.Time)
	// Control is the port of the game's control API, which it may listen on beside Ports.
	Control int
	// ReportEvery is how often the launcher is to report its traffic; nil: only with changes.
	ReportEvery func() time.Duration
	// Path is what the AGENT_URL of a game started now ends in, empty for the launcher's own as it is; a game that runs with
	// another is started again once idle. Starts is told of it just before the launcher is.
	Path   func() string
	Starts func(path string) error
	// Logs takes the game's output and the launcher's events, to send with the slot's logs, and whom the server worked for.
	Logs func(tenancy string, ls []launcherapi.LogLine)
	// Ports are the game's container ports, given to it as ARENA_PORTS.
	Ports []int
	Log   *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Hold is how long the launcher's long-poll is held (launcherapi.Hold when 0).
	PollHold time.Duration
}

// Cache is shared by the Managers of one CacheDir: one fetches a version at a time, so the next finds it there, and none
// evicts what another runs.
type Cache struct {
	fetching sync.Mutex // held while a version is fetched into the cache
	mu       sync.Mutex
	users    []*Manager
}

func (c *Cache) all() []*Manager {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.users)
}

// Manager runs the code side of one unit of a slot.
type Manager struct {
	cfg  Config
	wake chan struct{}

	mu      sync.Mutex
	key     []byte
	want    *natsapi.SlotCode // the slot config's code; nil: none yet
	state   *natsapi.CodeState
	desired launcherapi.Desired
	gen     uint64
	gencond chan struct{} // closed when desired changes
	actual  launcherapi.Actual
	seen    time.Time // when the launcher last called
	tenant  tenancy   // read from the cache folder at first use
	// vacant: the last tenancy is gone and the secrets of the new one are not there yet, so nothing starts.
	tenancyRead, vacant bool
	cleaned             time.Time // when the last tenancy ended
	running             string    // the version the launcher runs, as it reported
	restart             bool      // the launcher is to end the game and start it again (Restart)
	restartFrom         time.Time // unless its process has ended after this
	ports               int       // how many of cfg.Ports the build listens on; 0: all
	ahead               ahead
}

// New makes the code side; Run does its work.
func New(cfg Config) (*Manager, error) {
	if cfg.CacheDir == "" || cfg.GameDir == "" || cfg.Link == nil {
		return nil, errors.New("code: a cache, the game's volume and a link source are required")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	for _, f := range []*func(bool){&cfg.Hold} {
		if *f == nil {
			*f = func(bool) {}
		}
	}
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	if cfg.Vacate == nil {
		cfg.Vacate = func() error { return nil }
	}
	if cfg.Cleaned == nil {
		cfg.Cleaned = func() {}
	}
	if cfg.ReportEvery == nil {
		cfg.ReportEvery = func() time.Duration { return 0 }
	}
	if cfg.Exited == nil {
		cfg.Exited = func(time.Time) {}
	}
	if cfg.Path == nil {
		cfg.Path = func() string { return "" }
	}
	if cfg.Starts == nil {
		cfg.Starts = func(string) error { return nil }
	}
	if cfg.Idle == nil {
		cfg.Idle = func() bool { return true }
	}
	if cfg.Logs == nil {
		cfg.Logs = func(string, []launcherapi.LogLine) {}
	}
	if cfg.Cache == nil {
		cfg.Cache = &Cache{}
	}
	if cfg.KeepDir == "" {
		cfg.KeepDir = cfg.CacheDir
	}
	if cfg.PollHold == 0 {
		cfg.PollHold = launcherapi.Hold
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o700); err != nil {
		return nil, err
	}
	// The generation starts past any an earlier agent gave, so a launcher that outlived it takes the new state.
	m := &Manager{cfg: cfg, wake: make(chan struct{}, 1), ahead: ahead{wake: make(chan struct{}, 1)}, gencond: make(chan struct{}), gen: uint64(cfg.Now().UnixNano()), //nolint:gosec // after 1970
		state: &natsapi.CodeState{}}
	cfg.Cache.mu.Lock()
	cfg.Cache.users = append(cfg.Cache.users, m)
	cfg.Cache.mu.Unlock()
	return m, nil
}

// SetKey sets the slot's launcher key, from its secrets; empty refuses every launcher call.
func (m *Manager) SetKey(key []byte) {
	m.mu.Lock()
	m.key = slices.Clone(key)
	m.mu.Unlock()
}

func (m *Manager) launcherKey() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.key
}

// Configure takes the slot config's code: nil for a slot of an image build, which the code side never holds.
func (m *Manager) Configure(sc *natsapi.SlotCode) {
	m.mu.Lock()
	m.want = sc
	running := m.running != "" && m.running == sc.GetSha256() && !m.leaves(sc) && m.state.GetState() == natsapi.CodeState_STATE_RUNNING
	m.mu.Unlock()
	m.cfg.Hold(sc != nil && !running)
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Restart has the launcher end the game and start it again, unless its process has ended after since.
func (m *Manager) Restart(since time.Time) {
	m.mu.Lock()
	e := m.actual.LastExit
	due := m.desired.Action == launcherapi.ActionRun && m.running != "" && !m.restart && (e == nil || !e.At.After(since))
	if due {
		m.restart, m.restartFrom = true, since
	}
	m.mu.Unlock()
	if due {
		m.Poke()
	}
}

// SetPorts says on how many of the server's ports, from the first, the build listens; 0 for all. The next start gives the
// game those (ARENA_PORTS): it is told of no port that it does not declare.
func (m *Manager) SetPorts(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ports = n
}

// Poke makes Run look again: the slot's matches ended.
func (m *Manager) Poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// State is what the announce carries.
func (m *Manager) State() *natsapi.CodeState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.want == nil {
		return nil
	}
	s, _ := cloneState(m.state)
	s.Running = m.running
	s.Restarts = uint32(m.actual.Restarts) //nolint:gosec // a count
	s.Landlock = uint32(m.actual.Landlock) //nolint:gosec // an ABI number
	if e := m.actual.LastExit; e != nil {
		s.ExitCode, s.ExitSignal, s.Oom = int32(e.Code), e.Signal, e.OOM //nolint:gosec // an exit code
	}
	s.TcpConfined = m.actual.TCPConfined
	s.BytesSent, s.BytesReceived = m.actual.SentBytes, m.actual.ReceivedBytes
	s.Cached = m.cachedLocked()
	s.Tenancy = m.kept().For
	return s
}

func cloneState(s *natsapi.CodeState) (*natsapi.CodeState, bool) {
	return &natsapi.CodeState{Sha256: s.GetSha256(), State: s.GetState(), Reason: s.GetReason(), Detail: s.GetDetail()}, true
}

// set records the state of the version being brought up, and announces it.
func (m *Manager) set(sha string, st natsapi.CodeState_State, reason, detail string) {
	m.mu.Lock()
	changed := m.state.GetSha256() != sha || m.state.GetState() != st || m.state.GetReason() != reason
	m.state = &natsapi.CodeState{Sha256: sha, State: st, Reason: reason, Detail: detail}
	running := st == natsapi.CodeState_STATE_RUNNING
	m.mu.Unlock()
	m.cfg.Hold(!running)
	if changed {
		if reason != "" {
			m.cfg.Log.Warn("code", "sha256", sha, "state", st.String(), "reason", reason, "detail", detail)
		} else {
			m.cfg.Log.Info("code", "sha256", sha, "state", st.String())
		}
		m.cfg.Changed()
	}
}

// Run brings the wanted version up and keeps it, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); m.runAhead(ctx) }()
	defer func() { <-done }()
	failed := map[string]bool{} // versions that failed for good, until the config changes
	var lastWant string
	for {
		m.mu.Lock()
		sc := m.want
		m.mu.Unlock()
		if want := sc.GetTenancy() + " " + sc.GetSha256(); sc != nil && want != lastWant {
			lastWant = want
			clear(failed)
		}
		retry := time.Duration(-1)
		if sc != nil && !failed[sc.GetSha256()] {
			switch err := m.bringUp(ctx, sc); {
			case err == nil:
			case errors.Is(err, errWait):
				retry = sc.GetRetry().AsDuration()
			case errors.Is(err, ctx.Err()):
				return
			default:
				var fe *failure
				if errors.As(err, &fe) && fe.final {
					failed[sc.GetSha256()] = true
				} else {
					retry = sc.GetRetry().AsDuration()
				}
			}
		}
		if retry == 0 {
			retry = 2 * time.Second
		}
		var after <-chan time.Time
		if retry > 0 {
			after = time.After(retry)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-after:
		}
	}
}

// errWait: nothing failed; the version waits for the slot to be idle, or for the launcher.
var errWait = errors.New("code: waiting")

// failure is a version that cannot be brought up: reason is CodeState's; final ones are not tried again until the
// config changes.
type failure struct {
	reason string
	err    error
	final  bool
}

func (f *failure) Error() string { return f.reason + ": " + f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

func fail(reason string, final bool, err error) error {
	return &failure{reason: reason, err: err, final: final}
}

// The reasons of CodeState (agent.proto).
const (
	reasonHashMismatch = "hash_mismatch"
	reasonBadBundle    = "bad_bundle"
	reasonTooLarge     = "too_large"
	reasonCacheFull    = "cache_full"
	reasonNoLink       = "no_link"
	reasonDownload     = "download"
	reasonLauncherLost = "launcher_lost"
	reasonNoKey        = "no_key"
	reasonNotClean     = "not_clean"
)

// bringUp makes sc's version the one the launcher runs: cached, copied, started.
func (m *Manager) bringUp(ctx context.Context, sc *natsapi.SlotCode) error {
	sha := sc.GetSha256()
	if err := m.vacate(sc); err != nil {
		return err
	}
	if sha == "" {
		return m.empty()
	}
	path := m.cfg.Path()
	m.mu.Lock()
	if m.desired.Action == launcherapi.ActionStop && m.actual.Generation != m.desired.Generation {
		m.mu.Unlock()
		m.watch(sc)
		return errWait // the launcher has not ended the last process: told of the same game now, it would leave it running
	}
	if e := m.actual.LastExit; m.restart && e != nil && e.At.After(m.restartFrom) {
		m.restart = false // it ended by itself meanwhile: the process there now is the next one
	}
	if m.restart {
		m.restart, m.running = false, ""
		m.mu.Unlock()
		m.set(sha, natsapi.CodeState_STATE_STARTING, "", "")
		m.desire(launcherapi.Desired{Action: launcherapi.ActionStop, Settings: launcherSettings(sc.GetLauncher())})
		return errWait
	}
	running := m.running
	started := m.desired.Version == sha && m.desired.AgentURL == path
	m.mu.Unlock()
	if running == sha && started {
		m.watch(sc)
		return errWait
	}
	if !started && running != "" && !m.cfg.Idle() {
		m.set(sha, natsapi.CodeState_STATE_WAITING, "", "the slot holds a match; the new version starts after it")
		m.cfg.Hold(true)
		return errWait
	}
	if len(m.launcherKey()) == 0 {
		m.set(sha, natsapi.CodeState_STATE_FAILED, reasonNoKey, "the slot's secrets carry no launcher key yet")
		return fail(reasonNoKey, false, errors.New("no launcher key"))
	}
	mf, err := m.cached(ctx, sc)
	if err != nil {
		var fe *failure
		if errors.As(err, &fe) {
			m.set(sha, natsapi.CodeState_STATE_FAILED, fe.reason, fe.err.Error())
		}
		return err
	}
	if !started {
		m.mu.Lock()
		vacant := m.vacant
		m.mu.Unlock()
		if vacant {
			return errWait // for Settled
		}
		if err := m.copyIn(sha); err != nil {
			m.set(sha, natsapi.CodeState_STATE_FAILED, reasonCacheFull, err.Error())
			return fail(reasonCacheFull, false, err)
		}
		uid, err := m.User(sc.GetLauncher())
		if err != nil {
			m.set(sha, natsapi.CodeState_STATE_FAILED, "volume", err.Error())
			return fail("volume", false, err)
		}
		if err := m.cfg.Starts(path); err != nil {
			m.set(sha, natsapi.CodeState_STATE_FAILED, "volume", err.Error())
			return fail("volume", false, err)
		}
		m.start(sc, mf, uid, path)
		m.set(sha, natsapi.CodeState_STATE_STARTING, "", "")
	}
	m.watch(sc)
	return errWait
}

// watch turns the launcher's last report into the state announced.
func (m *Manager) watch(sc *natsapi.SlotCode) {
	sha := sc.GetSha256()
	m.mu.Lock()
	a, seen, gen := m.actual, m.seen, m.desired.Generation
	m.mu.Unlock()
	lost := sc.GetLauncherLost().AsDuration()
	switch {
	case lost > 0 && m.cfg.Now().Sub(seen) > lost:
		m.set(sha, natsapi.CodeState_STATE_FAILED, reasonLauncherLost, "the launcher has not called since "+seen.Format(time.RFC3339))
	case a.Generation != gen:
		// The launcher has not taken this state yet.
	case a.State == launcherapi.StateRunning && a.Version == sha:
		m.set(sha, natsapi.CodeState_STATE_RUNNING, "", "")
	case a.State == launcherapi.StateBackoff:
		m.set(sha, natsapi.CodeState_STATE_BACKOFF, "", a.Detail)
	case a.State == launcherapi.StateFailed:
		m.set(sha, natsapi.CodeState_STATE_FAILED, a.Reason, a.Detail)
	}
}

// start gives the launcher its new desired state. Its AgentURL is the path alone here: the rest is the address the launcher
// itself calls (backend.Desired).
func (m *Manager) start(sc *natsapi.SlotCode, mf bundle.Manifest, uid int, path string) {
	m.mu.Lock()
	ports := m.cfg.Ports
	if m.ports > 0 && m.ports < len(ports) {
		ports = ports[:m.ports]
	}
	m.mu.Unlock()
	var tcp []int
	if path != "" { // it has a neighbour of another game: no port of its own that nobody knows of
		tcp = append(slices.Clone(ports), m.cfg.Control)
	}
	m.desire(launcherapi.Desired{Action: launcherapi.ActionRun, TCPPorts: tcp, ReportEvery: launcherapi.Duration(m.cfg.ReportEvery()), UID: uid, GID: uid, Version: sc.GetSha256(),
		Runtime: mf.Runtime, Entry: mf.Entry, Args: mf.Args, Env: sc.GetEnv(), Ports: ports, AgentURL: path,
		GoMemLimit: sc.GetGoMemLimit(), GoMaxProcs: int(sc.GetGoMaxProcs()), Settings: launcherSettings(sc.GetLauncher())})
}

func launcherSettings(ls *natsapi.LauncherSettings) launcherapi.Settings {
	return launcherapi.Settings{UserFirst: int(ls.GetUserFirst()), UserLast: int(ls.GetUserLast()),
		StopGrace: ls.GetStopGrace().AsDuration(), BackoffFirst: ls.GetBackoffFirst().AsDuration(),
		BackoffMax: ls.GetBackoffMax().AsDuration(), CrashLoopCount: int(ls.GetCrashLoopCount()),
		CrashLoopWindow: ls.GetCrashLoopWindow().AsDuration(),
		Limits:          launcherapi.Limits{Processes: uint64(ls.GetProcesses()), OpenFiles: uint64(ls.GetOpenFiles())},
		KillEvery:       ls.GetKillEvery().AsDuration(), LogLineBytes: int(ls.GetLogLineBytes()),
		LogQueueLines: int(ls.GetLogQueueLines())}
}

// desire gives the launcher d as its next desired state.
func (m *Manager) desire(d launcherapi.Desired) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	d.Generation = m.gen
	m.desired = d
	m.seen = m.cfg.Now() // the launcher-lost wait runs from the new state
	close(m.gencond)
	m.gencond = make(chan struct{})
}

func (m *Manager) wanted() *natsapi.SlotCode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.want
}

// The cache's names: <sha>/ the unpacked files, <sha>.json the manifest, <sha>.part a download.
func (m *Manager) dir(sha string) string      { return filepath.Join(m.cfg.CacheDir, sha) }
func (m *Manager) manifest(sha string) string { return filepath.Join(m.cfg.CacheDir, sha+".json") }
func (m *Manager) part(sha string) string     { return filepath.Join(m.cfg.CacheDir, sha+".part") }

// cached returns the version's manifest, fetching and unpacking it first when the cache has not it.
func (m *Manager) cached(ctx context.Context, sc *natsapi.SlotCode) (bundle.Manifest, error) {
	sha := sc.GetSha256()
	for _, o := range m.cfg.Cache.all() {
		o.stopAhead() // it goes on from where that download got
	}
	m.cfg.Cache.fetching.Lock()
	defer m.cfg.Cache.fetching.Unlock()
	return m.fill(ctx, sc, 0, func(st natsapi.CodeState_State, reason, detail string) { m.set(sha, st, reason, detail) })
}

// have is a cached version's manifest.
func (m *Manager) have(sha string) (mf bundle.Manifest, ok bool) {
	b, err := os.ReadFile(m.manifest(sha))
	if err != nil || json.Unmarshal(b, &mf) != nil {
		return mf, false
	}
	_, err = os.Stat(m.dir(sha))
	return mf, err == nil
}

// fill is cached with the cache's fetching held, at most rate bytes a second (0: any), telling say how it goes.
func (m *Manager) fill(ctx context.Context, sc *natsapi.SlotCode, rate int64, say func(natsapi.CodeState_State, string, string)) (bundle.Manifest, error) {
	sha := sc.GetSha256()
	mf, ok := m.have(sha)
	if ok {
		now := m.cfg.Now()
		_ = os.Chtimes(m.manifest(sha), now, now) // recently used
		return mf, nil
	}
	if int64(sc.GetBytes()) > int64(sc.GetCacheBytes()) && sc.GetCacheBytes() > 0 { //nolint:gosec // sizes
		return mf, fail(reasonCacheFull, true, fmt.Errorf("the version's %d bytes exceed the cache's %d", sc.GetBytes(), sc.GetCacheBytes()))
	}
	if err := m.evict(sc, sha); err != nil {
		return mf, err
	}
	say(natsapi.CodeState_STATE_FETCHING, "", "")
	var err error
	for attempt := 0; ; attempt++ {
		if err = m.download(ctx, sc, rate, say); err == nil {
			break
		}
		var fe *failure
		if !errors.As(err, &fe) || fe.reason != reasonHashMismatch || attempt > 0 {
			return mf, err
		}
		m.cfg.Log.Warn("code: the download's SHA-256 is not the version's; fetching it once more", "sha256", sha)
	}
	say(natsapi.CodeState_STATE_UNPACKING, "", "")
	return m.unpack(sc)
}

// download fetches the version into its .part file, resuming what is there, asking for a fresh link whenever one is
// refused or expires, and checks the whole file's SHA-256. A mismatch deletes it.
func (m *Manager) download(ctx context.Context, sc *natsapi.SlotCode, rate int64, say func(natsapi.CodeState_State, string, string)) error {
	sha, size := sc.GetSha256(), int64(sc.GetBytes()) //nolint:gosec // a size
	p := m.part(sha)
	stalled := 0
	for {
		if err := ctx.Err(); err != nil {
			return err // the agent stops: the part stays for the next one
		}
		have := int64(0)
		if fi, err := os.Stat(p); err == nil {
			have = fi.Size()
		}
		if have > size {
			_ = os.Remove(p)
			return fail(reasonTooLarge, false, fmt.Errorf("more than the version's %d bytes", size))
		}
		if have == size {
			return m.verify(sha, p)
		}
		link, err := m.cfg.Link(ctx, sha)
		if err != nil {
			return fail(reasonNoLink, false, err)
		}
		switch link.GetError() {
		case "":
		case "rate_limited", "unavailable":
			say(natsapi.CodeState_STATE_FETCHING, reasonNoLink, link.GetError())
			return errWait
		default:
			return fail(reasonNoLink, false, errors.New(link.GetError()))
		}
		// A link refused or expired, or a transfer cut, asks for another link and goes on from where it stopped; a
		// few in a row with no byte gained wait for the slot's retry.
		if _, err := m.fetch(ctx, link.GetUrl(), p, have, size, rate); err != nil {
			return err
		}
		if fi, err := os.Stat(p); err == nil && fi.Size() > have {
			stalled = 0
		} else if stalled++; stalled >= maxStalls {
			return fail(reasonDownload, false, errors.New("the links give no bytes"))
		}
	}
}

// maxStalls is how many links in a row may give no byte before the download waits for the slot's retry.
const maxStalls = 3

// fetch appends the bytes from have to the .part file. It returns false when the link no longer serves (expired,
// refused), so a fresh one is asked for; a failure of the transfer itself is an error.
func (m *Manager) fetch(ctx context.Context, url, p string, have, size, rate int64) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, fail(reasonNoLink, false, err)
	}
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	resp, err := m.cfg.HTTP.Do(req)
	if err != nil {
		return false, fail(reasonDownload, false, err)
	}
	defer func() { _ = resp.Body.Close() }()
	flags := os.O_WRONLY | os.O_CREATE | os.O_APPEND
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC // the whole version again
		have = 0
	case http.StatusUnauthorized, http.StatusForbidden:
		return false, nil
	case http.StatusRequestedRangeNotSatisfiable:
		_ = os.Remove(p)
		return false, nil
	default:
		return false, fail(reasonDownload, false, fmt.Errorf("the link answered %s", resp.Status))
	}
	f, err := os.OpenFile(p, flags, 0o600)
	if err != nil {
		return false, fail(reasonCacheFull, false, err)
	}
	n, err := io.Copy(f, io.LimitReader(paced(ctx, resp.Body, rate), size-have+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if have+n > size {
		_ = os.Remove(p)
		return false, fail(reasonTooLarge, false, fmt.Errorf("more than the version's %d bytes", size))
	}
	if err != nil {
		// Part of it arrived: kept, and the next link goes on from there (the link may have expired mid-download).
		m.cfg.Log.Info("code: download interrupted; resuming", "have", have+n, "of", size, "err", err)
		return false, nil
	}
	return have+n == size, nil
}

// verify checks a whole download's SHA-256; a mismatch deletes it.
func (m *Manager) verify(sha, p string) error {
	f, err := os.Open(p)
	if err != nil {
		return fail(reasonDownload, false, err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	_ = f.Close()
	if err != nil {
		return fail(reasonDownload, false, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		_ = os.Remove(p)
		return fail(reasonHashMismatch, true, fmt.Errorf("the bytes' SHA-256 is %s", got))
	}
	return nil
}

// unpack reads the download with the bundle reader under the slot's caps into a temporary folder, renamed into the
// cache only when the whole bundle is good; the download is deleted either way.
func (m *Manager) unpack(sc *natsapi.SlotCode) (bundle.Manifest, error) {
	sha := sc.GetSha256()
	p := m.part(sha)
	defer func() { _ = os.Remove(p) }()
	tmp, err := os.MkdirTemp(m.cfg.CacheDir, ".unpack-")
	if err != nil {
		return bundle.Manifest{}, fail(reasonCacheFull, false, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return bundle.Manifest{}, fail(reasonCacheFull, false, err)
	}
	defer func() { _ = root.Close() }()
	f, err := os.Open(p)
	if err != nil {
		return bundle.Manifest{}, fail(reasonDownload, false, err)
	}
	defer func() { _ = f.Close() }()
	mf, err := bundle.Extract(f, bundle.Caps{MaxFiles: int(sc.GetMaxFiles()), MaxUnpackedBytes: int64(sc.GetMaxUnpackedBytes())}, root) //nolint:gosec // caps
	var be *bundle.Error
	switch {
	case errors.As(err, &be) && (be.Rule == bundle.RuleCapFiles || be.Rule == bundle.RuleCapBytes):
		return mf, fail(reasonTooLarge, true, err)
	case errors.As(err, &be):
		return mf, fail(reasonBadBundle, true, err)
	case err != nil:
		return mf, fail(reasonCacheFull, false, err)
	case mf.Runtime != sc.GetRuntime() || mf.RuntimeAPI != int(sc.GetRuntimeApi()):
		return mf, fail(reasonBadBundle, true, fmt.Errorf("the bundle is for %s %d, the build for %s %d",
			mf.Runtime, mf.RuntimeAPI, sc.GetRuntime(), sc.GetRuntimeApi()))
	}
	b, err := json.Marshal(mf)
	if err != nil {
		return mf, fail(reasonBadBundle, true, err)
	}
	_ = os.RemoveAll(m.dir(sha))
	if err := os.Rename(tmp, m.dir(sha)); err != nil {
		return mf, fail(reasonCacheFull, false, err)
	}
	if err := os.WriteFile(m.manifest(sha), b, 0o600); err != nil {
		return mf, fail(reasonCacheFull, false, err)
	}
	return mf, nil
}

// cachedLocked lists the versions in the cache. m.mu is held.
func (m *Manager) cachedLocked() []string {
	es, _ := os.ReadDir(m.cfg.CacheDir)
	var out []string
	for _, e := range es {
		if n, ok := cutSuffix(e.Name(), ".json"); ok && len(n) == sha256.Size*2 {
			out = append(out, n)
		}
	}
	return out
}

func cutSuffix(s, suffix string) (string, bool) {
	if len(s) > len(suffix) && s[len(s)-len(suffix):] == suffix {
		return s[:len(s)-len(suffix)], true
	}
	return "", false
}

// evict removes the least recently used versions until the new one fits in the slot's cache size, never one that a
// container of the slot runs or waits for.
func (m *Manager) evict(sc *natsapi.SlotCode, want string) error {
	limit := int64(sc.GetCacheBytes()) //nolint:gosec // a size
	if limit <= 0 {
		return nil
	}
	inUse := map[string]bool{want: true}
	for _, o := range m.cfg.Cache.all() {
		o.mu.Lock()
		inUse[o.running], inUse[o.want.GetSha256()] = true, true // each container's own, when they run different games
		o.mu.Unlock()
	}
	vs := m.cachedLocked()
	type entry struct {
		sha   string
		used  time.Time
		bytes int64
	}
	var es []entry
	var total int64
	for _, sha := range vs {
		fi, err := os.Stat(m.manifest(sha))
		if err != nil {
			continue
		}
		n := dirBytes(m.dir(sha))
		total += n
		es = append(es, entry{sha, fi.ModTime(), n})
	}
	slices.SortFunc(es, func(a, b entry) int { return a.used.Compare(b.used) })
	need := int64(sc.GetMaxUnpackedBytes()) //nolint:gosec // a size
	if need <= 0 || need > limit {
		need = int64(sc.GetBytes()) //nolint:gosec // a size
	}
	for _, e := range es {
		if total+need <= limit {
			break
		}
		if inUse[e.sha] {
			continue
		}
		_ = os.RemoveAll(m.dir(e.sha))
		_ = os.Remove(m.manifest(e.sha))
		total -= e.bytes
		m.cfg.Log.Info("code: evicted from the cache", "sha256", e.sha)
	}
	if total+int64(sc.GetBytes()) > limit { //nolint:gosec // a size
		return fail(reasonCacheFull, false, fmt.Errorf("the cache holds %d bytes the running version needs; %d more do not fit in %d", total, sc.GetBytes(), limit))
	}
	return nil
}

func dirBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// codeDir is where the launcher finds a version in the game's volume.
func codeDir(sha string) string { return filepath.Join(".arena", "code", sha) }

// copyIn copies a cached version into the game's volume at .arena/code/<sha>/, root's and read-only to the game,
// through a temporary folder and a rename; the volume is the game's, so every access goes through an os.Root.
func (m *Manager) copyIn(sha string) error {
	root, err := os.OpenRoot(m.cfg.GameDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := mkdirRoot(root, filepath.Join(".arena", "code")); err != nil {
		return err
	}
	dst := codeDir(sha)
	if fi, err := root.Lstat(dst); err == nil && fi.IsDir() {
		if ok, _ := sameTree(m.dir(sha), root, dst); ok {
			return nil
		}
	}
	tmp := filepath.Join(".arena", "code", ".copy-"+sha)
	_ = root.RemoveAll(tmp)
	if err := root.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	src := m.dir(sha)
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil || rel == "." {
			return err
		}
		to := filepath.Join(tmp, rel)
		if d.IsDir() {
			return root.Mkdir(to, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", rel)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := root.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		_ = root.RemoveAll(tmp)
		return err
	}
	_ = root.RemoveAll(dst)
	return root.Rename(tmp, dst)
}

// mkdirRoot makes a folder path of the volume, root's, mode 0755, replacing anything else in its place.
func mkdirRoot(root *os.Root, p string) error {
	if fi, err := root.Lstat(p); err == nil && !fi.IsDir() {
		if err := root.RemoveAll(p); err != nil {
			return err
		}
	}
	if err := root.MkdirAll(p, 0o755); err != nil {
		return err
	}
	for d := p; d != "." && d != ""; d = filepath.Dir(d) {
		if err := root.Lchown(d, 0, 0); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if err := root.Chmod(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// sameTree reports whether the volume's copy holds the cache's files with their sizes (a restarted agent keeps it).
func sameTree(src string, root *os.Root, dst string) (bool, error) {
	same := true
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !same {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		fi, err := root.Lstat(filepath.Join(dst, rel))
		if err != nil {
			same = false
			return nil
		}
		if d.Type().IsRegular() {
			si, _ := d.Info()
			same = fi.Mode().IsRegular() && si != nil && fi.Size() == si.Size()
		}
		return nil
	})
	return same, err
}

// prune removes the versions in the game's volume other than keep.
func (m *Manager) prune(keep string) {
	root, err := os.OpenRoot(m.cfg.GameDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Join(".arena", "code"))
	if err != nil {
		return
	}
	names, _ := f.Readdirnames(-1)
	_ = f.Close()
	for _, n := range names {
		if n != keep {
			_ = root.RemoveAll(filepath.Join(".arena", "code", n))
		}
	}
}
