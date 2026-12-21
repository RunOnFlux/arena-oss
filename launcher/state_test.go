package launcher

import (
	"slices"
	"strings"
	"testing"
	"time"

	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

func validState() Desired {
	return Desired{Generation: 1, Action: ActionRun, UID: 210001, GID: 210001,
		Version: strings.Repeat("ab", 32), Runtime: "go", Entry: "server", Args: []string{"--x"}, Env: []string{"A=1"},
		Ports: []int{7001}, AgentURL: "http://fluxagent_g:7070", AppName: "g_1", GoMemLimit: "100MiB", GoMaxProcs: 1,
		Settings: Settings{UserFirst: 210000, UserLast: 219999, StopGrace: time.Second, BackoffFirst: time.Millisecond,
			BackoffMax: time.Second, CrashLoopCount: 5, CrashLoopWindow: time.Minute, Limits: Limits{Processes: 256, OpenFiles: 1024},
			KillEvery: time.Millisecond, LogLineBytes: 100, LogQueueLines: 10}}
}

// TestDesiredValidate is TM26 by example: each rule of a desired state refuses alone.
func TestDesiredValidate(t *testing.T) {
	if d := validState(); d.Validate() != nil {
		t.Fatal(d.Validate())
	}
	for name, change := range map[string]func(*Desired){
		"generation 0":        func(d *Desired) { d.Generation = 0 },
		"action":              func(d *Desired) { d.Action = "exec" },
		"root":                func(d *Desired) { d.UID = 0 },
		"uid out of range":    func(d *Desired) { d.UID = 1000 },
		"gid out of range":    func(d *Desired) { d.GID = 220000 },
		"version":             func(d *Desired) { d.Version = "../../etc" },
		"runtime":             func(d *Desired) { d.Runtime = "python" },
		"entry ..":            func(d *Desired) { d.Entry = "../../../bin/sh" },
		"entry absolute":      func(d *Desired) { d.Entry = "/bin/sh" },
		"arg control":         func(d *Desired) { d.Args = []string{"a\x00b"} },
		"env reserved LD_":    func(d *Desired) { d.Env = []string{"LD_PRELOAD=/x.so"} },
		"env reserved ARENA_": func(d *Desired) { d.Env = []string{"ARENA_PORTS=1"} },
		"env launcher's PATH": func(d *Desired) { d.Env = []string{"PATH=/data/home"} },
		"env twice":           func(d *Desired) { d.Env = []string{"A=1", "A=2"} },
		"env name":            func(d *Desired) { d.Env = []string{"A B=1"} },
		"env no =":            func(d *Desired) { d.Env = []string{"A"} },
		"env NUL":             func(d *Desired) { d.Env = []string{"A=\x00"} },
		"no port":             func(d *Desired) { d.Ports = nil },
		"port 0":              func(d *Desired) { d.Ports = []int{0} },
		"agent URL":           func(d *Desired) { d.AgentURL = "file:///etc/passwd" },
		"app name":            func(d *Desired) { d.AppName = "a/b" },
		"GOMEMLIMIT":          func(d *Desired) { d.GoMemLimit = "lots" },
		"settings":            func(d *Desired) { d.Settings.StopGrace = 0 },
		"user range":          func(d *Desired) { d.Settings.UserFirst = 0 },
		"process limit":       func(d *Desired) { d.Settings.Limits.Processes = 0 },
	} {
		d := validState()
		change(&d)
		if d.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	stop := Desired{Generation: 2, Action: ActionStop, Settings: validState().Settings}
	if err := stop.Validate(); err != nil {
		t.Errorf("stop: %v", err)
	}
}

// FuzzDesiredState (arena plan P2.8 TM26, T35): whatever the desired state holds, Validate does not panic, and
// what it accepts keeps every rule the launcher relies on, checked here independently.
func FuzzDesiredState(f *testing.F) {
	d := validState()
	f.Add(uint64(1), "run", 210001, 210001, d.Version, "go", "server", "--x", "A=1", 7001, "http://a", "g", "100MiB")
	f.Add(uint64(1), "run", 0, 0, "x", "ts", "../x", "\x00", "LD_PRELOAD=x", 0, "file://", "a/b", "1")
	f.Add(uint64(9), "stop", 1, 1, "", "", "", "", "", 0, "", "", "")
	f.Fuzz(func(t *testing.T, gen uint64, action string, uid, gid int, version, runtime, entry, arg, env string, port int, url, app, mem string) {
		d := validState()
		d.Generation, d.Action, d.UID, d.GID, d.Version, d.Runtime, d.Entry = gen, Action(action), uid, gid, version, runtime, entry
		d.Args, d.Env, d.Ports, d.AgentURL, d.AppName, d.GoMemLimit = []string{arg}, strings.Split(env, "\n"), []int{port}, url, app, mem
		if d.Validate() != nil || d.Action == ActionStop {
			return
		}
		s := d.Settings
		if d.UID < s.UserFirst || d.UID > s.UserLast || d.GID < s.UserFirst || d.GID > s.UserLast || d.UID == 0 {
			t.Fatalf("user %d/%d accepted", d.UID, d.GID)
		}
		if strings.HasPrefix(d.Entry, "/") || slices.Contains(strings.Split(d.Entry, "/"), "..") || strings.ContainsAny(d.Version, "/.") {
			t.Fatalf("entry %q, version %q accepted", d.Entry, d.Version)
		}
		for _, kv := range d.Env {
			k, _, ok := strings.Cut(kv, "=")
			if !ok || slices.Contains(launcherapi.LauncherSet, k) || strings.ContainsRune(kv, 0) {
				t.Fatalf("variable %q accepted", kv)
			}
			for _, p := range ReservedPrefixes {
				if strings.HasPrefix(k, p) {
					t.Fatalf("variable %q accepted", kv)
				}
			}
		}
		if strings.ContainsAny(arg, "\x00\n") {
			t.Fatalf("arg %q accepted", arg)
		}
	})
}
