//go:build linux

package sandbox

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

// run interprets the filter as the kernel would for one call (the subset of classic BPF Program uses).
func run(t *testing.T, prog []unix.SockFilter, arch, nr uint32, args ...uint64) uint32 {
	t.Helper()
	data := make([]byte, 64)
	binary.LittleEndian.PutUint32(data[offNr:], nr)
	binary.LittleEndian.PutUint32(data[offArch:], arch)
	for i, a := range args {
		binary.LittleEndian.PutUint64(data[offArg0+8*i:], a)
	}
	var a uint32
	for pc := 0; pc < len(prog); pc++ {
		in := prog[pc]
		switch in.Code {
		case bpfLdAbsW:
			a = binary.LittleEndian.Uint32(data[in.K:])
		case bpfJeqK, bpfJgeK, bpfJsetK:
			var c bool
			switch in.Code {
			case bpfJeqK:
				c = a == in.K
			case bpfJgeK:
				c = a >= in.K
			default:
				c = a&in.K != 0
			}
			if c {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		case bpfAndK:
			a &= in.K
		case bpfRetK:
			return in.K
		default:
			t.Fatalf("instruction %d: code %#x", pc, in.Code)
		}
	}
	t.Fatal("the program ran off its end")
	return 0
}

func errnoRet(e unix.Errno) uint32 { return unix.SECCOMP_RET_ERRNO | uint32(e) }

// TestFilter proves every refusal of D11 (3) is in our filter itself, apart from Docker's filter and from the
// capabilities the game lacks (arena plan P2.8 TM12, TM14): the program is run here as the kernel runs it.
func TestFilter(t *testing.T) {
	prog := Program(false)
	if len(prog) > 4096 {
		t.Fatalf("%d instructions", len(prog))
	}
	const x86 = unix.AUDIT_ARCH_X86_64
	seen := map[string]bool{}
	for _, r := range RefusedCalls() {
		if seen[r.Name] {
			t.Errorf("%s twice", r.Name)
		}
		seen[r.Name] = true
		if got := run(t, prog, x86, r.Nr, 0); got != errnoRet(r.Errno) {
			t.Errorf("%s: %#x, want errno %v", r.Name, got, r.Errno)
		}
	}
	// Every group of D11 (3) is there.
	for _, name := range []string{"ptrace", "process_vm_readv", "mount", "unshare", "setns", "clone3", "keyctl", "bpf",
		"perf_event_open", "io_uring_setup", "init_module", "msgget", "semget", "shmget", "mq_open"} {
		if !seen[name] {
			t.Errorf("%s is not refused", name)
		}
	}
	for _, c := range []struct {
		name string
		nr   uint32
		arg0 uint64
		want uint32
	}{
		{"read", unix.SYS_READ, 0, unix.SECCOMP_RET_ALLOW},
		{"execve", unix.SYS_EXECVE, 0, unix.SECCOMP_RET_ALLOW},
		{"socket AF_INET", unix.SYS_SOCKET, unix.AF_INET, unix.SECCOMP_RET_ALLOW},
		{"socket AF_INET6", unix.SYS_SOCKET, unix.AF_INET6, unix.SECCOMP_RET_ALLOW},
		{"socket AF_UNIX", unix.SYS_SOCKET, unix.AF_UNIX, unix.SECCOMP_RET_ALLOW},
		{"socketpair AF_UNIX", unix.SYS_SOCKETPAIR, unix.AF_UNIX, unix.SECCOMP_RET_ALLOW},
		{"socket AF_NETLINK", unix.SYS_SOCKET, unix.AF_NETLINK, errnoRet(unix.EAFNOSUPPORT)},
		{"socket AF_PACKET", unix.SYS_SOCKET, unix.AF_PACKET, errnoRet(unix.EAFNOSUPPORT)},
		{"socket AF_VSOCK", unix.SYS_SOCKET, unix.AF_VSOCK, errnoRet(unix.EAFNOSUPPORT)},
		{"socketpair AF_NETLINK", unix.SYS_SOCKETPAIR, unix.AF_NETLINK, errnoRet(unix.EAFNOSUPPORT)},
		{"socket, family in the high half", unix.SYS_SOCKET, 1<<32 | unix.AF_NETLINK, errnoRet(unix.EAFNOSUPPORT)},
		{"clone a thread", unix.SYS_CLONE, unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_THREAD, unix.SECCOMP_RET_ALLOW},
		{"clone a process", unix.SYS_CLONE, uint64(unix.SIGCHLD), unix.SECCOMP_RET_ALLOW},
		{"clone CLONE_NEWUSER", unix.SYS_CLONE, unix.CLONE_NEWUSER | uint64(unix.SIGCHLD), errnoRet(unix.EPERM)},
		{"clone CLONE_NEWNET", unix.SYS_CLONE, unix.CLONE_NEWNET, errnoRet(unix.EPERM)},
		{"clone CLONE_NEWNS", unix.SYS_CLONE, unix.CLONE_NEWNS, errnoRet(unix.EPERM)},
		{"clone CLONE_NEWPID", unix.SYS_CLONE, unix.CLONE_NEWPID, errnoRet(unix.EPERM)},
		{"x32 read", unix.SYS_READ | x32Bit, 0, errnoRet(unix.ENOSYS)},
	} {
		if got := run(t, prog, x86, c.nr, c.arg0); got != c.want {
			t.Errorf("%s: %#x, want %#x", c.name, got, c.want)
		}
	}
	if got := run(t, prog, unix.AUDIT_ARCH_I386, unix.SYS_READ, 0); got != unix.SECCOMP_RET_KILL_PROCESS {
		t.Errorf("another architecture: %#x", got)
	}
}

// TestFilterTCPOnly (arena plan P2.8 container lending T36): a game kept to its TCP ports opens no other kind of stream,
// which Landlock would not confine; the rest of the filter is the same.
func TestFilterTCPOnly(t *testing.T) {
	const x86 = unix.AUDIT_ARCH_X86_64
	prog := Program(true)
	for _, r := range RefusedCalls() {
		if got := run(t, prog, x86, r.Nr, 0); got != errnoRet(r.Errno) {
			t.Errorf("%s: %#x, want errno %v", r.Name, got, r.Errno)
		}
	}
	noProto, noType := errnoRet(unix.EPROTONOSUPPORT), errnoRet(unix.ESOCKTNOSUPPORT)
	for _, c := range []struct {
		name                string
		family, kind, proto uint64
		want                uint32
	}{
		{"TCP", unix.AF_INET, unix.SOCK_STREAM | unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK, 0, unix.SECCOMP_RET_ALLOW},
		{"TCP6", unix.AF_INET6, unix.SOCK_STREAM, unix.IPPROTO_TCP, unix.SECCOMP_RET_ALLOW},
		{"UDP", unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_UDP, unix.SECCOMP_RET_ALLOW},
		{"ping", unix.AF_INET6, unix.SOCK_DGRAM, unix.IPPROTO_ICMPV6, unix.SECCOMP_RET_ALLOW},
		{"Multipath TCP", unix.AF_INET, unix.SOCK_STREAM | unix.SOCK_CLOEXEC, unix.IPPROTO_MPTCP, noProto},
		{"Multipath TCP6", unix.AF_INET6, unix.SOCK_STREAM, unix.IPPROTO_MPTCP, noProto},
		{"SCTP", unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_SCTP, noProto},
		{"SCTP by its type", unix.AF_INET, unix.SOCK_SEQPACKET, 0, noType},
		{"raw", unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_ICMP, noType},
		{"Unix", unix.AF_UNIX, unix.SOCK_SEQPACKET, 0, unix.SECCOMP_RET_ALLOW},
		{"netlink", unix.AF_NETLINK, unix.SOCK_DGRAM, 0, errnoRet(unix.EAFNOSUPPORT)},
	} {
		if got := run(t, prog, x86, unix.SYS_SOCKET, c.family, c.kind, c.proto); got != c.want {
			t.Errorf("%s: %#x, want %#x", c.name, got, c.want)
		}
	}
	if got := run(t, prog, x86, unix.SYS_CLONE, unix.CLONE_NEWUSER); got != errnoRet(unix.EPERM) {
		t.Errorf("clone with a user namespace: %#x", got)
	}
	if got := run(t, prog, x86, unix.SYS_CLONE, uint64(unix.SIGCHLD)); got != unix.SECCOMP_RET_ALLOW {
		t.Errorf("clone: %#x", got)
	}
}
