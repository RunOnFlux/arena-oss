package main

import (
	"crypto/x509"
	"os"
	"os/exec"
	"testing"
)

// TestBuiltInRoots (arena plan P1.3 D71): the agent's image has no CA certificates, so without NATS_CA_SHA256 the
// agent checks the server with Mozilla's roots built into the binary. Run in a child process, since Go reads the
// system's roots once, with every place it looks for them empty.
func TestBuiltInRoots(t *testing.T) {
	if os.Getenv("AGENT_ROOTS_CHILD") == "1" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil || len(pool.Subjects()) < 100 { //nolint:staticcheck // Subjects lists a pool made in Go
			t.Fatalf("no built-in roots: %v", err)
		}
		return
	}
	empty := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestBuiltInRoots$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "AGENT_ROOTS_CHILD=1", "SSL_CERT_FILE="+empty+"/none.pem", "SSL_CERT_DIR="+empty)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
