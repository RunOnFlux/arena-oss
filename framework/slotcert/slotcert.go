// Package slotcert serves a slot's TLS certificate from the files the agent writes, and follows its rotation (arena
// plan P2.5 T02; docs/transports.md). It knows no game protocol: give Certs.Get to a tls.Config.
//
// fleet mints one certificate for every deployment: ECDSA P-256, self-signed, no host name, valid 13 days, so a
// browser accepts it pinned by its SHA-256 (serverCertificateHashes), which players get in their assignment. The agent
// writes it to the game's volume; no contract call carries it:
//
//	/data/.arena/tls/cert.pem        the certificate, PEM
//	/data/.arena/tls/key.pem         its private key, PEM (mode 0600, owned by the game's user)
//	/data/.arena/tls/cert.next.pem   the next certificate, from day 10 of the current one until it is promoted
//	/data/.arena/tls/key.next.pem    its key
//
// The files may appear after the game starts, and change while it runs. A pair is loaded once both its files match;
// until then the one held is kept. While cert.next.pem exists, assignments carry both hashes and clients accept either:
// cert.pem is served until cert.next.pem has existed for Options.NextAfter, longer than the longest match, so every
// assignment still in use lists the next one; then the next pair, at once if cert.pem has expired. When the next pair is
// promoted the agent rewrites cert.pem and removes the next files: the same certificate goes on.
package slotcert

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

// Dir is where the agent writes the certificate in the game's container.
const Dir = "/data/.arena/tls"

// The defaults of Options.
const (
	DefaultNextAfter    = 24 * time.Hour
	DefaultPoll         = time.Second
	DefaultExpiredEvery = time.Minute
)

// ErrNone is Get's answer before the first certificate is there: serve WebSocket meanwhile, which needs none.
var ErrNone = errors.New("slotcert: no slot certificate yet")

// Options are what a studio may change; zero values take the defaults.
type Options struct {
	// Dir holds the four files (Dir).
	Dir string
	// NextAfter is how long cert.next.pem exists before it is served (24 h).
	NextAfter time.Duration
	// Poll is how often the folder is read (1 s).
	Poll time.Duration
	// ExpiredEvery is how often an expired certificate with no next one is logged (1 min).
	ExpiredEvery time.Duration
	Log          *slog.Logger
}

// Certs holds the slot's certificate pairs. Its methods are safe for concurrent use.
type Certs struct {
	o Options

	mu      sync.Mutex
	seen    string           // the files' sizes and times when last loaded
	failed  string           // the same, when loading them last failed
	current *tls.Certificate // cert.pem and key.pem
	next    *tls.Certificate // cert.next.pem and key.next.pem, or nil
	nextAt  time.Time        // when cert.next.pem was written
	served  string           // the SHA-256 of the certificate last served
	warned  time.Time        // when the expiry was last logged
}

// New reads the folder once and returns what it holds, which may be nothing yet; Watch follows it from then on.
func New(o Options) *Certs {
	if o.Dir == "" {
		o.Dir = Dir
	}
	if o.NextAfter == 0 {
		o.NextAfter = DefaultNextAfter
	}
	if o.Poll == 0 {
		o.Poll = DefaultPoll
	}
	if o.ExpiredEvery == 0 {
		o.ExpiredEvery = DefaultExpiredEvery
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	c := &Certs{o: o}
	c.load()
	return c
}

// The files in Options.Dir.
const (
	certFile     = "cert.pem"
	keyFile      = "key.pem"
	nextCertFile = "cert.next.pem"
	nextKeyFile  = "key.next.pem"
)

// Watch loads the files after every change, until ctx ends.
func (c *Certs) Watch(ctx context.Context) {
	t := time.NewTicker(c.o.Poll)
	defer t.Stop()
	for {
		c.load()
		c.warnExpired()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// load reads the pairs if a file changed since the last load. A pair being rewritten (the certificate new, the key
// still old) does not load; the next poll tries again.
func (c *Certs) load() {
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
			c.o.Log.Info("no slot certificate yet: WebTransport waits for it", "dir", c.o.Dir)
		} else {
			c.o.Log.Warn("slot certificate not loaded; keeping the one served", "err", err)
		}
		return
	}
	c.seen, c.current, c.next, c.nextAt = sig, current, next, nextAt
	args := []any{"sha256", Fingerprint(current), "expires", current.Leaf.NotAfter}
	if next != nil {
		args = append(args, "next", Fingerprint(next), "nextServedFrom", nextAt.Add(c.o.NextAfter))
	}
	c.o.Log.Info("slot certificate loaded", args...)
}

// stat describes the four files by size and modification time, and returns when cert.next.pem was written.
func (c *Certs) stat() (string, time.Time) {
	var sig []string
	var nextAt time.Time
	for _, name := range []string{certFile, keyFile, nextCertFile, nextKeyFile} {
		fi, err := os.Stat(filepath.Join(c.o.Dir, name))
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
func (c *Certs) pair(cert, key string) (*tls.Certificate, error) {
	p, err := tls.LoadX509KeyPair(filepath.Join(c.o.Dir, cert), filepath.Join(c.o.Dir, key))
	if err == nil {
		return &p, nil
	}
	if cert == nextCertFile && missing(filepath.Join(c.o.Dir, cert)) && missing(filepath.Join(c.o.Dir, key)) {
		return nil, nil
	}
	return nil, err
}

// Get is a tls.Config's GetCertificate: the certificate to serve now, or ErrNone.
func (c *Certs) Get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cert := c.choose()
	if cert == nil {
		return nil, ErrNone
	}
	if f := Fingerprint(cert); f != c.served {
		c.served = f
		c.o.Log.Info("serving the slot certificate", "sha256", f)
	}
	return cert, nil
}

// choose is the pair to serve now, nil before the first; under mu.
func (c *Certs) choose() *tls.Certificate {
	if c.next != nil && (c.current == nil || time.Since(c.nextAt) >= c.o.NextAfter || time.Now().After(c.current.Leaf.NotAfter)) {
		return c.next
	}
	return c.current
}

// Hashes are the SHA-256 of the certificates a client may meet, in hex: the current one, then the next while there is
// one. Empty before the first certificate.
func (c *Certs) Hashes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, x := range []*tls.Certificate{c.current, c.next} {
		if x != nil {
			out = append(out, Fingerprint(x))
		}
	}
	return out
}

// warnExpired logs a served certificate past its end: browsers refuse it, and nothing is minted here, since no
// assignment would list its hash. WebSocket goes on working.
func (c *Certs) warnExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()
	cert := c.choose()
	if cert == nil || time.Now().Before(cert.Leaf.NotAfter) || time.Since(c.warned) < c.o.ExpiredEvery {
		return
	}
	c.warned = time.Now()
	c.o.Log.Error("the slot certificate has expired and no next one came: only WebSocket players can connect", "expired", cert.Leaf.NotAfter)
}

// Fingerprint is the certificate's SHA-256 in hex, as assignments carry it.
func Fingerprint(c *tls.Certificate) string {
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}

func missing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
