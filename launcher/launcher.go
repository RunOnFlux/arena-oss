//go:build linux

package launcher

import (
	"bufio"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/native"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

// Agent is the launcher's side of the agent (D12). Each call may fail while the agent is away; the launcher keeps
// the game as it is and tries again.
type Agent interface {
	// Desired waits for a desired state of a generation other than after and returns it, or fails.
	Desired(ctx context.Context, after uint64) (Desired, error)
	// Report tells the agent the actual state.
	Report(ctx context.Context, a Actual) error
	// Logs hands over log lines.
	Logs(ctx context.Context, lines []LogLine) error
}

// Retry is how long the launcher waits before it asks a failing agent again. It is the one interval the launcher
// cannot take from the desired state, which it may not have yet: a fixed format of the process, not a tunable.
const Retry = time.Second

// PATH is the game's fixed PATH (D10).
const PATH = "/usr/local/bin:/usr/bin:/bin"

// Launcher runs one game at a time.
type Launcher struct {
	agent   Agent
	dataDir string

	ctx     context.Context
	reports chan Actual
	logs    atomic.Pointer[chan LogLine]
	dropped atomic.Uint64
	every   atomic.Int64 // Desired.ReportEvery

	// The control loop's own state.
	desired   Desired
	have      bool
	actual    Actual
	pid       int
	exited    chan unix.WaitStatus
	crashes   []time.Time
	started   bool // the desired state's game was started once: later starts are restarts
	restartAt *time.Timer
}

// New makes a launcher for the volume at dataDir (/data in the runtime images).
func New(agent Agent, dataDir string) *Launcher {
	return &Launcher{agent: agent, dataDir: dataDir, reports: make(chan Actual, 1)}
}

// Run runs until ctx ends, then stops the game.
func (l *Launcher) Run(ctx context.Context) error {
	l.ctx = ctx
	startReaper()
	desired := make(chan Desired)
	go l.poll(ctx, desired)
	go l.reporter(ctx)
	l.actual = Actual{State: StateIdle}
	l.report()
	never := make(chan time.Time)
	for {
		var restart <-chan time.Time = never
		if l.restartAt != nil {
			restart = l.restartAt.C
		}
		select {
		case <-ctx.Done():
			l.stop()
			return ctx.Err()
		case d := <-desired:
			l.apply(d)
		case ws := <-l.exited:
			l.onExit(ws)
		case <-restart:
			l.restartAt = nil
			l.start()
		}
	}
}

// poll asks the agent for each new desired state; a state that breaks a rule is reported and dropped.
func (l *Launcher) poll(ctx context.Context, out chan<- Desired) {
	var gen uint64
	for ctx.Err() == nil {
		d, err := l.agent.Desired(ctx, gen)
		if err != nil {
			sleep(ctx, Retry)
			continue
		}
		gen = d.Generation
		if err := d.Validate(); err != nil {
			l.event("refused a desired state: %v", err)
			select {
			case out <- Desired{Generation: d.Generation, Action: "invalid:" + Action(err.Error())}:
			case <-ctx.Done():
			}
			continue
		}
		select {
		case out <- d:
		case <-ctx.Done():
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// reporter sends the newest actual state, again until the agent takes it, and again when more log lines were
// dropped since it last did, or when there was traffic, every Desired.ReportEvery.
func (l *Launcher) reporter(ctx context.Context) {
	tick := time.NewTicker(Retry)
	defer tick.Stop()
	var last Actual
	sent, have := true, false
	var at time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case last = <-l.reports:
			sent, have = false, true
		case <-tick.C:
			if have && last.DroppedLines != l.dropped.Load() {
				sent = false
			}
			if every := time.Duration(l.every.Load()); have && every > 0 && time.Since(at) >= every {
				if s, r := traffic(); s != last.SentBytes || r != last.ReceivedBytes {
					sent = false
				}
			}
		}
		if !sent {
			at = time.Now()
			last.SentBytes, last.ReceivedBytes = traffic()
			last.DroppedLines = l.dropped.Load()
			sent = l.agent.Report(ctx, last) == nil
		}
	}
}

func (l *Launcher) report() {
	a := l.actual
	select {
	case <-l.reports:
	default:
	}
	l.reports <- a
}

func (l *Launcher) apply(d Desired) {
	if strings.HasPrefix(string(d.Action), "invalid:") {
		// The current game, if any, is left as it is; the refusal is reported against the new generation.
		a := l.actual
		a.Generation, a.State, a.Reason, a.Detail = d.Generation, StateFailed, ReasonBadState, strings.TrimPrefix(string(d.Action), "invalid:")
		if l.pid != 0 {
			a.State = StateRunning
		}
		l.actual = a
		l.report()
		return
	}
	if l.logs.Load() == nil {
		ch := make(chan LogLine, d.Settings.LogQueueLines)
		l.logs.Store(&ch)
		go l.sender(ch)
	}
	l.every.Store(int64(d.ReportEvery))
	if l.have && sameRun(l.desired, d) && (l.pid != 0 || l.restartAt != nil) {
		l.desired, l.actual.Generation = d, d.Generation
		l.report()
		return
	}
	l.stop()
	l.desired, l.have = d, true
	l.crashes, l.started = nil, false
	l.actual = Actual{Generation: d.Generation, State: StateIdle, LastExit: l.actual.LastExit}
	switch d.Action {
	case ActionRun:
		l.start()
	case ActionClean:
		l.clean()
	default:
		l.report()
	}
}

// clean removes what the user of the desired state left: the server is another game's next (arena plan P2.8 quick start D13).
func (l *Launcher) clean() {
	d := l.desired
	if err := boxClean(l.dataDir, d.UID, d.Settings.StopGrace, d.Settings.KillEvery); err != nil {
		l.fail(ReasonNotClean, err)
		return
	}
	l.actual = Actual{Generation: d.Generation, State: StateClean} // nor does the next game hear how this one ended
	l.event("cleaned: nothing of user %d is left", d.UID)
	l.report()
}

func (l *Launcher) fail(reason string, err error) {
	l.actual.State, l.actual.PID, l.actual.Reason, l.actual.Detail = StateFailed, 0, reason, err.Error()
	l.event("failed: %s: %v", reason, err)
	l.report()
}

// start starts the desired game: the user's leftovers ended, the volume prepared, the entry checked, the sandbox.
func (l *Launcher) start() {
	d := l.desired
	s := d.Settings
	if left, err := boxKillUser(d.UID, s.StopGrace, s.KillEvery); err != nil || len(left) > 0 {
		l.fail(ReasonKill, fmt.Errorf("left %v: %w", left, err))
		return
	}
	writable, err := boxPrepare(l.dataDir, d.UID, d.GID)
	if err != nil {
		l.fail(ReasonVolume, err)
		return
	}
	codeDir := filepath.Join(l.dataDir, sandbox.ArenaDir, "code", d.Version)
	entry := filepath.Join(codeDir, filepath.FromSlash(d.Entry))
	if err := checkEntry(l.dataDir, codeDir, entry, d.Runtime); err != nil {
		l.fail(ReasonBadEntry, err)
		return
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		l.fail(ReasonSandbox, err)
		return
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		l.fail(ReasonSandbox, err)
		return
	}
	spec := sandbox.Spec{UID: d.UID, GID: d.GID, Path: entry, Args: append([]string{entry}, d.Args...),
		Env: l.env(d), Dir: filepath.Join(l.dataDir, "home"), Limits: sandbox.Limits(s.Limits), Writable: writable, TCPPorts: d.TCPPorts}
	var rep sandbox.Report
	pid, exited, err := startWatched(func() (int, error) {
		p, r, err := boxStart(spec, outW, errW)
		rep = r
		return p, err
	})
	_ = outW.Close()
	_ = errW.Close()
	if err != nil {
		_ = outR.Close()
		_ = errR.Close()
		l.fail(ReasonSandbox, err)
		return
	}
	go l.pump(outR, SourceStdout, s)
	go l.pump(errR, SourceStderr, s)
	l.pid, l.exited = pid, exited
	if l.started {
		l.actual.Restarts++
	}
	l.started = true
	l.actual.State, l.actual.PID, l.actual.Version, l.actual.Landlock = StateRunning, pid, d.Version, rep.Landlock
	l.actual.TCPConfined = rep.TCPConfined
	l.actual.Reason, l.actual.Detail = "", ""
	if devLauncher {
		l.event("started version %s with no sandbox (devlauncher)", d.Version)
	} else {
		l.event("started version %s as user %d (Landlock %d, %d call filters)", d.Version, d.UID, rep.Landlock, rep.SeccompFilters)
		if len(d.TCPPorts) > 0 && !rep.TCPConfined {
			l.event("the node's kernel cannot keep the game to its TCP ports %v", d.TCPPorts)
		}
	}
	l.report()
}

// env is the game's whole environment (D10): the launcher's own is never passed on (TM17).
func (l *Launcher) env(d Desired) []string {
	ports := make([]string, len(d.Ports))
	for i, p := range d.Ports {
		ports[i] = strconv.Itoa(p)
	}
	home := filepath.Join(l.dataDir, "home")
	env := []string{
		"ARENA_PORTS=" + strings.Join(ports, ","),
		"ARENA_DATA_DIR=" + home,
		"AGENT_URL=" + d.AgentURL,
		"FLUX_APP_NAME=" + d.AppName,
		"HOME=" + home,
		"TMPDIR=" + filepath.Join(l.dataDir, "tmp"),
		"GAME_LOG_DIR=" + filepath.Join(l.dataDir, "logs"),
		"GAME_DUMP_DIR=" + filepath.Join(l.dataDir, "crash"),
		"PATH=" + PATH,
	}
	has := func(k string) bool {
		for _, kv := range d.Env {
			if strings.HasPrefix(kv, k+"=") {
				return true
			}
		}
		return false
	}
	if d.Runtime == bundle.RuntimeGo {
		if d.GoMemLimit != "" && !has("GOMEMLIMIT") {
			env = append(env, "GOMEMLIMIT="+d.GoMemLimit)
		}
		if d.GoMaxProcs > 0 && !has("GOMAXPROCS") {
			env = append(env, "GOMAXPROCS="+strconv.Itoa(d.GoMaxProcs))
		}
	}
	if d.Runtime == bundle.RuntimeNative {
		// The libraries a native server ships beside its entry; the folder is root's, as all its code.
		env = append(env, "LD_LIBRARY_PATH="+filepath.Dir(filepath.Join(l.dataDir, sandbox.ArenaDir, "code", d.Version, filepath.FromSlash(d.Entry))))
	}
	return append(env, d.Env...)
}

// checkEntry refuses an entry that is missing, reached through a link, writable by anyone but root at any step from
// the volume, or not executable; on runtime go, also one that is not a static linux/amd64 ELF binary (P2.8 L1), and on
// native, one the image's loader and libraries could not start (arena plan P2.8 container lending D25).
func checkEntry(dataDir, codeDir, entry, runtime string) error {
	rel, err := filepath.Rel(dataDir, entry)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("%s is outside the volume", entry)
	}
	p := dataDir
	for _, c := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, c)
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, _ := fi.Sys().(*syscall.Stat_t)
		if fi.Mode()&os.ModeSymlink != 0 || st == nil || int(st.Uid) != entryOwner || fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s is not root's alone (a link, another owner, or writable by others)", p)
		}
		if p == entry && (!fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0) {
			return fmt.Errorf("%s is not an executable file", p)
		}
	}
	switch runtime {
	case bundle.RuntimeGo:
	case bundle.RuntimeNative:
		name, err := filepath.Rel(codeDir, entry)
		if err != nil {
			return err
		}
		return native.Check(os.DirFS(codeDir), filepath.ToSlash(name))
	default:
		return nil
	}
	f, err := elf.Open(entry)
	if err != nil {
		return fmt.Errorf("%s is not an ELF binary: %w", filepath.Base(entry), err)
	}
	defer func() { _ = f.Close() }()
	if err := native.Header(f, filepath.Base(entry)); err != nil {
		return err
	}
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			return fmt.Errorf("%s is dynamically linked: build it with CGO_ENABLED=0 (arena build does)", filepath.Base(entry))
		}
	}
	return nil
}

var oomRe = regexp.MustCompile(`(?m)^oom_kill (\d+)$`)

// oomKills reads the container's count of OOM kills (cgroup v2), or -1.
func oomKills() int {
	b, err := os.ReadFile("/sys/fs/cgroup/memory.events")
	if err != nil {
		return -1
	}
	m := oomRe.FindSubmatch(b)
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n
}

func (l *Launcher) onExit(ws unix.WaitStatus) {
	d := l.desired
	l.pid, l.exited = 0, nil
	ex := &Exit{Code: ws.ExitStatus(), At: time.Now()}
	if ws.Signaled() {
		ex.Code, ex.Signal = -1, unix.SignalName(ws.Signal())
		ex.OOM = ws.Signal() == unix.SIGKILL && oomKills() > 0
	}
	l.actual.LastExit, l.actual.PID = ex, 0
	// Whatever the game left behind goes with it (P2.8 L4).
	if left, err := boxKillUser(d.UID, d.Settings.StopGrace, d.Settings.KillEvery); err != nil || len(left) > 0 {
		l.fail(ReasonKill, fmt.Errorf("left %v: %w", left, err))
		return
	}
	if l.actual.State == StateStopping || d.Action != ActionRun {
		l.actual.State = StateIdle
		l.report()
		return
	}
	if ex.Signal == "" && ex.Code == 0 {
		// Exit and restart: started again at once (D10).
		l.event("exited with code 0; starting it again")
		l.start()
		return
	}
	l.event("exited with code %d %s (OOM %v)", ex.Code, ex.Signal, ex.OOM)
	now := time.Now()
	s := d.Settings
	kept := l.crashes[:0]
	for _, c := range l.crashes {
		if now.Sub(c) < s.CrashLoopWindow {
			kept = append(kept, c)
		}
	}
	l.crashes = append(kept, now)
	if len(l.crashes) >= s.CrashLoopCount {
		l.fail(ReasonCrashLoop, fmt.Errorf("%d crashes within %s", len(l.crashes), s.CrashLoopWindow))
		return
	}
	delay := s.BackoffFirst
	for i := 1; i < len(l.crashes) && delay < s.BackoffMax; i++ {
		delay *= 2
	}
	delay = min(delay, s.BackoffMax)
	l.actual.State = StateBackoff
	l.restartAt = time.NewTimer(delay)
	l.report()
}

// stop ends the game: SIGTERM to its process group, then SIGKILL to every process of its user after the grace
// (D10). It waits for the exit itself.
func (l *Launcher) stop() {
	if l.restartAt != nil {
		l.restartAt.Stop()
		l.restartAt = nil
	}
	if l.pid == 0 {
		return
	}
	d := l.desired
	l.actual.State = StateStopping
	l.report()
	_ = boxSignalGroup(l.pid, unix.SIGTERM)
	timer := time.NewTimer(d.Settings.StopGrace)
	defer timer.Stop()
	select {
	case ws := <-l.exited:
		l.onExit(ws)
		return
	case <-timer.C:
	}
	_, _ = boxKillUser(d.UID, d.Settings.StopGrace, d.Settings.KillEvery)
	timer.Reset(d.Settings.StopGrace)
	select {
	case ws := <-l.exited:
		l.onExit(ws)
	case <-timer.C:
		l.pid, l.exited = 0, nil
		l.fail(ReasonKill, fmt.Errorf("the game's process did not end within %s of SIGKILL", d.Settings.StopGrace))
	}
}

// pump reads one of the game's streams as lines into the log queue; a line over the cap is cut, and a line the
// queue has no room for is dropped and counted, so a game that prints without end never slows or grows the
// launcher (P2.8 L10).
func (l *Launcher) pump(r io.ReadCloser, source string, s Settings) {
	defer func() { _ = r.Close() }()
	br := bufio.NewReaderSize(r, s.LogLineBytes)
	skipping := false
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			if !skipping {
				l.enqueue(LogLine{Source: source, At: time.Now(), Text: strings.TrimRight(string(line), "\n")})
			}
			skipping = errors.Is(err, bufio.ErrBufferFull)
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

func (l *Launcher) event(format string, a ...any) {
	l.enqueue(LogLine{Source: SourceLauncher, At: time.Now(), Text: fmt.Sprintf(format, a...)})
}

func (l *Launcher) enqueue(line LogLine) {
	ch := l.logs.Load()
	if ch == nil {
		return // no desired state yet: nothing has run
	}
	select {
	case *ch <- line:
	default:
		l.dropped.Add(1)
	}
}

// sender hands queued lines to the agent in batches; a batch the agent does not take is dropped and counted.
func (l *Launcher) sender(ch chan LogLine) {
	for {
		var batch []LogLine
		select {
		case <-l.ctx.Done():
			return
		case line := <-ch:
			batch = append(batch, line)
		}
		for more := true; more && len(batch) < cap(ch); {
			select {
			case line := <-ch:
				batch = append(batch, line)
			default:
				more = false
			}
		}
		if err := l.agent.Logs(l.ctx, batch); err != nil {
			l.dropped.Add(uint64(len(batch)))
		}
	}
}

// The reaper: as the container's first process, or its subreaper elsewhere, the launcher is the parent of every
// orphan, and reaps them all. The game's own exit is handed to whoever watches its process ID.
var reaper struct {
	once    sync.Once
	mu      sync.Mutex
	waiters map[int]chan unix.WaitStatus
}

func startReaper() {
	reaper.once.Do(func() {
		reaper.waiters = map[int]chan unix.WaitStatus{}
		_ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
		sig := make(chan os.Signal, 16)
		signal.Notify(sig, unix.SIGCHLD)
		go func() {
			tick := time.NewTicker(Retry)
			for {
				select {
				case <-sig:
				case <-tick.C:
				}
				reapAll()
			}
		}()
	})
}

func reapAll() {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
		if ch, ok := reaper.waiters[pid]; ok {
			ch <- ws
			delete(reaper.waiters, pid)
		}
	}
}

// startWatched starts a process under the reaper's lock, so its exit cannot be reaped before it is watched.
func startWatched(start func() (int, error)) (int, chan unix.WaitStatus, error) {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	pid, err := start()
	var ch chan unix.WaitStatus
	if pid > 0 {
		ch = make(chan unix.WaitStatus, 1)
		reaper.waiters[pid] = ch
	}
	return pid, ch, err
}
