//go:build linux

package sandbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Spec is what the second stage applies before it executes the game.
type Spec struct {
	// UID and GID are the tenancy's user and group (D11 (1)); never 0.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// Path is the program to execute (absolute), Args its argv (Args[0] included), Env its whole environment.
	Path string   `json:"path"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
	// Dir is the working directory, entered as the tenancy's user.
	Dir string `json:"dir"`
	// Limits are D11 (4)'s.
	Limits Limits `json:"limits"`
	// Writable are the folders the game may write beneath when Landlock confines it (D11 (5), (7)). Everything else
	// is readable and executable as the files' own modes allow, and /dev's existing devices writable.
	Writable []string `json:"writable"`
	// TCPPorts, when any, are the only TCP ports the game may listen on: beside a neighbour of another tenancy, which its
	// network reaches (arena plan P2.8 container lending T36). Landlock confines them from ABI 4; on an older kernel the
	// game runs without, and the report says so.
	TCPPorts []int `json:"tcpPorts,omitempty"`
}

// Limits are the resource limits of D11 (4).
type Limits struct {
	// Processes is RLIMIT_NPROC: the most processes and threads the tenancy's user may have on the node's kernel.
	Processes uint64 `json:"processes"`
	// OpenFiles is RLIMIT_NOFILE per process.
	OpenFiles uint64 `json:"openFiles"`
}

// Report is what the second stage found, for the launcher's events.
type Report struct {
	// Landlock is the kernel's Landlock ABI version in force, or 0 where the kernel or Docker's filter has none.
	Landlock int `json:"landlock"`
	// SeccompFilters is the number of system-call filters on the game: Docker's and ours.
	SeccompFilters int `json:"seccompFilters"`
	// TCPConfined: the game may bind no TCP port but Spec.TCPPorts.
	TCPConfined bool `json:"tcpConfined,omitempty"`
}

// OOMScoreAdj is the game's out-of-memory score: the kernel kills it before the launcher (D11 (6)).
const OOMScoreAdj = 1000

// stage2Arg0 marks the second stage in argv[0]; fd 3 carries its Spec and fd 4 its report back.
const stage2Arg0 = "arena-launcher-sandbox"

// maxSpecBytes bounds what the second stage reads from fd 3.
const maxSpecBytes = 1 << 20

// Init runs the second stage when this process is one; it must be the first call of main (and of TestMain in a
// test that starts games). Otherwise it returns at once.
func Init() {
	if len(os.Args) == 0 || os.Args[0] != stage2Arg0 {
		return
	}
	stage2()
}

// ErrSandbox wraps every refusal to run code because a part of the sandbox could not be made (D11).
var ErrSandbox = errors.New("sandbox not made")

// Start starts the game under the sandbox with stdout and stderr, in a process group of its own, and returns its
// process ID once the game's program is executing. The caller reaps it. If any part of the sandbox fails, nothing
// of the game runs and the error wraps ErrSandbox with the part that failed.
func Start(spec Spec, stdout, stderr *os.File) (int, Report, error) {
	var rep Report
	if runtime.GOARCH != "amd64" {
		return 0, rep, fmt.Errorf("%w: the filter is for amd64, not %s", ErrSandbox, runtime.GOARCH)
	}
	if spec.UID <= 0 || spec.GID <= 0 {
		return 0, rep, fmt.Errorf("%w: the tenancy's user and group must not be root", ErrSandbox)
	}
	self, err := os.Executable()
	if err != nil {
		return 0, rep, err
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return 0, rep, err
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return 0, rep, err
	}
	defer func() { _ = cfgR.Close(); _ = cfgW.Close() }()
	repR, repW, err := os.Pipe()
	if err != nil {
		return 0, rep, err
	}
	defer func() { _ = repR.Close(); _ = repW.Close() }()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return 0, rep, err
	}
	defer func() { _ = devnull.Close() }()
	pid, err := syscall.ForkExec(self, []string{stage2Arg0}, &syscall.ProcAttr{
		Env:   []string{},
		Files: []uintptr{devnull.Fd(), stdout.Fd(), stderr.Fd(), cfgR.Fd(), repW.Fd()},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		return 0, rep, fmt.Errorf("start the sandbox: %w", err)
	}
	_ = cfgR.Close()
	_ = repW.Close()
	if _, err := cfgW.Write(b); err != nil {
		_ = unix.Kill(pid, unix.SIGKILL)
		return pid, rep, fmt.Errorf("%w: hand over the spec: %v", ErrSandbox, err)
	}
	_ = cfgW.Close()
	// The second stage writes its report, then either a failure and exits, or executes the game, which closes the
	// pipe (close-on-exec). So EOF after a report means the game runs.
	sc := bufio.NewScanner(repR)
	var failed string
	reported := false
	for sc.Scan() {
		var line struct {
			Report *Report `json:"report"`
			Failed string  `json:"failed"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			failed = "an unreadable report"
			continue
		}
		if line.Report != nil {
			rep, reported = *line.Report, true
		}
		if line.Failed != "" {
			failed = line.Failed
		}
	}
	if failed != "" {
		return pid, rep, fmt.Errorf("%w: %s", ErrSandbox, failed)
	}
	if !reported {
		return pid, rep, fmt.Errorf("%w: the second stage ended without a report", ErrSandbox)
	}
	return pid, rep, nil
}

// stage2 runs as root in the new process, on one OS thread: every per-thread attribute it sets is the one the
// game inherits at execve.
func stage2() {
	runtime.LockOSThread()
	repF := os.NewFile(4, "report")
	unix.CloseOnExec(4)
	fail := func(part string, err error) {
		b, _ := json.Marshal(map[string]string{"failed": fmt.Sprintf("%s: %v", part, err)})
		_, _ = repF.Write(append(b, '\n'))
		os.Exit(126) //nolint:revive // the second stage ends here when the sandbox cannot be made
	}
	specF := os.NewFile(3, "spec")
	b, err := io.ReadAll(io.LimitReader(specF, maxSpecBytes))
	if err != nil {
		fail("read the spec", err)
	}
	// By the File, never by its number: the File would close 3 again when it is collected, and by then that may be
	// Landlock's ruleset.
	_ = specF.Close()
	var spec Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		fail("read the spec", err)
	}
	if spec.UID <= 0 || spec.GID <= 0 {
		fail("the user", errors.New("root"))
	}
	before, err := readStatus("/proc/thread-self/status")
	if err != nil {
		fail("read the status", err)
	}

	// (4) Limits, and no core files.
	for _, l := range []struct {
		res int
		v   uint64
	}{{unix.RLIMIT_NPROC, spec.Limits.Processes}, {unix.RLIMIT_NOFILE, spec.Limits.OpenFiles}, {unix.RLIMIT_CORE, 0}} {
		if l.res != unix.RLIMIT_CORE && l.v == 0 {
			fail("limits", errors.New("a limit of 0"))
		}
		if err := unix.Setrlimit(l.res, &unix.Rlimit{Cur: l.v, Max: l.v}); err != nil {
			fail("limits", err)
		}
	}
	// (6) The game first for the out-of-memory killer.
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(OOMScoreAdj)), 0); err != nil {
		fail("oom_score_adj", err)
	}
	// (2) The bounding set emptied, while this is still root with CAP_SETPCAP.
	for c := 0; c <= lastCap(); c++ {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(c), 0, 0, 0); err != nil {
			fail("drop the bounding set", fmt.Errorf("capability %d: %w", c, err))
		}
	}
	// Root regains nothing at execve, setuid keeps nothing, and ambient capabilities can never be raised; locked.
	if err := unix.Prctl(unix.PR_SET_SECUREBITS, secureBits, 0, 0, 0); err != nil {
		fail("securebits", err)
	}
	// (1) No other groups, then the tenancy's group and user. Go applies these to every thread.
	if err := syscall.Setgroups(nil); err != nil {
		fail("groups", err)
	}
	if err := syscall.Setresgid(spec.GID, spec.GID, spec.GID); err != nil {
		fail("group", err)
	}
	if err := syscall.Setresuid(spec.UID, spec.UID, spec.UID); err != nil {
		fail("user", err)
	}
	// (2) Every remaining set cleared: permitted and effective went with root; inheritable and ambient here.
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		fail("capabilities", err)
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		fail("ambient capabilities", err)
	}
	// (2) No new privileges, through setuid files or file capabilities.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fail("no_new_privs", err)
	}
	// (7) Landlock where the kernel has it.
	abi, tcp, err := landlock(spec.Writable, spec.TCPPorts)
	if err != nil {
		fail("landlock", err)
	}
	if err := unix.Chdir(spec.Dir); err != nil {
		fail("working directory", err)
	}
	// (3) The call filter, last, so nothing above meets it.
	prog := Program(len(spec.TCPPorts) > 0)
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]} //nolint:gosec // under 65,536 instructions
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&fprog)), 0, 0); err != nil {
		fail("system-call filter", err)
	}
	// Read everything back: the game runs only if each part holds.
	after, err := readStatus("/proc/thread-self/status")
	if err != nil {
		fail("read the status", err)
	}
	if err := verify(spec, before, after); err != nil {
		fail("verify", err)
	}
	rep, _ := json.Marshal(map[string]Report{"report": {Landlock: abi, SeccompFilters: after.seccompFilters, TCPConfined: tcp}})
	if _, err := repF.Write(append(rep, '\n')); err != nil {
		fail("report", err)
	}
	err = syscall.Exec(spec.Path, spec.Args, spec.Env)
	fail("execute "+spec.Path, err)
}

// Securebits (linux/securebits.h): kernel ABI, not tunables.
const (
	secbitNoroot                = 1 << 0
	secbitNorootLocked          = 1 << 1
	secbitNoSetuidFixupLocked   = 1 << 3
	secbitKeepCapsLocked        = 1 << 5
	secbitNoCapAmbientRaise     = 1 << 6
	secbitNoCapAmbientRaiseLock = 1 << 7
	secureBits                  = secbitNoroot | secbitNorootLocked | secbitNoSetuidFixupLocked | secbitKeepCapsLocked |
		secbitNoCapAmbientRaise | secbitNoCapAmbientRaiseLock
)

// lastCap is the kernel's highest capability number.
func lastCap() int {
	b, err := os.ReadFile("/proc/sys/kernel/cap_last_cap")
	if err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return n
		}
	}
	return unix.CAP_LAST_CAP
}

// verify checks the second stage's state before it executes the game.
func verify(spec Spec, before, after status) error {
	for _, id := range after.uids {
		if id != spec.UID {
			return fmt.Errorf("uids %v", after.uids)
		}
	}
	for _, id := range after.gids {
		if id != spec.GID {
			return fmt.Errorf("gids %v", after.gids)
		}
	}
	if len(after.groups) != 0 {
		return fmt.Errorf("groups %v", after.groups)
	}
	for name, v := range after.caps {
		if v != 0 {
			return fmt.Errorf("%s %x", name, v)
		}
	}
	if len(after.caps) != 5 {
		return fmt.Errorf("%d capability sets read", len(after.caps))
	}
	if !after.noNewPrivs {
		return errors.New("no_new_privs is off")
	}
	if after.seccomp != 2 || (after.hasFilters && after.seccompFilters != before.seccompFilters+1) {
		return fmt.Errorf("seccomp mode %d with %d filters, %d before", after.seccomp, after.seccompFilters, before.seccompFilters)
	}
	for _, l := range []struct {
		res int
		v   uint64
	}{{unix.RLIMIT_NPROC, spec.Limits.Processes}, {unix.RLIMIT_NOFILE, spec.Limits.OpenFiles}, {unix.RLIMIT_CORE, 0}} {
		var got unix.Rlimit
		if err := unix.Getrlimit(l.res, &got); err != nil || got.Cur != l.v || got.Max != l.v {
			return fmt.Errorf("limit %d is %+v", l.res, got)
		}
	}
	b, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(OOMScoreAdj) {
		return fmt.Errorf("oom_score_adj %q", b)
	}
	return nil
}

// status is what a process's /proc status says of its credentials and confinement.
type status struct {
	uids, gids, groups      []int
	caps                    map[string]uint64
	noNewPrivs              bool
	seccomp, seccompFilters int
	hasFilters              bool // Seccomp_filters is shown from Linux 5.9
}

func readStatus(p string) (status, error) {
	st := status{caps: map[string]uint64{}}
	f, err := os.Open(p)
	if err != nil {
		return st, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	ints := func(v string) []int {
		var out []int
		for _, s := range strings.Fields(v) {
			n, _ := strconv.Atoi(s)
			out = append(out, n)
		}
		return out
	}
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Uid":
			st.uids = ints(v)
		case "Gid":
			st.gids = ints(v)
		case "Groups":
			st.groups = ints(v)
		case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb":
			n, err := strconv.ParseUint(v, 16, 64)
			if err != nil {
				return st, err
			}
			st.caps[k] = n
		case "NoNewPrivs":
			st.noNewPrivs = v == "1"
		case "Seccomp":
			st.seccomp, _ = strconv.Atoi(v)
		case "Seccomp_filters":
			st.seccompFilters, _ = strconv.Atoi(v)
			st.hasFilters = true
		}
	}
	return st, sc.Err()
}
