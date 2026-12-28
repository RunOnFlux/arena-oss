//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Landlock (D11 (7)): where the kernel has it, the game may write only beneath Spec.Writable and to /dev's existing
// devices; it reads and executes the rest as the files' modes allow. Where the kernel lacks it, or Docker's filter
// refuses its calls, the game runs without it and the report says 0: the other parts hold either way.
//
// BASELINE: the rules follow Q1's measurement of which nodes have Landlock and Unity's needs (T24); /dev/shm is not
// writable under them.

// The access rights each Landlock ABI version adds (linux/landlock.h).
const (
	llV1 = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
	llV2 = llV1 | unix.LANDLOCK_ACCESS_FS_REFER
	llV3 = llV2 | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	llV5 = llV3 | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV

	llRead  = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	llDev   = llRead | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	llWrite = llV5
)

// handled is what a kernel of ABI version abi can confine.
func handled(abi int) uint64 {
	switch {
	case abi >= 5:
		return llV5
	case abi >= 3:
		return llV3
	case abi == 2:
		return llV2
	default:
		return llV1
	}
}

// rulesetAttr is struct landlock_ruleset_attr up to its scoped field; the kernel accepts a shorter or longer one
// whose extra bytes are zero.
type rulesetAttr struct {
	fs, net, scoped uint64
}

// netPortAttr is struct landlock_net_port_attr.
type netPortAttr struct {
	access, port uint64
}

// llNet is the first ABI version that confines TCP by port, and llRuleNetPort its kind of rule (LANDLOCK_RULE_NET_PORT).
const (
	llNet         = 4
	llRuleNetPort = 2
)

// landlock confines this thread, and the program it executes, and returns the ABI version in force (0: none), and whether
// it may bind no TCP port but tcpPorts. With no tcpPorts it may bind any.
func landlock(writable []string, tcpPorts []int) (int, bool, error) {
	v, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if e != 0 {
		if errors.Is(e, unix.ENOSYS) || errors.Is(e, unix.EOPNOTSUPP) || errors.Is(e, unix.EPERM) {
			return 0, false, nil // the kernel has none, it is turned off, or Docker's filter refuses it
		}
		return 0, false, fmt.Errorf("version: %w", e)
	}
	abi := int(v) //nolint:gosec // a small version number
	h := handled(abi)
	attr := rulesetAttr{fs: h}
	tcp := len(tcpPorts) > 0 && abi >= llNet
	if tcp {
		attr.net = unix.LANDLOCK_ACCESS_NET_BIND_TCP
	}
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if e != 0 {
		return abi, false, fmt.Errorf("create: %w", e)
	}
	defer func() { _ = unix.Close(int(fd)) }() //nolint:gosec // a file descriptor
	rules := map[string]uint64{"/": llRead, "/dev": llDev}
	for _, w := range writable {
		rules[w] = llWrite
	}
	for p, access := range rules {
		pfd, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return abi, false, fmt.Errorf("open %s: %w", p, err)
		}
		rule := unix.LandlockPathBeneathAttr{Allowed_access: access & h, Parent_fd: int32(pfd)} //nolint:gosec // a file descriptor
		_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
		_ = unix.Close(pfd)
		if e != 0 {
			return abi, false, fmt.Errorf("rule for %s: %w", p, e)
		}
	}
	for _, p := range tcpPorts {
		if !tcp {
			break
		}
		if p < 1 { // 0 would allow a port the kernel chooses
			return abi, false, fmt.Errorf("TCP port %d", p)
		}
		rule := netPortAttr{access: unix.LANDLOCK_ACCESS_NET_BIND_TCP, port: uint64(p)}
		if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, llRuleNetPort, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); e != 0 {
			return abi, false, fmt.Errorf("rule for TCP port %d: %w", p, e)
		}
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); e != 0 {
		return abi, false, fmt.Errorf("restrict: %w", e)
	}
	return abi, tcp, nil
}
