package gameapi

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// TestLogsByTenant (arena plan P2.8 container lending T34): a batch names the game its lines are of, what is on its way when a
// game leaves is dropped, and the next game's files are read from their start.
func TestLogsByTenant(t *testing.T) {
	var mu sync.Mutex
	var got []*natsapi.LogBatch
	dir := t.TempDir()
	s, err := New(Config{SlotID: "s1", DataDir: dir, StateDir: t.TempDir(), Ports: []Port{{Container: 7001, Public: 7001}},
		LogDir: "logs", DumpDir: "crash", LogFlush: time.Hour, Logs: func(b *natsapi.LogBatch) { mu.Lock(); got = append(got, b); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	write := func(text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "logs", "game.log"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// flush is one round of the logs goroutine.
	flush := func() { t.Helper(); s.logs.round() }

	flush() // what is in the volume when the agent starts was sent before
	s.AddLog(time.Now(), "agent", "info", "before anybody")
	flush()
	s.WorksFor("red")
	write("red file\nred half a li")
	flush()
	mark := s.LogMark()
	s.AddLog(time.Now(), "agent", "info", "red unsent")
	write("red file\nred half a line, longer than what comes\n")
	if err := s.Vacate(); err != nil {
		t.Fatal(err)
	}
	s.AddLogSince(mark, time.Now(), "stdout", "info", "red late, between")
	s.AddLog(time.Now(), "agent", "info", "between two games")
	if err := os.RemoveAll(filepath.Join(dir, "logs")); err != nil {
		t.Fatal(err)
	}
	flush()
	s.WorksFor("green")
	s.AddLogSince(mark, time.Now(), "stdout", "info", "red late, after")
	if _, ok := s.LogMarkOf("red"); ok {
		t.Error("red's lines are still taken")
	}
	write("green file\n")
	flush()
	s.AddOwnLog(time.Now(), "info", "the agent's own")
	flush()

	of := map[string]string{}
	for _, b := range got {
		for _, l := range b.GetLines() {
			of[l.GetText()] = b.GetTenancy()
			if known := l.GetText() != "before anybody"; b.GetTenancyKnown() != known && known {
				t.Errorf("%q: tenancy known %v", l.GetText(), b.GetTenancyKnown())
			}
		}
	}
	want := map[string]string{"red file": "red", "between two games": "", "green file": "green", "the agent's own": ""}
	for text, tenant := range want {
		if v, ok := of[text]; !ok || v != tenant {
			t.Errorf("%q was sent for %q (%v), want %q", text, v, ok, tenant)
		}
	}
	for text, tenant := range of {
		if strings.HasPrefix(text, "red") && tenant != "red" || text == "red unsent" || strings.HasPrefix(text, "red late") {
			t.Errorf("%q was sent for %q", text, tenant)
		}
	}
}
