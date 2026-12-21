package gameapi

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// TestTenancyNotRoot (arena plan P2.8 D24, D37): an agent that is not root, as in arena-dev's simulated fleet,
// applies fleet's config and makes a runtime slot's volume for a tenancy that is its own user: what it cannot give to
// root stays its own, and the secrets are written.
func TestTenancyNotRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root the folders are root's: TestRuntimeImage covers it")
	}
	dir := t.TempDir()
	s, err := New(Config{SlotID: "s1", DataDir: dir, Ports: []Port{{23411, 7001}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// fleet's config first, with the build's user: a code build's is root.
	if err := s.Apply(&natsapi.SlotConfig{Version: "v"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Tenancy(os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteSecrets("secret", []byte("cert"), []byte("key")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".arena", "tls", "cert.pem")); err != nil || string(b) != "cert" {
		t.Fatalf("cert %q, %v", b, err)
	}
}
