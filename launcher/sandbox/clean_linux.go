//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sharedPlaces are the container's folders outside the volume that any user of an image could write, were a layer of
// the sandbox missing on its node (no Landlock): what the user has there goes too.
var sharedPlaces = []string{"/dev/shm", "/dev/mqueue", "/tmp", "/var/tmp"}

// Clean ends a tenancy (arena plan P2.8 quick start D13): it kills every process of uid, empties the volume but for the
// agent's folder and removes uid's files from the places every user can write, then looks again. An error says what is
// left: the server must then run no other game.
func Clean(dataDir string, uid int, within, every time.Duration) error {
	kill := func() error {
		left, err := KillUser(uid, within, every)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return fmt.Errorf("processes left: %v", left)
		}
		return nil
	}
	if err := kill(); err != nil {
		return err
	}
	if err := EmptyVolume(dataDir); err != nil {
		return err
	}
	for _, dir := range sharedPlaces {
		if err := removeOwned(dir, uid); err != nil {
			return err
		}
	}
	if left, err := Processes(uid); err != nil {
		return err
	} else if len(left) > 0 {
		return fmt.Errorf("processes left: %v", left)
	}
	return ipcLeft(uid)
}

// EmptyVolume removes everything in the volume but the agent's folder, following no link, and checks it is gone.
func EmptyVolume(dataDir string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	left, err := gameEntries(root)
	if err != nil {
		return err
	}
	for _, name := range left {
		if err := root.RemoveAll(name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if left, err = gameEntries(root); err == nil && len(left) > 0 {
		err = fmt.Errorf("files left: %q", left)
	}
	return err
}

func gameEntries(root *os.Root) ([]string, error) {
	es, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		if e.Name() != ArenaDir {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// removeOwned removes what uid owns directly in dir; a dir that is missing or a link (the runtime images' /tmp, into the
// volume) has nothing of its own.
func removeOwned(dir string, uid int) error {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return nil //nolint:nilerr // not there
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range es {
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// ipcLeft reports System V shared memory, semaphores and queues of uid, which outlive their processes. The call filter
// refuses to make them; one that is there says the sandbox did not hold.
func ipcLeft(uid int) error {
	for _, kind := range []string{"shm", "sem", "msg"} {
		b, err := os.ReadFile("/proc/sysvipc/" + kind)
		if err != nil {
			continue // a kernel without it has none
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		cols := strings.Fields(lines[0])
		for _, l := range lines[1:] {
			for i, f := range strings.Fields(l) {
				if i < len(cols) && (cols[i] == "uid" || cols[i] == "cuid") && f == strconv.Itoa(uid) {
					return fmt.Errorf("left in System V %s: %s", kind, strings.Join(strings.Fields(l), " "))
				}
			}
		}
	}
	return nil
}
