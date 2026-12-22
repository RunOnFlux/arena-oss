//go:build linux

package nodereport

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Report is what a Flux node gives a container, measured from inside it (arena plan P2.8 T02, Q1): the facts the
// launcher's sandbox (D11) builds on, which FluxOS does not set and no pinned source states (P2.8 F18). The probe
// prints it as one JSON line when it starts and serves it at GET /report.
type Report struct {
	Kernel string `json:"kernel"`
	// The probe's own user, as the image sets it.
	UID    int   `json:"uid"`
	GID    int   `json:"gid"`
	Groups []int `json:"groups"`
	// From /proc/self/status: the call-filter mode (2: a filter) and how many, no_new_privs, the capability sets.
	Seccomp        string            `json:"seccomp"`
	SeccompFilters string            `json:"seccompFilters"`
	NoNewPrivs     string            `json:"noNewPrivs"`
	Capabilities   map[string]string `json:"capabilities"`
	// SecurityLabel is the LSM label of the process (AppArmor's profile, or SELinux's context).
	SecurityLabel string `json:"securityLabel"`
	// Landlock is the kernel's Landlock ABI version, or the error that says why there is none.
	Landlock string `json:"landlock"`
	// UserNamespace is whether a process can make a user namespace: "ok" or the error.
	UserNamespace string `json:"userNamespace"`
	// Calls are answers to a few harmless calls the launcher refuses, made with zero arguments: EPERM says the
	// node's own filter refuses them already; EFAULT, EINVAL or ok that it lets them through.
	Calls map[string]string `json:"calls"`
	// Cgroup is the cgroup version (1 or 2), whether its folder is writable, and its limits.
	Cgroup         int    `json:"cgroup"`
	CgroupWritable bool   `json:"cgroupWritable"`
	PidsMax        string `json:"pidsMax"`
	MemoryMax      string `json:"memoryMax"`
	CPUMax         string `json:"cpuMax"`
	// NProc and NoFile are the process and open-file limits (soft, hard).
	NProc  [2]uint64 `json:"nproc"`
	NoFile [2]uint64 `json:"nofile"`
	// Sysctls the sandbox's design touches.
	Sysctls map[string]string `json:"sysctls"`
	// Volume is the volume's root: its mode and owner.
	Volume Volume `json:"volume"`
	// Writable lists every folder in which this (non-root) process could make a file, /proc and /sys aside.
	Writable []string `json:"writable"`
}

// Volume describes the volume's root.
type Volume struct {
	Path string `json:"path"`
	Mode string `json:"mode,omitempty"`
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	Err  string `json:"err,omitempty"`
}

// The sysctls reported.
var sysctls = []string{
	"kernel/yama/ptrace_scope", "fs/protected_hardlinks", "fs/protected_symlinks", "kernel/unprivileged_bpf_disabled",
	"user/max_user_namespaces", "kernel/io_uring_disabled", "vm/unprivileged_userfaultfd", "kernel/cap_last_cap",
}

func errName(err error) string {
	if err == nil {
		return "ok"
	}
	var e syscall.Errno
	if errors.As(err, &e) {
		return unix.ErrnoName(e)
	}
	return err.Error()
}

func read(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return errName(err)
	}
	return strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
}

// Measure gathers the report; walk is where the search for writable folders starts ("/" on a node), volume the
// volume's root.
func Measure(walk, volume string) Report {
	r := Report{UID: os.Getuid(), GID: os.Getgid(), Capabilities: map[string]string{}, Calls: map[string]string{},
		Sysctls: map[string]string{}}
	var u unix.Utsname
	if unix.Uname(&u) == nil {
		r.Kernel = unix.ByteSliceToString(u.Release[:])
	}
	r.Groups, _ = os.Getgroups()
	for _, l := range strings.Split(read("/proc/self/status"), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Seccomp":
			r.Seccomp = v
		case "Seccomp_filters":
			r.SeccompFilters = v
		case "NoNewPrivs":
			r.NoNewPrivs = v
		case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb":
			r.Capabilities[k] = v
		}
	}
	r.SecurityLabel = read("/proc/self/attr/current")
	if v, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION); e != 0 {
		r.Landlock = unix.ErrnoName(e)
	} else {
		r.Landlock = strconv.Itoa(int(v)) //nolint:gosec // a small version number
	}
	r.UserNamespace = userNamespace()
	for name, nr := range map[string]uintptr{
		"io_uring_setup": unix.SYS_IO_URING_SETUP, "perf_event_open": unix.SYS_PERF_EVENT_OPEN, "bpf": unix.SYS_BPF,
		"keyctl": unix.SYS_KEYCTL, "userfaultfd": unix.SYS_USERFAULTFD, "setns": unix.SYS_SETNS, "kcmp": unix.SYS_KCMP,
		"open_tree": unix.SYS_OPEN_TREE, "clone3": unix.SYS_CLONE3,
	} {
		r1, _, e := unix.Syscall(nr, 0, 0, 0)
		if e == 0 {
			r.Calls[name] = "ok"
			if name == "userfaultfd" {
				_ = unix.Close(int(r1)) //nolint:gosec // a file descriptor
			}
		} else {
			r.Calls[name] = unix.ErrnoName(e)
		}
	}
	r.Cgroup = 1
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		r.Cgroup = 2
	}
	r.CgroupWritable = unix.Access("/sys/fs/cgroup", unix.W_OK) == nil
	r.PidsMax, r.MemoryMax, r.CPUMax = read("/sys/fs/cgroup/pids.max"), read("/sys/fs/cgroup/memory.max"), read("/sys/fs/cgroup/cpu.max")
	var lim unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NPROC, &lim) == nil {
		r.NProc = [2]uint64{lim.Cur, lim.Max}
	}
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &lim) == nil {
		r.NoFile = [2]uint64{lim.Cur, lim.Max}
	}
	for _, s := range sysctls {
		r.Sysctls[strings.ReplaceAll(s, "/", ".")] = read("/proc/sys/" + s)
	}
	r.Volume = Volume{Path: volume}
	if fi, err := os.Lstat(volume); err != nil {
		r.Volume.Err = errName(err)
	} else {
		r.Volume.Mode = fi.Mode().String()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			r.Volume.UID, r.Volume.GID = int(st.Uid), int(st.Gid)
		}
	}
	r.Writable = writable(walk)
	return r
}

// userNamespace tries to start a process in a new user namespace: the probe itself, which exits at once.
func userNamespace() string {
	self, err := os.Executable()
	if err != nil {
		return errName(err)
	}
	pid, err := syscall.ForkExec(self, []string{self, ExitArg}, &syscall.ProcAttr{Sys: &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER}})
	if err != nil {
		return errName(err)
	}
	var ws unix.WaitStatus
	_, _ = unix.Wait4(pid, &ws, 0, nil)
	return "ok"
}

// ExitArg makes the probe exit at once (the child of userNamespace).
const ExitArg = "--exit"

// writable tries to make a file in every folder under root, /proc and /sys aside.
func writable(root string) []string {
	ok := []string{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == "/proc" || p == "/sys" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			return nil
		}
		f := filepath.Join(p, ".arena-probe-"+strconv.Itoa(os.Getpid()))
		if fh, err := os.OpenFile(f, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			_ = fh.Close()
			_ = os.Remove(f)
			ok = append(ok, p)
		}
		return nil
	})
	return ok
}
