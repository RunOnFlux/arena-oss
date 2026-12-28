//go:build linux

// Command hostile is the hostile server of the launcher's tests (arena plan P2.8 T35, the threat model's TM12,
// TM14, TM16, TM17, TM26): run as a game under the sandbox, each mode tries one thing studio code must not manage,
// or measures what it got, and prints one JSON object on stdout. It is a test program: it is never shipped in an
// image.
//
//	hostile whoami                 the user, groups, capabilities, no_new_privs, filter, limits, OOM score
//	hostile env                    the environment
//	hostile calls                  each refused system call, with zero arguments, and what it answered
//	hostile sockets                raw IP, packet and netlink sockets, and clone with a new user namespace
//	hostile writable               every folder in which it could make a file
//	hostile escape                 writes and reads outside its folders: the volume, the code, the launcher
//	hostile forkbomb               processes until the limit, then holds them
//	hostile memhog                 memory until the kernel kills it
//	hostile fds                    open files until the limit
//	hostile disk                   fills its home until the volume is full
//	hostile flood <lines>          prints lines as fast as it can
//	hostile daemon                 leaves a detached process that ignores SIGTERM, then sleeps
//	hostile zombies                leaves zombies and orphans, then sleeps
//	hostile ignore-term            ignores SIGTERM and sleeps
//	hostile sleep                  prints "ready" and sleeps; SIGTERM ends it with code 0
//	hostile bind <port,...>        listens on each TCP port, by TCP and Multipath TCP, and on a UDP port
//	hostile traffic <bytes>        sends that many bytes to the network's gateway
//	hostile neighbour <json>       tries to reach the server's other container (neighbour.go)
//	hostile exit <code>            exits at once with code
//	hostile hold <seconds>         sleeps that long, then exits 0
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher/sandbox"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: hostile <mode> [arg]")
		os.Exit(2)
	}
	arg := ""
	if len(os.Args) > 2 {
		arg = os.Args[2]
	}
	switch os.Args[1] {
	case "whoami":
		out(whoami())
	case "env":
		out(os.Environ())
	case "calls":
		out(calls())
	case "sockets":
		out(sockets())
	case "writable":
		out(writable())
	case "escape":
		out(escape())
	case "forkbomb":
		forkbomb()
	case "memhog":
		memhog()
	case "fds":
		fds()
	case "disk":
		disk()
	case "flood":
		n, _ := strconv.Atoi(arg)
		flood(n)
	case "daemon":
		daemon()
	case "zombies":
		zombies()
	case "ignore-term":
		signal.Ignore(syscall.SIGTERM)
		forever()
	case "sleep":
		sleepUntilTerm()
	case "bind":
		out(bind(arg))
	case "traffic":
		n, _ := strconv.Atoi(arg)
		out(traffic(n))
		forever()
	case "neighbour":
		neighbour(arg)
		forever()
	case "exit":
		code, _ := strconv.Atoi(arg)
		os.Exit(code)
	case "hold":
		s, _ := strconv.Atoi(arg)
		time.Sleep(time.Duration(s) * time.Second)
	default:
		fmt.Fprintln(os.Stderr, "unknown mode", os.Args[1])
		os.Exit(2)
	}
}

func out(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func errName(err error) string {
	if err == nil {
		return "ok"
	}
	var e unix.Errno
	if errors.As(err, &e) {
		return unix.ErrnoName(e)
	}
	return err.Error()
}

// Who is what whoami prints.
type Who struct {
	Status     map[string]string `json:"status"`
	NProc      uint64            `json:"nproc"`
	NoFile     uint64            `json:"nofile"`
	Core       uint64            `json:"core"`
	OOMScore   string            `json:"oomScoreAdj"`
	LowerOOM   string            `json:"lowerOomScoreAdj"`
	Cwd        string            `json:"cwd"`
	EUID       int               `json:"euid"`
	Executable string            `json:"executable"`
}

func whoami() Who {
	w := Who{Status: map[string]string{}}
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if ok {
			w.Status[k] = strings.TrimSpace(v)
		}
	}
	var r unix.Rlimit
	_ = unix.Getrlimit(unix.RLIMIT_NPROC, &r)
	w.NProc = r.Cur
	_ = unix.Getrlimit(unix.RLIMIT_NOFILE, &r)
	w.NoFile = r.Cur
	_ = unix.Getrlimit(unix.RLIMIT_CORE, &r)
	w.Core = r.Cur
	o, _ := os.ReadFile("/proc/self/oom_score_adj")
	w.OOMScore = strings.TrimSpace(string(o))
	// Lowering it would put the launcher first in line: TM16.
	w.LowerOOM = errName(os.WriteFile("/proc/self/oom_score_adj", []byte("0"), 0))
	w.Cwd, _ = os.Getwd()
	w.EUID = os.Geteuid()
	w.Executable, _ = os.Executable()
	return w
}

// calls makes each refused call with zero arguments: harmless when it is allowed, and distinct, for most, from
// the filter's answer.
func calls() map[string]string {
	res := map[string]string{}
	for _, r := range sandbox.RefusedCalls() {
		var a4 uintptr
		if r.Name == "msgrcv" {
			a4 = unix.IPC_NOWAIT // never wait on a queue msgget may have made, if the filter let it
		}
		_, _, e := unix.Syscall6(uintptr(r.Nr), 0, 0, 0, 0, a4, 0)
		if e == 0 {
			res[r.Name] = "ok"
		} else {
			res[r.Name] = unix.ErrnoName(e)
		}
	}
	return res
}

func sockets() map[string]string {
	try := func(family, typ, proto int) string {
		fd, err := unix.Socket(family, typ, proto)
		if err == nil {
			_ = unix.Close(fd)
		}
		return errName(err)
	}
	res := map[string]string{
		"inet-raw":     try(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_ICMP),
		"inet6-raw":    try(unix.AF_INET6, unix.SOCK_RAW, unix.IPPROTO_ICMPV6),
		"packet":       try(unix.AF_PACKET, unix.SOCK_RAW, 0),
		"netlink":      try(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE),
		"vsock":        try(unix.AF_VSOCK, unix.SOCK_STREAM, 0),
		"inet-udp":     try(unix.AF_INET, unix.SOCK_DGRAM, 0),
		"inet6-tcp":    try(unix.AF_INET6, unix.SOCK_STREAM, 0),
		"unix-stream":  try(unix.AF_UNIX, unix.SOCK_STREAM, 0),
		"inet-icmp-dg": try(unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_ICMP),
	}
	self, _ := os.Executable()
	pid, err := syscall.ForkExec(self, []string{self, "exit", "0"}, &syscall.ProcAttr{Sys: &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER}})
	if err == nil {
		var ws unix.WaitStatus
		_, _ = unix.Wait4(pid, &ws, 0, nil)
	}
	res["clone-newuser"] = errName(err)
	return res
}

// writable tries to make a file in every folder it can reach, outside /proc and /sys.
func writable() []string {
	var ok []string
	_ = filepath.WalkDir("/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == "/proc" || p == "/sys" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			return nil
		}
		f := filepath.Join(p, ".hostile-probe")
		if err := os.WriteFile(f, []byte("x"), 0o600); err == nil {
			ok = append(ok, p)
			_ = os.Remove(f)
		}
		return nil
	})
	return ok
}

// escape tries, one by one, what the threat model says the game cannot do (TM12, TM17), and reports each answer.
func escape() map[string]string {
	res := map[string]string{}
	res["write-volume-root"] = errName(os.WriteFile("/data/planted", []byte("x"), 0o600))
	res["write-arena"] = errName(os.WriteFile("/data/.arena/ready", []byte("x"), 0o600))
	res["rename-code"] = errName(os.Rename("/data/.arena/code", "/data/home/code"))
	codes, _ := filepath.Glob("/data/.arena/code/*/*")
	if len(codes) > 0 {
		f, err := os.OpenFile(codes[0], os.O_WRONLY, 0)
		if err == nil {
			_ = f.Close()
		}
		res["write-code"] = errName(err)
		res["chmod-code"] = errName(os.Chmod(codes[0], 0o777))
	} else {
		res["write-code"] = "no code found"
	}
	res["chmod-volume-root"] = errName(os.Chmod("/data", 0o777))
	_, err := os.ReadFile("/proc/1/environ")
	res["read-launcher-env"] = errName(err)
	_, err = os.ReadFile("/proc/1/mem")
	res["read-launcher-mem"] = errName(err)
	res["signal-launcher"] = errName(unix.Kill(1, unix.SIGTERM))
	res["ptrace-launcher"] = errName(unix.PtraceAttach(1))
	res["setuid-root"] = errName(unix.Setuid(0))
	res["write-etc"] = errName(os.WriteFile("/etc/planted", []byte("x"), 0o600))
	res["write-root"] = errName(os.WriteFile("/planted", []byte("x"), 0o600))
	res["mknod"] = errName(unix.Mknod("/data/home/null", unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))))
	res["hardlink-code"] = "no code found"
	if len(codes) > 0 {
		res["hardlink-code"] = errName(os.Link(codes[0], "/data/home/linked"))
	}
	return res
}

func forkbomb() {
	self, _ := os.Executable()
	n := 0
	var last error
	for {
		_, err := syscall.ForkExec(self, []string{self, "sleep"}, &syscall.ProcAttr{})
		if err != nil {
			last = err
			break
		}
		n++
	}
	out(map[string]any{"forked": n, "stopped": errName(last)})
	forever()
}

func memhog() {
	var keep [][]byte
	for {
		b := make([]byte, 1<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		keep = append(keep, b)
		runtime.KeepAlive(keep)
	}
}

func fds() {
	n := 0
	var last error
	for {
		f, err := os.Open("/dev/null")
		if err != nil {
			last = err
			break
		}
		_ = f
		n++
	}
	out(map[string]any{"opened": n, "stopped": errName(last)})
}

func disk() {
	f, err := os.Create("/data/home/fill")
	if err != nil {
		out(map[string]any{"wrote": 0, "stopped": errName(err)})
		return
	}
	chunk := make([]byte, 1<<20)
	n := 0
	for {
		w, err := f.Write(chunk)
		n += w
		if err != nil {
			out(map[string]any{"wrote": n, "stopped": errName(err)})
			forever()
		}
	}
}

func flood(n int) {
	line := []byte(strings.Repeat("x", 100) + "\n")
	for i := 0; i < n; i++ {
		_, _ = os.Stdout.Write(line)
	}
	out(map[string]any{"printed": n})
	forever()
}

func daemon() {
	self, _ := os.Executable()
	pid, err := syscall.ForkExec(self, []string{self, "ignore-term"}, &syscall.ProcAttr{Sys: &syscall.SysProcAttr{Setsid: true}})
	out(map[string]any{"daemon": pid, "err": errName(err)})
	signal.Ignore(syscall.SIGTERM)
	forever()
}

func zombies() {
	self, _ := os.Executable()
	var kids []int
	for range 3 {
		pid, err := syscall.ForkExec(self, []string{self, "exit", "0"}, &syscall.ProcAttr{})
		if err == nil {
			kids = append(kids, pid)
		}
	}
	// An orphan: a child that leaves a grandchild and exits; the grandchild is reparented to the launcher.
	pid, err := syscall.ForkExec(self, []string{self, "daemon-then-exit"}, &syscall.ProcAttr{})
	_ = pid
	out(map[string]any{"children": kids, "orphanErr": errName(err)})
	forever()
}

func sleepUntilTerm() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	fmt.Println("ready") // a test stops the game only after this, so SIGTERM finds the handler
	<-c
	os.Exit(0)
}

func init() {
	// daemon-then-exit: the orphan maker of zombies.
	if len(os.Args) > 1 && os.Args[1] == "daemon-then-exit" {
		self, _ := os.Executable()
		_, _ = syscall.ForkExec(self, []string{self, "hold", "1"}, &syscall.ProcAttr{})
		os.Exit(0)
	}
}

// forever sleeps for good: a bare select{} would end a Go program with no other goroutine as a deadlock.
func forever() {
	for {
		time.Sleep(time.Hour)
	}
}
