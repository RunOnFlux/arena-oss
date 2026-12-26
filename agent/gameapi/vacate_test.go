package gameapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVacate (arena plan P2.8 quick start T5b): nothing the agent kept of one game is there for the next.
func TestVacate(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{SlotID: "slot_x", DataDir: dir, StateDir: t.TempDir(), Ports: []Port{{Container: 7001, Public: 7001}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.WriteSecrets("old-secret", []byte("cert"), []byte("key")); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteNextTLS([]byte("next"), []byte("next")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDrain(true); err != nil {
		t.Fatal(err)
	}
	s.AddLog(time.Now(), "stdout", "info", "the old game's last line")
	s.mu.Lock()
	s.helloed, s.level, s.gameMatches, s.gameReady = true, 2, 5, true
	s.matches["mtc_1"] = &match{}
	s.mu.Unlock()
	if err := s.Vacate(); err == nil {
		t.Fatal("a slot with a match was vacated")
	}
	if _, err := os.Stat(filepath.Join(dir, ".arena", "secret")); err != nil {
		t.Fatalf("a refused Vacate removed the secret: %v", err)
	}
	s.mu.Lock()
	delete(s.matches, "mtc_1")
	s.mu.Unlock()
	if err := s.Vacate(); err != nil {
		t.Fatal(err)
	}
	es, err := os.ReadDir(filepath.Join(dir, ".arena"))
	if err != nil || len(es) != 1 || es[0].Name() != "drain" {
		t.Errorf(".arena/ holds %v %v, want the slot's drain flag alone", es, err)
	}
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	if len(s.logs.pending) != 0 {
		t.Errorf("unsent lines of the old game: %v", s.logs.pending)
	}
	if s.Helloed() || !s.Draining() || s.gameMatches != 0 || s.level != 0 || s.gameReady {
		t.Error("the slot remembers the old game's hello, or forgot its drain")
	}
}
