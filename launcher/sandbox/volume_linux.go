//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// GameFolders are the only folders of its volume a game may write (D11 (5)): its home (ARENA_DATA_DIR), its
// temporary files (TMPDIR, and /tmp in the runtime images points there), its logs (GAME_LOG_DIR) and its crash dumps
// (GAME_DUMP_DIR), as Architecture › Shared volume layout names them.
var GameFolders = []string{"home", "tmp", "logs", "crash"}

// ArenaDir is the agent's folder in the volume; code is under its code/ folder.
const ArenaDir = ".arena"

// PrepareVolume makes the volume's root and .arena/ root-owned and not writable by anyone else (FluxOS makes the
// volume world-writable, P2.8 F19), and gives the tenancy's user its four folders, mode 0700. A folder that is not
// a folder of that user (a file, a link, another tenancy's or an earlier image's) is removed first, without
// following any link. It returns the four folders' paths, for Landlock.
func PrepareVolume(dataDir string, uid, gid int) ([]string, error) {
	if uid <= 0 || gid <= 0 {
		return nil, errors.New("sandbox: the volume's user must not be root")
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := root.Chown(".", 0, 0); err != nil {
		return nil, fmt.Errorf("the volume's root: %w", err)
	}
	if err := root.Chmod(".", 0o755); err != nil {
		return nil, fmt.Errorf("the volume's root: %w", err)
	}
	if fi, err := root.Lstat(ArenaDir); err == nil {
		if !fi.IsDir() {
			if err := root.RemoveAll(ArenaDir); err != nil {
				return nil, err
			}
		} else {
			if err := root.Lchown(ArenaDir, 0, 0); err != nil {
				return nil, err
			}
			if err := root.Chmod(ArenaDir, 0o755); err != nil {
				return nil, err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var paths []string
	for _, name := range GameFolders {
		if fi, err := root.Lstat(name); err == nil {
			st, _ := fi.Sys().(*syscall.Stat_t)
			if !fi.IsDir() || st == nil || int(st.Uid) != uid || int(st.Gid) != gid {
				if err := root.RemoveAll(name); err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := root.Lchown(name, uid, gid); err != nil {
			return nil, err
		}
		if err := root.Chmod(name, 0o700); err != nil {
			return nil, err
		}
		paths = append(paths, filepath.Join(dataDir, name))
	}
	return paths, nil
}
