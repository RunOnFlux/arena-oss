// Package proc runs a studio's programs for `arena dev`, on Linux, macOS and Windows (arena plan P2.5-arena-dev, D4, E5):
// each with everything it starts, so `go run` or npm can be stopped whole, and none of them outlives arena dev, even when
// arena dev is killed.
//
// On Linux and macOS a program and its children are a process group, and a small shell beside it kills the group when arena
// dev is gone. On Windows they are a job object, which Windows ends with its last handle, arena dev's. A child that starts a
// session or group of its own on Linux or macOS, as a daemon does, is not followed.
package proc

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Options say what to run.
type Options struct {
	// Path is a program, run as it is; Shell a command line for the system's shell. One of them.
	Path, Shell string
	Dir         string
	Env         []string
	// Line is told each line the program prints, on its output or its errors, one at a time.
	Line func(string)
}

// Proc is a program that was started.
type Proc struct {
	cmd    *exec.Cmd
	family family // the program and all it starts

	mu    sync.Mutex
	grace time.Duration // how long the program's children may take to end after it; 0 unless it is being stopped
	gone  bool          // family is closed: its numbers may be another program's by now
	done  chan struct{}
	err   error
}

const (
	maxLine   = 16 << 10
	lookEvery = 20 * time.Millisecond
)

// Start runs a program.
func Start(o Options) (*Proc, error) {
	p := &Proc{done: make(chan struct{})}
	if o.Shell != "" {
		p.cmd = shell(o.Shell)
	} else {
		p.cmd = exec.Command(o.Path) //nolint:gosec // the studio's own program
	}
	p.cmd.Dir, p.cmd.Env = o.Dir, o.Env
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p.cmd.Stdout, p.cmd.Stderr = w, w
	err = p.family.start(p.cmd)
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer func() { _ = r.Close() }()
		lines(r, o.Line)
	}()
	go func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		grace := p.grace
		p.mu.Unlock()
		for by := time.Now().Add(grace); grace > 0 && p.family.alive() && time.Now().Before(by); {
			time.Sleep(lookEvery)
		}
		p.family.kill()
		<-read // the last holder of the pipe is gone
		p.mu.Lock()
		p.gone = true
		p.family.close()
		p.mu.Unlock()
		p.err = err
		close(p.done)
	}()
	return p, nil
}

// lines passes on what r says, a line at a time; a very long line comes in parts.
func lines(r io.Reader, f func(string)) {
	b := bufio.NewReaderSize(r, maxLine)
	for {
		line, _, err := b.ReadLine()
		if err != nil {
			return
		}
		if f != nil {
			f(strings.TrimRight(string(line), "\r"))
		}
	}
}

// Done is closed once the program and all it started have ended, and what they printed was passed on.
func (p *Proc) Done() <-chan struct{} { return p.done }

// Err is how the program ended, after Done: nil for exit code 0.
func (p *Proc) Err() error { return p.err }

// Stop asks the program to end, as a slot does (SIGTERM; on Windows Ctrl+Break, which Go programs read as os.Interrupt),
// kills it and all it started when they have not ended within grace, and returns once they are gone.
func (p *Proc) Stop(grace time.Duration) {
	p.mu.Lock()
	p.grace = grace
	asked := !p.gone && p.family.ask() == nil
	p.mu.Unlock()
	if asked {
		select {
		case <-p.done:
			return
		case <-time.After(grace):
		}
	}
	p.mu.Lock()
	if !p.gone {
		p.family.kill()
	}
	p.mu.Unlock()
	<-p.done
}

// errStart is a program that could not be watched, and was not let run.
var errStart = errors.New("proc: the program could not be tied to arena dev")
