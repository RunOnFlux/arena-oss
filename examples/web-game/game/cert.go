package game

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The slot certificate. fleet mints one for every deployment: ECDSA P-256, self-signed, no host name, valid 13 days,
// so a browser accepts it pinned by its SHA-256 (serverCertificateHashes), which players get in their assignment. The
// agent writes it to the game's volume, and the game reads it from there; no contract call carries it:
//
//	/data/.arena/tls/cert.pem        the certificate, PEM
//	/data/.arena/tls/key.pem         its private key, PEM (mode 0600, owned by the game's user)
//	/data/.arena/tls/cert.next.pem   the next certificate, from day 10 of the current one until it is promoted
//	/data/.arena/tls/key.next.pem    its key
//
// The files may appear after the game starts, and change while it runs. The game reads the folder every CertPoll and
// loads a pair once both files match; until then it keeps the pair it has. Rotation: while cert.next.pem exists,
// assignments carry both hashes and clients accept either. The game serves cert.pem until cert.next.pem has existed
// for NextCertAfter (24 h, longer than the longest match, so every assignment still in use lists the next one), then
// the next pair; at once if cert.pem has expired. When the next pair is promoted, the agent rewrites cert.pem and
// removes the next files, and the game serves the new cert.pem: the same certificate.

// The files in Config.TLSDir.
const (
	certFile     = "cert.pem"
	keyFile      = "key.pem"
	nextCertFile = "cert.next.pem"
	nextKeyFile  = "key.next.pem"
)

const (
	nextCertAfter = 24 * time.Hour // Config.NextCertAfter
	certPoll      = time.Second    // Config.CertPoll
)

// certs serves the slot certificate to WebTransport's TLS and follows the folder.
type certs struct {
	dir   string
	after time.Duration
	log   *slog.Logger

	mu      sync.Mutex
	seen    string           // the files' sizes and times when last loaded
	failed  string           // the same, when loading them last failed
	current *tls.Certificate // cert.pem and key.pem
	next    *tls.Certificate // cert.next.pem and key.next.pem, or nil
	nextAt  time.Time        // when cert.next.pem was written
	served  string           // the SHA-256 of the certificate last served
}

func newCerts(dir string, after time.Duration, log *slog.Logger) *certs {
	return &certs{dir: dir, after: after, log: log}
}

// watch loads the files now and after every change, until ctx ends.
func (c *certs) watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		c.load()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// load reads the pairs if a file changed since the last load. A pair being rewritten (the certificate new, the key
// still old) does not load; the next poll tries again.
func (c *certs) load() {
	sig, nextAt := c.stat()
	c.mu.Lock()
	unchanged := sig == c.seen || sig == c.failed
	c.mu.Unlock()
	if unchanged {
		return
	}
	current, err := c.pair(certFile, keyFile)
	var next *tls.Certificate
	if err == nil {
		next, err = c.pair(nextCertFile, nextKeyFile)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failed = sig
		if errors.Is(err, fs.ErrNotExist) && c.current == nil {
			c.log.Info("no slot certificate yet: WebTransport waits for it", "dir", c.dir)
		} else {
			c.log.Warn("slot certificate not loaded; keeping the one served", "err", err)
		}
		return
	}
	c.seen, c.current, c.next, c.nextAt = sig, current, next, nextAt
	args := []any{"sha256", fingerprint(current), "expires", current.Leaf.NotAfter}
	if next != nil {
		args = append(args, "next", fingerprint(next), "nextServedFrom", nextAt.Add(c.after))
	}
	c.log.Info("slot certificate loaded", args...)
}

// stat describes the four files by size and modification time, and returns when cert.next.pem was written.
func (c *certs) stat() (string, time.Time) {
	var sig []string
	var nextAt time.Time
	for _, name := range []string{certFile, keyFile, nextCertFile, nextKeyFile} {
		fi, err := os.Stat(filepath.Join(c.dir, name))
		if err != nil {
			sig = append(sig, "-")
			continue
		}
		sig = append(sig, fmt.Sprintf("%d@%d", fi.Size(), fi.ModTime().UnixNano()))
		if name == nextCertFile {
			nextAt = fi.ModTime()
		}
	}
	return strings.Join(sig, ","), nextAt
}

// pair loads one certificate and its key; nil with no error when neither file exists (no next pair).
func (c *certs) pair(cert, key string) (*tls.Certificate, error) {
	p, err := tls.LoadX509KeyPair(filepath.Join(c.dir, cert), filepath.Join(c.dir, key))
	if err == nil {
		return &p, nil
	}
	if cert == nextCertFile && missing(filepath.Join(c.dir, cert)) && missing(filepath.Join(c.dir, key)) {
		return nil, nil
	}
	return nil, err
}

// get is tls.Config.GetCertificate: the certificate to serve now.
func (c *certs) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cert := c.current
	if c.next != nil && (cert == nil || time.Since(c.nextAt) >= c.after || time.Now().After(cert.Leaf.NotAfter)) {
		cert = c.next
	}
	if cert == nil {
		return nil, errors.New("no slot certificate yet in " + c.dir)
	}
	if f := fingerprint(cert); f != c.served {
		c.served = f
		c.log.Info("serving the slot certificate", "sha256", f)
	}
	return cert, nil
}

// fingerprint is the certificate's SHA-256 in hex, as assignments carry it.
func fingerprint(c *tls.Certificate) string {
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}

func missing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
