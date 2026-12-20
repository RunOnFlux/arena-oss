//go:build linux

package sandbox

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Process is a live process of a tenancy's user, as /proc shows it.
type Process struct {
	PID   int
	State string
	Name  string
}

// Processes lists the processes, not yet reaped zombies excepted, that have uid as any of their user IDs.
func Processes(uid int) ([]Process, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []Process
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, uids, ok := procStatus(pid)
		if !ok || p.State == "Z" || p.State == "X" {
			continue
		}
		for _, id := range uids {
			if id == uid {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func procStatus(pid int) (Process, []int, bool) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return Process{}, nil, false
	}
	defer func() { _ = f.Close() }()
	p := Process{PID: pid}
	var uids []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), ":")
		v = strings.TrimSpace(v)
		switch k {
		case "Name":
			p.Name = v
		case "State":
			p.State, _, _ = strings.Cut(v, " ")
		case "Uid":
			for _, s := range strings.Fields(v) {
				n, err := strconv.Atoi(s)
				if err == nil {
					uids = append(uids, n)
				}
			}
		}
	}
	return p, uids, len(uids) > 0
}

// signalUser sends sig to every process of uid at once: kill(-1) from a thread whose real and effective user are
// uid reaches exactly the processes that user may signal, those whose real or saved user is uid, and the kernel
// does it under the task-list lock, so a process forking meanwhile cannot slip past (fork bombs). The thread keeps
// root as its saved user to return to it; it has no effective capability while it is uid, so it cannot reach
// anyone else's process. If it cannot return to root, the thread is never handed back to Go and ends with its
// goroutine.
func signalUser(uid int, sig unix.Signal) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// Raw calls: Go's own Setresuid changes every thread of the process.
		if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, uintptr(uid), uintptr(uid), ^uintptr(0)); e != 0 { //nolint:gosec // a uid
			runtime.UnlockOSThread()
			done <- fmt.Errorf("become %d: %w", uid, e)
			return
		}
		_, _, ke := unix.RawSyscall(unix.SYS_KILL, ^uintptr(0), uintptr(sig), 0) // kill(-1, sig)
		if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, 0, 0, 0); e != 0 {
			done <- fmt.Errorf("return to root: %w", e) // the thread stays locked and dies with this goroutine
			return
		}
		runtime.UnlockOSThread()
		if ke != 0 && !errors.Is(ke, unix.ESRCH) {
			done <- fmt.Errorf("kill: %w", ke)
			return
		}
		done <- nil
	}()
	return <-done
}

// KillUser sends SIGKILL to every process of uid until none is left, or until within has passed; it returns the
// processes still alive then. Zombies are not counted: whoever is their parent reaps them (the launcher, as the
// container's first process or its subreaper, reaps those reparented to it).
func KillUser(uid int, within, every time.Duration) ([]Process, error) {
	if uid <= 0 {
		return nil, errors.New("sandbox: KillUser needs a user other than root")
	}
	deadline := time.Now().Add(within)
	for {
		if err := signalUser(uid, unix.SIGKILL); err != nil {
			return nil, err
		}
		left, err := Processes(uid)
		if err != nil || len(left) == 0 || time.Now().After(deadline) {
			return left, err
		}
		time.Sleep(every)
	}
}

// SignalGroup sends sig to the process group pgid.
func SignalGroup(pgid int, sig unix.Signal) error {
	err := unix.Kill(-pgid, sig)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}
