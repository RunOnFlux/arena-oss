//go:build linux

package sandbox

import (
	"sort"

	"golang.org/x/sys/unix"
)

// The system-call filter (arena plan P2.8 D11 (3), Q9: a refuse-list for every runtime). It is installed over
// Docker's own filter, never instead of it, so a call either refuses stays refused.
//
// BASELINE: this is the list D11 names, before Q1's measurements of what a container gets on Flux nodes. The
// final list follows T02's probe on staging's nodes (Q1) and Unity's measured needs (T24); a change here changes
// TestFilter and TestSandbox/calls-refused with it.

// Refused is one refused call: its name (for reports and tests), its number on x86_64, and the errno it answers.
type Refused struct {
	Name  string
	Nr    uint32
	Errno unix.Errno
	Why   string
}

// refused lists the calls studio code may never make, by D11's groups. Each answers EPERM, as Docker's own filter
// does, so code that probes for a feature sees it as not permitted.
var refused = func() []Refused {
	var out []Refused
	add := func(why string, calls map[string]uint32) {
		for name, nr := range calls {
			out = append(out, Refused{Name: name, Nr: nr, Errno: unix.EPERM, Why: why})
		}
	}
	add("tracing and reading other processes' memory", map[string]uint32{
		"ptrace": unix.SYS_PTRACE, "process_vm_readv": unix.SYS_PROCESS_VM_READV, "process_vm_writev": unix.SYS_PROCESS_VM_WRITEV,
		"pidfd_getfd": unix.SYS_PIDFD_GETFD, "process_madvise": unix.SYS_PROCESS_MADVISE, "kcmp": unix.SYS_KCMP,
	})
	add("mounting", map[string]uint32{
		"mount": unix.SYS_MOUNT, "umount2": unix.SYS_UMOUNT2, "pivot_root": unix.SYS_PIVOT_ROOT, "chroot": unix.SYS_CHROOT,
		"open_tree": unix.SYS_OPEN_TREE, "move_mount": unix.SYS_MOVE_MOUNT, "fsopen": unix.SYS_FSOPEN,
		"fsconfig": unix.SYS_FSCONFIG, "fsmount": unix.SYS_FSMOUNT, "fspick": unix.SYS_FSPICK, "mount_setattr": unix.SYS_MOUNT_SETATTR,
	})
	add("namespaces", map[string]uint32{"unshare": unix.SYS_UNSHARE, "setns": unix.SYS_SETNS})
	add("kernel keys", map[string]uint32{"add_key": unix.SYS_ADD_KEY, "request_key": unix.SYS_REQUEST_KEY, "keyctl": unix.SYS_KEYCTL})
	add("BPF", map[string]uint32{"bpf": unix.SYS_BPF})
	add("perf events", map[string]uint32{"perf_event_open": unix.SYS_PERF_EVENT_OPEN})
	add("io_uring", map[string]uint32{
		"io_uring_setup": unix.SYS_IO_URING_SETUP, "io_uring_enter": unix.SYS_IO_URING_ENTER, "io_uring_register": unix.SYS_IO_URING_REGISTER,
	})
	add("kernel modules", map[string]uint32{
		"init_module": unix.SYS_INIT_MODULE, "finit_module": unix.SYS_FINIT_MODULE, "delete_module": unix.SYS_DELETE_MODULE,
	})
	add("System V IPC", map[string]uint32{
		"msgget": unix.SYS_MSGGET, "msgsnd": unix.SYS_MSGSND, "msgrcv": unix.SYS_MSGRCV, "msgctl": unix.SYS_MSGCTL,
		"semget": unix.SYS_SEMGET, "semop": unix.SYS_SEMOP, "semtimedop": unix.SYS_SEMTIMEDOP, "semctl": unix.SYS_SEMCTL,
		"shmget": unix.SYS_SHMGET, "shmat": unix.SYS_SHMAT, "shmdt": unix.SYS_SHMDT, "shmctl": unix.SYS_SHMCTL,
	})
	add("POSIX message queues", map[string]uint32{
		"mq_open": unix.SYS_MQ_OPEN, "mq_unlink": unix.SYS_MQ_UNLINK, "mq_timedsend": unix.SYS_MQ_TIMEDSEND,
		"mq_timedreceive": unix.SYS_MQ_TIMEDRECEIVE, "mq_notify": unix.SYS_MQ_NOTIFY, "mq_getsetattr": unix.SYS_MQ_GETSETATTR,
	})
	// D27: the machine's own administration, which no game server needs and Docker's filter mostly refuses already.
	add("the machine's administration (D27)", map[string]uint32{
		"kexec_load": unix.SYS_KEXEC_LOAD, "kexec_file_load": unix.SYS_KEXEC_FILE_LOAD, "reboot": unix.SYS_REBOOT,
		"swapon": unix.SYS_SWAPON, "swapoff": unix.SYS_SWAPOFF, "acct": unix.SYS_ACCT, "iopl": unix.SYS_IOPL,
		"ioperm": unix.SYS_IOPERM, "quotactl": unix.SYS_QUOTACTL, "syslog": unix.SYS_SYSLOG,
		"open_by_handle_at": unix.SYS_OPEN_BY_HANDLE_AT, "name_to_handle_at": unix.SYS_NAME_TO_HANDLE_AT,
		"userfaultfd": unix.SYS_USERFAULTFD, "lookup_dcookie": unix.SYS_LOOKUP_DCOOKIE, "settimeofday": unix.SYS_SETTIMEOFDAY,
		"clock_settime": unix.SYS_CLOCK_SETTIME, "clock_adjtime": unix.SYS_CLOCK_ADJTIME, "sethostname": unix.SYS_SETHOSTNAME,
		"setdomainname": unix.SYS_SETDOMAINNAME, "vhangup": unix.SYS_VHANGUP, "uselib": unix.SYS_USELIB, "_sysctl": unix.SYS__SYSCTL,
		"nfsservctl": unix.SYS_NFSSERVCTL,
	})
	// clone3 passes its flags in memory a filter cannot read, so it answers ENOSYS and callers (Go, glibc) fall back
	// to clone, whose flags the filter checks; Docker's filter does the same.
	out = append(out, Refused{Name: "clone3", Nr: unix.SYS_CLONE3, Errno: unix.ENOSYS, Why: "namespaces (its flags cannot be read)"})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}()

// RefusedCalls lists the refused calls, for the launcher's report and the tests.
func RefusedCalls() []Refused { return append([]Refused(nil), refused...) }

// AllowedFamilies are the socket families studio code may open: Unix, IPv4 and IPv6 (D11 (3)). Any other answers
// EAFNOSUPPORT, as for a family the kernel lacks.
var AllowedFamilies = []uint32{unix.AF_UNIX, unix.AF_INET, unix.AF_INET6}

// cloneNamespaces are clone's flags that make a namespace; clone with any of them is refused. CLONE_NEWTIME shares
// its bit with clone's exit signal, and only clone3 and unshare take it, both refused.
const cloneNamespaces = unix.CLONE_NEWNS | unix.CLONE_NEWCGROUP | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC |
	unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNET

// The layout of struct seccomp_data (linux/seccomp.h), and the x32 bit of x86_64's call numbers.
const (
	offNr     = 0
	offArch   = 4
	offArg0   = 16 // the low 32 bits of args[0] on a little-endian machine
	offArg1   = 24
	offArg2   = 32
	x32Bit    = 0x40000000
	bpfLdAbsW = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	bpfJeqK   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	bpfJgeK   = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
	bpfJsetK  = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
	bpfRetK   = unix.BPF_RET | unix.BPF_K
	bpfAndK   = unix.BPF_ALU | unix.BPF_AND | unix.BPF_K
	sockType  = 0xf // the type in socket's second argument, beside its flags
)

func stmt(code uint16, k uint32) unix.SockFilter { return unix.SockFilter{Code: code, K: k} }
func jump(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
}
func retErrno(e unix.Errno) unix.SockFilter {
	return stmt(bpfRetK, unix.SECCOMP_RET_ERRNO|(uint32(e)&unix.SECCOMP_RET_DATA))
}

// inetTypes and inetProtocols are the IPv4 and IPv6 sockets a game may open whose TCP ports are confined (Spec.TCPPorts):
// TCP, UDP and ping. Landlock confines plain TCP alone, so a stream of any other protocol (Multipath TCP, SCTP, SMC) would
// be a way to listen past it. Go's net falls back to TCP when it is refused Multipath TCP.
var (
	inetTypes     = []uint32{unix.SOCK_STREAM, unix.SOCK_DGRAM}
	inetProtocols = []uint32{0, unix.IPPROTO_TCP, unix.IPPROTO_UDP, unix.IPPROTO_ICMP, unix.IPPROTO_ICMPV6}
)

// inetBlock allows a socket of inetTypes and inetProtocols, whatever its family, and refuses the rest.
func inetBlock() []unix.SockFilter {
	p := []unix.SockFilter{stmt(bpfLdAbsW, offArg1), stmt(bpfAndK, sockType)}
	for i, t := range inetTypes {
		p = append(p, jump(bpfJeqK, t, uint8(len(inetTypes)-i), 0)) //nolint:gosec // two
	}
	p = append(p, retErrno(unix.ESOCKTNOSUPPORT), stmt(bpfLdAbsW, offArg2))
	for _, n := range inetProtocols {
		p = append(p, jump(bpfJeqK, n, 0, 1), stmt(bpfRetK, unix.SECCOMP_RET_ALLOW))
	}
	return append(p, retErrno(unix.EPROTONOSUPPORT))
}

// Program is the filter as classic BPF for x86_64: another architecture is killed, x32 calls answer ENOSYS. With tcpOnly
// the only streams of IPv4 and IPv6 are TCP's (inetBlock).
func Program(tcpOnly bool) []unix.SockFilter {
	p := []unix.SockFilter{
		stmt(bpfLdAbsW, offArch),
		jump(bpfJeqK, unix.AUDIT_ARCH_X86_64, 1, 0),
		stmt(bpfRetK, unix.SECCOMP_RET_KILL_PROCESS),
		stmt(bpfLdAbsW, offNr),
		jump(bpfJgeK, x32Bit, 0, 1),
		retErrno(unix.ENOSYS),
	}
	for _, r := range refused {
		p = append(p, jump(bpfJeqK, r.Nr, 0, 1), retErrno(r.Errno))
	}
	// socket and socketpair: the family, in args[0].
	families := []unix.SockFilter{stmt(bpfLdAbsW, offArg0)}
	if tcpOnly { // Unix is allowed as it is; IPv4 and IPv6 go to the block after this one
		b := inetBlock()
		families = append(families, jump(bpfJeqK, unix.AF_UNIX, 0, 1), stmt(bpfRetK, unix.SECCOMP_RET_ALLOW),
			jump(bpfJeqK, unix.AF_INET, 1, 0), jump(bpfJeqK, unix.AF_INET6, 0, uint8(len(b)))) //nolint:gosec // a few instructions
		families = append(families, b...)
		families = append(families, retErrno(unix.EAFNOSUPPORT))
		return program(p, families)
	}
	for _, f := range AllowedFamilies {
		families = append(families, jump(bpfJeqK, f, 0, 1), stmt(bpfRetK, unix.SECCOMP_RET_ALLOW))
	}
	families = append(families, retErrno(unix.EAFNOSUPPORT))
	return program(p, families)
}

// program is p, then the socket block, then clone's.
func program(p, families []unix.SockFilter) []unix.SockFilter {
	// clone: the flags, in args[0].
	clone := []unix.SockFilter{
		stmt(bpfLdAbsW, offArg0),
		jump(bpfJsetK, cloneNamespaces, 0, 1),
		retErrno(unix.EPERM),
		stmt(bpfRetK, unix.SECCOMP_RET_ALLOW),
	}
	// After the three tests below: allow (1), then the socket block, then the clone block.
	p = append(p,
		jump(bpfJeqK, unix.SYS_SOCKET, 3, 0),
		jump(bpfJeqK, unix.SYS_SOCKETPAIR, 2, 0),
		jump(bpfJeqK, unix.SYS_CLONE, uint8(1+len(families)), 0), //nolint:gosec // a few instructions
		stmt(bpfRetK, unix.SECCOMP_RET_ALLOW),
	)
	p = append(p, families...)
	return append(p, clone...)
}
