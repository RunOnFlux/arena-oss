//go:build unix

package proc

import (
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"syscall"
)

func shell(line string) *exec.Cmd { return exec.Command("/bin/sh", "-c", line) } //nolint:gosec // the studio's own command

// family is a process group, and the guard that ends it when arena dev is gone.
type family struct {
	group int
	guard *exec.Cmd
	rope  io.WriteCloser // the guard's input: it ends with arena dev
}

// guard waits for a line that says all is over. Its input ending without one means arena dev is gone.
const guard = `trap '' HUP INT TERM; read -r over || kill -s KILL -- "-$1" 2>/dev/null`

func (f *family) start(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	f.group = cmd.Process.Pid
	f.guard = exec.Command("/bin/sh", "-c", guard, "arena-dev-guard", strconv.Itoa(f.group)) //nolint:gosec // a number
	f.guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}                                // Ctrl+C is not for it
	var err error
	if f.rope, err = f.guard.StdinPipe(); err == nil {
		err = f.guard.Start()
	}
	if err != nil {
		f.kill()
		_ = cmd.Wait()
		return fmt.Errorf("%w: %w", errStart, err)
	}
	return nil
}

func (f *family) ask() error { return syscall.Kill(-f.group, syscall.SIGTERM) }

func (f *family) kill() { _ = syscall.Kill(-f.group, syscall.SIGKILL) }

func (f *family) alive() bool { return syscall.Kill(-f.group, 0) == nil }

func (f *family) close() {
	_, _ = io.WriteString(f.rope, "over\n")
	_ = f.guard.Wait()
}
