package slotcert_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/framework/slotcert"
)

// pair mints a certificate valid until notAfter, as fleet does, and returns its two files.
func pair(t *testing.T, notAfter time.Time) (cert, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<60))
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: "slot"}, NotBefore: notAfter.Add(-13 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
}

type folder struct {
	t   *testing.T
	dir string
	log *syncBuffer
}

func newFolder(t *testing.T) folder { return folder{t, t.TempDir(), &syncBuffer{}} }

func (f folder) write(name string, b []byte, at time.Time) {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		f.t.Fatal(err)
	}
}

func (f folder) remove(names ...string) {
	for _, n := range names {
		if err := os.Remove(filepath.Join(f.dir, n)); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f folder) open() *slotcert.Certs {
	c := slotcert.New(slotcert.Options{Dir: f.dir, Poll: 5 * time.Millisecond, ExpiredEvery: time.Hour, Log: slog.New(slog.NewTextHandler(f.log, nil))})
	ctx, cancel := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.Watch(ctx) }()
	f.t.Cleanup(func() { cancel(); <-done })
	return c
}

func served(t *testing.T, c *slotcert.Certs) string {
	t.Helper()
	cert, err := c.Get(nil)
	if errors.Is(err, slotcert.ErrNone) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never: " + what)
}

// TestSlotCert is the rule of the package comment, step by step.
func TestSlotCert(t *testing.T) {
	now := time.Now()
	good := now.Add(10 * 24 * time.Hour)

	t.Run("appears-late", func(t *testing.T) {
		f := newFolder(t)
		c := f.open()
		if served(t, c) != "" || len(c.Hashes()) != 0 {
			t.Fatal("a certificate from an empty folder")
		}
		time.Sleep(30 * time.Millisecond)
		if n := strings.Count(f.log.String(), "no slot certificate yet"); n != 1 {
			t.Errorf("said %d times that there is none", n)
		}
		cert, key := pair(t, good)
		f.write("cert.pem", cert, now)
		f.write("key.pem", key, now)
		eventually(t, "the certificate is served", func() bool { return served(t, c) == string(cert) })
	})

	t.Run("half-replaced", func(t *testing.T) {
		f := newFolder(t)
		a, aKey := pair(t, good)
		b, bKey := pair(t, good)
		f.write("cert.pem", a, now)
		f.write("key.pem", aKey, now)
		c := f.open()
		f.write("cert.pem", b, now.Add(time.Second)) // its key is still the first pair's
		eventually(t, "the mismatch is seen", func() bool { return strings.Contains(f.log.String(), "not loaded") })
		if served(t, c) != string(a) {
			t.Fatal("served a certificate with the other pair's key")
		}
		f.write("key.pem", bKey, now.Add(time.Second))
		eventually(t, "the new pair is served", func() bool { return served(t, c) == string(b) })
	})

	t.Run("rotation", func(t *testing.T) {
		f := newFolder(t)
		a, aKey := pair(t, good)
		b, bKey := pair(t, good)
		f.write("cert.pem", a, now)
		f.write("key.pem", aKey, now)
		f.write("cert.next.pem", b, now.Add(-23*time.Hour))
		f.write("key.next.pem", bKey, now.Add(-23*time.Hour))
		c := f.open()
		if served(t, c) != string(a) || len(c.Hashes()) != 2 {
			t.Fatal("the next certificate before its day, or not both hashes")
		}
		// A restart keeps the wait: it counts from the file's time.
		if served(t, f.open()) != string(a) {
			t.Fatal("a restart changed the certificate")
		}
		f.write("cert.next.pem", b, now.Add(-25*time.Hour))
		eventually(t, "the next certificate is served after its day", func() bool { return served(t, c) == string(b) })
		// Promoted: the same certificate goes on, alone.
		f.write("cert.pem", b, now.Add(2*time.Second))
		f.write("key.pem", bKey, now.Add(2*time.Second))
		f.remove("cert.next.pem", "key.next.pem")
		eventually(t, "one hash is left", func() bool { return len(c.Hashes()) == 1 })
		if served(t, c) != string(b) {
			t.Fatal("the promotion changed the certificate")
		}
	})

	t.Run("expired", func(t *testing.T) {
		f := newFolder(t)
		a, aKey := pair(t, now.Add(-time.Hour))
		f.write("cert.pem", a, now)
		f.write("key.pem", aKey, now)
		c := f.open()
		eventually(t, "the expiry is logged", func() bool { return strings.Contains(f.log.String(), "has expired") })
		time.Sleep(30 * time.Millisecond)
		if n := strings.Count(f.log.String(), "has expired"); n != 1 {
			t.Errorf("the expiry was logged %d times", n)
		}
		b, bKey := pair(t, good)
		f.write("cert.next.pem", b, now)
		f.write("key.next.pem", bKey, now)
		eventually(t, "the next is served at once", func() bool { return served(t, c) == string(b) })
	})
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
