package comms

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMeasure (arena plan P2.4 voice T01) prints what the module takes of the agent's share: COMMS_MEASURE=1 runs
// matches of ten in two teams with two of each team talking all the time, one match and then five, 12 s each (COMMS_MEASURE=try: half a second). The
// players run in this process and the module in another, whose CPU and memory are read. With COMMS_CPU (0.1) and
// COMMS_IMAGE (any small image) the module runs in a container held to that share and 100 MB; build the test with
// CGO_ENABLED=0 then. COMMS_TALKERS (4) is how many of each match talk at once, half in each team, COMMS_FRAMES (1) how
// many 20 ms frames a packet holds, and COMMS_MATCHES the matches.
func TestMeasure(t *testing.T) {
	if os.Getenv("COMMS_MEASURE") == "" {
		t.Skip("COMMS_MEASURE=1 measures")
	}
	frames := 600
	if os.Getenv("COMMS_MEASURE") == "try" {
		frames = 25
	}
	num := func(name string, or int) int {
		if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
			return n
		}
		return or
	}
	talkers, perPacket := num("COMMS_TALKERS", 4), num("COMMS_FRAMES", 1)
	frames /= perPacket
	runs := []int{1, 5}
	if n := num("COMMS_MATCHES", 0); n > 0 {
		runs = []int{n}
	}
	for _, matches := range runs {
		args := []string{os.Args[0], "-test.run", "^TestMeasureServer$"}
		if q := os.Getenv("COMMS_CPU"); q != "" {
			args = append([]string{"docker", "run", "--rm", "-i", "--network", "host", "--cpus", q, "--memory", "100m", "--memory-swap", "100m",
				"-e", "COMMS_SERVER=1", "-e", "GOMAXPROCS=1", "-v", os.Args[0] + ":" + os.Args[0] + ":ro", os.Getenv("COMMS_IMAGE")}, args...)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = append(os.Environ(), "COMMS_SERVER=1", "GOMAXPROCS=1")
		cmd.Stderr = os.Stderr
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		rd := bufio.NewReader(out)
		ask := func(q string) string {
			_, _ = fmt.Fprintln(in, strings.ReplaceAll(q, "\n", "~"))
			for {
				l, err := rd.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if a, ok := strings.CutPrefix(l, "> "); ok {
					return strings.ReplaceAll(strings.TrimSuffix(a, "\n"), "~", "\n") // an SDP ends with a line break of its own
				}
			}
		}
		empty := ask("stat")
		var cs []*client
		for m := range matches {
			for i := range 10 {
				p := fmt.Sprintf("m%d-%d", m, i)
				cs = append(cs, joinBy(t, 4, func(offer string) (string, error) {
					return ask(fmt.Sprintf("join %d %s %d %s", m, p, i%2, offer)), nil
				}))
			}
		}
		joined := ask("stat")
		var wg sync.WaitGroup
		for i, c := range cs {
			if i%10 < talkers {
				wg.Go(func() { c.talkIn(byte(i%10+1), frames, perPacket) })
			}
		}
		wg.Wait()
		time.Sleep(200 * time.Millisecond)
		after := ask("stat")
		heard, want, delay := 0, 0, time.Duration(0)
		for i, c := range cs {
			for w := range talkers {
				if w%2 == i%10%2 && w != i%10 {
					want += frames
					heard += c.got(byte(w + 1))
				}
			}
			delay = max(delay, c.delay)
		}
		fmt.Printf("%d matches, %d players, %d of ten talk, %d ms a packet: empty %s | joined %s | after the talk %s | heard %.2f%% | worst delay %s\n",
			matches, len(cs), talkers, perPacket*20, empty, joined, after, 100*float64(heard)/float64(want), delay.Round(time.Millisecond))
		_ = in.Close()
		_ = cmd.Wait()
	}
}

// TestMeasureServer is the module's process of TestMeasure.
func TestMeasureServer(t *testing.T) {
	if os.Getenv("COMMS_SERVER") == "" {
		t.Skip("run by TestMeasure")
	}
	h, _ := rig(t)
	rooms := map[string]*Room{}
	in := bufio.NewReaderSize(os.Stdin, 1<<16)
	for {
		l, err := in.ReadString('\n')
		if err == io.EOF {
			return
		}
		f := strings.SplitN(strings.TrimSuffix(l, "\n"), " ", 5)
		if f[0] == "stat" {
			var ru syscall.Rusage
			_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			fmt.Printf("> cpu %d ms, peak %d MB, heap %d MB\n", (ru.Utime.Nano()+ru.Stime.Nano())/1e6, ru.Maxrss>>10, ms.HeapInuse>>20)
			continue
		}
		r := rooms[f[1]]
		if r == nil {
			r = h.Room(Limits{Players: 10, Voices: 4, Quiet: 300 * time.Millisecond}, Modes{Voice: Team})
			rooms[f[1]] = r
		}
		a, err := r.Join(f[2], f[3], strings.ReplaceAll(f[4], "~", "\n"), 0)
		if err != nil {
			a = "error " + err.Error()
		}
		fmt.Printf("> %s\n", strings.ReplaceAll(a, "\n", "~"))
	}
}
