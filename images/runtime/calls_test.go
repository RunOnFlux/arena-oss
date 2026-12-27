package runtime

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

// straceImage adds strace to the runtime image and starts the launcher under it, so every call of the game is seen from its
// first one, with what the sandbox answered. strace is outside the sandbox and traces it; the game itself may trace nothing.
// It keeps its libraries to itself in /trace: the game finds only the image's. Debian is the Dockerfile's own.
const straceImage = `FROM %s AS strace
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends strace=6.13+ds-1 >/dev/null \
 && mkdir -p /trace/out && cp -L $(ldd /usr/bin/strace | grep -o '/[^ ]*') /usr/bin/strace /usr/bin/cat /trace/
FROM %s
COPY --from=strace /trace /trace
ENTRYPOINT ["/trace/ld-linux-x86-64.so.2", "--library-path", "/trace", "/trace/strace", "-ff", "-qq", "-o", "/trace/out/t", "/launcher"]
`

var debianRe = regexp.MustCompile(`FROM (debian:\S+@sha256:[0-9a-f]{64}) AS`)

// calls is what a sample asked for and did not get.
type calls struct {
	// refused are the calls the sandbox's own list refused (sandbox.RefusedCalls and the socket families); others those
	// that Docker's filter, the missing capabilities or the kernel answered with EPERM or ENOSYS.
	refused, others map[string]int
	// loaded are the image's libraries it used; missing those it looked for and found nowhere.
	loaded, missing []string
	peakKB          int // the most memory its processes held, added up
}

// TestNativeCalls runs a server of each kind under the sandbox with strace beside it, and compares what it asked for in vain
// with what launcher/README.md's table says of it (arena plan P2.8 container lending T12, D26). A row that changes is a
// question: the sample's new version needs something, or the sandbox gives something it did not.
//
// Every sample must do its work without what it was refused; a call is let through only for one that cannot.
func TestNativeCalls(t *testing.T) {
	r := newRig(t)
	df, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := debianRe.FindSubmatch(df)
	if m == nil {
		t.Fatal("no pinned Debian in the Dockerfile")
	}
	traced := r.image(t, "traced", fmt.Sprintf(straceImage, m[1], r.runtimeImg))

	// The test's own test: a program that makes refused calls is seen making them.
	t.Run("hostile", func(t *testing.T) {
		r.image(t, "hostile", "FROM "+traced+"\nCOPY --chmod=0755 hostile "+codeDir+"/server\n")
		_, game := r.hostile(t, "calls")
		got := traceOf(t, game)
		for _, c := range sandbox.RefusedCalls() {
			if got.refused[c.Name] == 0 && c.Name != "lookup_dcookie" && c.Name != "nfsservctl" && c.Name != "_sysctl" && c.Name != "uselib" { // strace names them otherwise
				t.Errorf("%s was refused and is not in the list: %v", c.Name, got.refused)
			}
		}
		_, game = r.hostile(t, "sockets")
		if got := traceOf(t, game); got.refused["socket AF_NETLINK"] == 0 || got.refused["socket AF_PACKET"] == 0 {
			t.Errorf("refused sockets: %v", got.refused)
		}
	})

	for _, s := range []struct {
		name    string
		build   func(*testing.T) string
		level1  bool // it speaks the contract: it plays the conformance suite's matches while it is traced
		refused []string
		missing []string
	}{
		{name: "c", build: r.c, refused: []string{"clone3", "socket AF_NETLINK"}},
		{name: "c++", build: r.cpp, refused: []string{"clone3"}},
		{name: "dotnet", build: r.dotnet, level1: true, refused: []string{"clone3"}, missing: []string{"liblttng-ust-tracepoint.so.0", "liblttng-ust.so.0"}},
		{name: "godot", build: r.godot, refused: []string{"clone3", "socket AF_NETLINK"},
			missing: []string{"libdbus-1.so.3", "libfontconfig.so.1", "libudev.so.0", "libudev.so.1"}},
	} {
		t.Run(s.name, func(t *testing.T) {
			src := s.build(t)
			var got calls
			if s.level1 {
				r.passesLevel1(t, traced, r.bundle(t, bundle.RuntimeNative, src), func(game string) { got = traceOf(t, game) })
			} else {
				img := r.image(t, "sample-"+strings.Trim(s.name, "+")+randomName(), "FROM "+traced+"\nCOPY --chmod=0755 "+r.within(t, src)+" "+codeDir+"\n")
				out, game := r.play(t, img, program{Runtime: bundle.RuntimeNative, Entry: "server"})
				t.Logf("it answered %s", answer(out))
				if strings.Contains(answer(out), "false") || strings.Contains(answer(out), ":0") {
					t.Errorf("part of its work failed: %s", answer(out))
				}
				got = traceOf(t, game)
			}
			refused := slices.Sorted(maps.Keys(got.refused))
			t.Logf("refused by the sandbox: %v\nrefused by Docker or the kernel: %v\nlibraries of the image: %v\nlibraries missing: %v\nmemory: %d MB",
				got.refused, got.others, got.loaded, got.missing, got.peakKB>>10)
			if !slices.Equal(refused, s.refused) {
				t.Errorf("the sandbox refused %q, and the table says %q", refused, s.refused)
			}
			if !slices.Equal(got.missing, s.missing) {
				t.Errorf("it missed the libraries %q, and the table says %q", got.missing, s.missing)
			}
		})
	}
}

var (
	callRe   = regexp.MustCompile(`^(\w+)\((.*)\)\s+= (-?\w+|\?)(?: ([A-Z0-9]+) )?`)
	familyRe = regexp.MustCompile(`^AF_\w+|^0x\w+|^\d+`)
	soRe     = regexp.MustCompile(`^AT_FDCWD, "([^"]*\.so(?:\.[0-9.]+)?)"`)
)

// traceOf reads what strace wrote about the game in a running container: the calls made from the moment the launcher's
// second stage became the game's program, by it and by every thread and process it started.
func traceOf(t *testing.T, game string) calls {
	t.Helper()
	files := map[int][]string{}
	cmd := exec.Command("docker", "cp", game+":/trace/out/.", "-") //nolint:gosec // the test's own container
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(path.Ext(h.Name), "."))
		if err != nil {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[pid] = strings.Split(string(b), "\n")
	}
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	var ours []int
	started := map[int]int{} // the line of each of the game's traces from which it is the game
	begins := func(pid, line int) { ours, started[pid] = append(ours, pid), line }
	for pid, lines := range files {
		// A game's process is the launcher again, for its second stage, and then the game: from its second execve on. strace
		// cannot read the launcher's memory, so the line has no path.
		execs := 0
		for i, l := range lines {
			if strings.HasPrefix(l, "execve(") && strings.HasSuffix(l, " = 0") {
				if execs++; execs == 2 {
					begins(pid, i+1)
					break
				}
			}
		}
	}
	if len(ours) == 0 {
		t.Fatalf("the game was not traced: %d traces", len(files))
	}
	refusals := map[string]unix.Errno{}
	for _, c := range sandbox.RefusedCalls() {
		refusals[c.Name] = c.Errno
	}
	got := calls{refused: map[string]int{}, others: map[string]int{}}
	found, sought := map[string]bool{}, map[string]bool{} // libraries opened, true if the image's; and those not found in some folder
	for i := 0; i < len(ours); i++ {
		for _, l := range files[ours[i]][started[ours[i]]:] {
			m := callRe.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			name, args, ret, errno := m[1], m[2], m[3], m[4]
			switch pid, err := strconv.Atoi(ret); {
			case errno == "" && err == nil && slices.Contains([]string{"clone", "clone3", "fork", "vfork"}, name):
				if _, seen := started[pid]; !seen && files[pid] != nil {
					begins(pid, 0)
				}
			case refusals[name] != 0 && errno == unix.ErrnoName(refusals[name]),
				name == "clone" && errno == "EPERM":
				got.refused[name]++
			case (name == "socket" || name == "socketpair") && errno == "EAFNOSUPPORT":
				got.refused[name+" "+familyRe.FindString(args)]++
			case errno == "EPERM" || errno == "ENOSYS":
				got.others[name]++
			}
			if lib := soRe.FindStringSubmatch(args); name == "openat" && lib != nil {
				if base := path.Base(lib[1]); errno == "" {
					found[base] = found[base] || !strings.HasPrefix(lib[1], "/data/")
				} else {
					sought[base] = true
				}
			}
		}
	}
	for lib, inImage := range found {
		if inImage {
			got.loaded = append(got.loaded, lib)
		}
	}
	for lib := range sought {
		if _, ok := found[lib]; !ok {
			got.missing = append(got.missing, lib)
		}
	}
	slices.Sort(got.loaded)
	slices.Sort(got.missing)
	for _, pid := range ours {
		out, err := exec.Command("docker", "exec", game, "/trace/ld-linux-x86-64.so.2", "--library-path", "/trace", "/trace/cat", //nolint:gosec // the test's own container
			fmt.Sprintf("/proc/%d/status", pid)).Output()
		if err != nil || !strings.Contains(string(out), fmt.Sprintf("\nTgid:\t%d\n", pid)) { // a thread, or gone
			continue
		}
		_, rest, _ := strings.Cut(string(out), "\nVmHWM:")
		n, _ := strconv.Atoi(strings.Fields(rest + " 0")[0])
		got.peakKB += n
	}
	return got
}
