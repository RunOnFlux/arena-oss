package proc

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test's own program plays the programs it starts, so the tests are the same on every system:
//
//	parent  starts a child and waits
//	child   listens on a port of its own, says which, and stays though asked to end
//	stubborn  ignores being asked to end
//	starter starts a parent through this package and stays, as arena dev does
const role = "ARENA_DEV_TEST_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(role) {
	case "":
		os.Exit(m.Run())
	case "parent":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), role+"=child")
		child.Stdout = os.Stdout
		_ = child.Run()
	case "child":
		signal.Ignore(stopSignals...)
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		fmt.Println(l.Addr())
		time.Sleep(time.Minute)
	case "stubborn":
		c := make(chan os.Signal, 1)
		signal.Notify(c, stopSignals...)
		fmt.Println("here")
		time.Sleep(time.Minute)
	case "starter":
		p, err := Start(Options{Path: os.Args[0], Env: append(os.Environ(), role+"=parent"), Line: func(s string) { fmt.Println(s) }})
		if err != nil {
			panic(err)
		}
		<-p.Done()
	}
	os.Exit(0)
}

type lineLog struct {
	mu    sync.Mutex
	lines []string
	first chan string
}

func (l *lineLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == 0 {
		l.first <- s
	}
	l.lines = append(l.lines, s)
}

func started(t *testing.T, as string) (*Proc, string) {
	t.Helper()
	l := &lineLog{first: make(chan string, 1)}
	p, err := Start(Options{Path: os.Args[0], Env: append(os.Environ(), role+"="+as), Line: l.add})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Stop(0) })
	select {
	case s := <-l.first:
		return p, s
	case <-time.After(20 * time.Second):
		t.Fatal("it said nothing")
	}
	return nil, ""
}

func answers(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Stopping a program stops what it started too, as with `go run` and npm.
func TestStopsChildren(t *testing.T) {
	p, addr := started(t, "parent")
	if !answers(addr) {
		t.Fatal("the child does not listen")
	}
	began := time.Now()
	p.Stop(time.Second)
	if took := time.Since(began); answers(addr) || took > 20*time.Second {
		t.Errorf("the child outlived its parent, or was waited for: %s", took)
	}
}

// A program that does not end when asked is killed after the grace, not before.
func TestKillsStubborn(t *testing.T) {
	const grace = 300 * time.Millisecond
	p, _ := started(t, "stubborn")
	began := time.Now()
	p.Stop(grace)
	if took := time.Since(began); took < grace || took > 10*grace {
		t.Errorf("it took %s", took)
	}
	if p.Err() == nil {
		t.Error("a killed program ended well")
	}
}

// arena dev killed outright, with no chance to stop anything, leaves nothing behind.
func TestNothingOutlives(t *testing.T) {
	starter := exec.Command(os.Args[0])
	starter.Env = append(os.Environ(), role+"=starter")
	out, err := starter.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := starter.Start(); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 64)
	n, _ := out.Read(b)
	addr := strings.TrimSpace(string(b[:n]))
	if !answers(addr) {
		t.Fatalf("the grandchild does not listen at %q", addr)
	}
	_ = starter.Process.Kill()
	_ = starter.Wait()
	for end := time.Now().Add(5 * time.Second); answers(addr); time.Sleep(lookEvery) {
		if time.Now().After(end) {
			t.Fatal("the program outlived the one that started it")
		}
	}
}

func TestShell(t *testing.T) {
	l := &lineLog{first: make(chan string, 1)}
	p, err := Start(Options{Shell: `echo "a b" && exit 3`, Env: os.Environ(), Line: l.add})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if err := p.Err(); err == nil || !strings.Contains(err.Error(), "3") || len(l.lines) != 1 || !strings.Contains(l.lines[0], "a b") {
		t.Errorf("%v %q", err, l.lines)
	}
}
