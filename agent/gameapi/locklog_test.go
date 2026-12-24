package gameapi

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// slotLog is the log of the tests' slots. As the agent's own (tee, agent/extras.go) it gives each record to the slot's
// log, which takes s.mu: a record logged with s.mu held would stop the agent for good, and here fails the test.
type slotLog struct {
	t    *testing.T
	slot atomic.Pointer[Slot] // set once New has returned
}

func (l *slotLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *slotLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *slotLog) WithGroup(string) slog.Handler            { return l }

func (l *slotLog) Handle(_ context.Context, r slog.Record) error {
	s := l.slot.Load()
	if s == nil {
		return nil
	}
	done := make(chan struct{})
	go func() { s.AddLog(r.Time, SourceAgent, "info", r.Message); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		l.t.Errorf("logged with s.mu held, which stops the agent: %q", r.Message)
	}
	return nil
}

// TestLogsWithoutTheLock: what the slot logs of a match refused for its ports, of a match.json that cannot be written
// and of a game that says no hello does not stop it (each did, up to agent 0.11.0).
func TestLogsWithoutTheLock(t *testing.T) {
	t.Run("refused-port", func(t *testing.T) {
		r := newRig(t, true)
		r.game(1, mockgame.Misbehaviour{})
		r.until("ready", func(*natsapi.Game) bool { return r.s.takesMatches() })
		m := r.match("m1", 30)
		m.Port = 1
		if _, reason := r.s.Allocate(m); reason != BadRequest {
			t.Errorf("reason %q", reason)
		}
		if _, reason := r.s.Allocate(r.match("m2", 30)); reason != "" {
			t.Errorf("the next match: %q", reason)
		}
	})
	t.Run("match-file", func(t *testing.T) {
		r := newRig(t, true)
		r.game(1, mockgame.Misbehaviour{})
		r.until("ready", func(*natsapi.Game) bool { return r.s.takesMatches() })
		file := filepath.Join(r.dir, ".arena", matchFile)
		if err := os.MkdirAll(filepath.Join(file, "in-the-way"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, reason := r.s.Allocate(r.match("m1", 30)); reason != NotReady {
			t.Errorf("reason %q", reason)
		}
		if err := os.RemoveAll(file); err != nil {
			t.Fatal(err)
		}
		if _, reason := r.s.Allocate(r.match("m2", 30)); reason != "" {
			t.Errorf("the next match: %q", reason)
		}
	})
	t.Run("no-hello", func(t *testing.T) {
		r := newRig(t, true)
		r.until("level 0", func(*natsapi.Game) bool { return r.s.isLevel0() })
	})
}

func (s *Slot) takesMatches() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gameReady
}

func (s *Slot) isLevel0() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.level0
}
