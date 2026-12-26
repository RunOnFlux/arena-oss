//go:build linux && devlauncher

package launcher

// arena-dev's launcher (arena plan P2.8 D24): the same control loop, wire and process contract, with no sandbox.
// The game runs as this process's own user in its own process group, which stands for the tenancy's user: "every
// process of the user" is that group, and the entry must be this user's, as the agent that wrote it runs as it too. Built only with the tag devlauncher, for the simulated fleet on a
// developer's machine without root; the released launcher and the runtime images never have it.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher/sandbox"
)

const devLauncher = true

var entryOwner = os.Getuid()

// devGroup is the process group of the game last started: the dev launcher's "user".
var devGroup struct {
	mu   sync.Mutex
	pgid int
}

var (
	boxKillUser    = devKill
	boxPrepare     = devPrepare
	boxStart       = devStart
	boxSignalGroup = sandbox.SignalGroup
	boxClean       = devClean
)

// devKill sends SIGKILL to the game's process group until none of it is left, within the time given.
func devKill(_ int, within, every time.Duration) ([]sandbox.Process, error) {
	devGroup.mu.Lock()
	pgid := devGroup.pgid
	devGroup.mu.Unlock()
	if pgid == 0 {
		return nil, nil
	}
	deadline := time.Now().Add(within)
	for {
		if err := unix.Kill(-pgid, unix.SIGKILL); errors.Is(err, unix.ESRCH) {
			return nil, nil
		}
		if time.Now().After(deadline) {
			return []sandbox.Process{{PID: pgid}}, errors.New("devlauncher: the game's process group outlived SIGKILL")
		}
		time.Sleep(every)
	}
}

// devPrepare makes the game's four folders in the volume, as this process's user.
func devPrepare(dataDir string, _, _ int) ([]string, error) {
	var paths []string
	for _, name := range sandbox.GameFolders {
		p := filepath.Join(dataDir, name)
		if err := os.MkdirAll(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// devClean ends the game's group and empties the volume but for the agent's folder.
func devClean(dataDir string, uid int, within, every time.Duration) error {
	if _, err := devKill(uid, within, every); err != nil {
		return err
	}
	return sandbox.EmptyVolume(dataDir)
}

// devStart starts the entry in a process group of its own, with the spec's arguments, environment and folder.
func devStart(spec sandbox.Spec, stdout, stderr *os.File) (int, sandbox.Report, error) {
	pid, err := syscall.ForkExec(spec.Path, spec.Args, &syscall.ProcAttr{Dir: spec.Dir, Env: spec.Env,
		Files: []uintptr{0, stdout.Fd(), stderr.Fd()}, Sys: &syscall.SysProcAttr{Setpgid: true}})
	if err != nil {
		return 0, sandbox.Report{}, err
	}
	devGroup.mu.Lock()
	devGroup.pgid = pid
	devGroup.mu.Unlock()
	return pid, sandbox.Report{}, nil
}
