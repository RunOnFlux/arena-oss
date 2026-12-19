package game

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
	"github.com/runonflux/arena-oss/examples/web-game/wire"
)

// The game's two transports and its certificate (arena plan P2.G T12): a Go client that pins the slot certificate's
// hash, as browsers do with serverCertificateHashes, plays over WebTransport and over WebSocket on the same port; the
// game follows the certificate files the agent writes without restarting.

// dialWT opens a WebTransport session to the game, accepting only the certificate whose SHA-256 is pin, and the
// stream the player speaks on.
func dialWT(t *testing.T, port int, pin string) (messages, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	tr := &webtransport.Transport{TLSClientConfig: mockwire.ClientTLS(pin, http3.NextProtoH3)}
	_, sess, err := tr.Dial(ctx, "https://127.0.0.1:"+strconv.Itoa(port)+Path, nil) //nolint:bodyclose // the body is the session
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	s, err := sess.OpenStreamSync(ctx)
	if err != nil {
		_ = sess.CloseWithError(0, "")
		_ = tr.Close()
		return nil, err
	}
	c := &wtClient{s: s, r: bufio.NewReader(s), closeFn: func() { _ = sess.CloseWithError(0, ""); _ = tr.Close() }}
	t.Cleanup(c.close)
	return c, nil
}

func mustDialWT(t *testing.T, port int, pin string) messages {
	t.Helper()
	c, err := dialWT(t, port, pin)
	if err != nil {
		t.Fatalf("WebTransport pinned to %.8s: %v", pin, err)
	}
	return c
}

type wtClient struct {
	s       *webtransport.Stream
	r       *bufio.Reader
	closeFn func()
}

func (c *wtClient) send(m wire.Message) error {
	_, err := c.s.Write(append(wire.Encode(m), '\n'))
	return err
}

func (c *wtClient) recv(within time.Duration) (wire.Message, error) {
	_ = c.s.SetReadDeadline(time.Now().Add(within))
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(line)
}

func (c *wtClient) close() { c.closeFn() }

// TestWebGameTransports: one player over WebTransport, pinning the slot certificate's hash, and one over WebSocket
// play one match on the same port: both are admitted, see both dots and their pongs, and are told the match ended. A
// client pinning another hash is not connected.
func TestWebGameTransports(t *testing.T) {
	w := start(t, mockagent.Config{}, func(c *Config) { c.IdleAfter = wait })
	pin := w.agent.CertSHA256()
	m := w.allocate(t, "m1", 2*time.Second, "wt", "ws")
	byWT := mustJoin(t, mustDialWT(t, w.port, pin), m, "wt")
	byWS := mustJoin(t, dialWS(t, w.port), m, "ws")
	for _, p := range []*peer{byWT, byWS} {
		if s := p.stateWith(2); s.Dots[0].ID != "ws" || s.Dots[1].ID != "wt" {
			t.Errorf("%s: field %+v", p.name, s.Dots)
		}
		p.send(wire.Message{Type: wire.Ping, T: 7})
		if r := p.expect(wire.Pong); r.T != 7 {
			t.Errorf("%s: pong %+v", p.name, r)
		}
	}
	w.waitFor(t, "joined by both transports", func(o mockagent.Observations) bool { return len(o.Joins) == 2 })

	_, _, otherPin, err := mockwire.SlotCert()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialWT(t, w.port, otherPin); err == nil {
		t.Error("a client pinning another certificate connected")
	}

	for _, p := range []*peer{byWT, byWS} {
		if r := p.expect(wire.Ended); r.Reason != "max_duration" {
			t.Errorf("%s: %+v, want ended", p.name, r)
		}
	}
}

// TestCertRotation: the game serves the certificate files the agent writes, without restarting: a pair that appears
// after the game started; cert.next.pem only once it has existed for NextCertAfter; the promoted pair after that.
func TestCertRotation(t *testing.T) {
	const after = 600 * time.Millisecond
	dir := t.TempDir() // empty: the agent has not written the certificate yet
	w := start(t, mockagent.Config{}, func(c *Config) { c.TLSDir, c.NextCertAfter, c.CertPoll = dir, after, 10*time.Millisecond })

	first := writePair(t, dir, certFile, keyFile)
	eventually(t, "the first certificate served", func() bool { return connects(t, w.port, first) })

	written := time.Now()
	next := writePair(t, dir, nextCertFile, nextKeyFile)
	if !connects(t, w.port, first) {
		t.Errorf("the current certificate is not served %s after cert.next.pem appeared", time.Since(written))
	}
	eventually(t, "the next certificate served", func() bool { return connects(t, w.port, next) })
	if took := time.Since(written); took < after {
		t.Errorf("the next certificate was served %s after it appeared, before NextCertAfter (%s)", took, after)
	}
	if connects(t, w.port, first) {
		t.Error("the old certificate is still served after the switch")
	}

	// Promotion: the agent rewrites cert.pem with the next pair and removes the next files.
	for _, f := range [][2]string{{nextCertFile, certFile}, {nextKeyFile, keyFile}} {
		if err := os.Rename(filepath.Join(dir, f[0]), filepath.Join(dir, f[1])); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * 10 * time.Millisecond)
	if !connects(t, w.port, next) {
		t.Error("the promoted certificate is not served")
	}
	if n := len(w.agent.Observed().Hellos); n != 1 {
		t.Errorf("%d hellos: the game restarted", n)
	}
}

// writePair writes a new slot certificate and key as the named files, and returns the certificate's SHA-256.
func writePair(t *testing.T, dir, cert, key string) string {
	t.Helper()
	c, k, sum, err := mockwire.SlotCert()
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{cert: c, key: k} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return sum
}

// connects reports whether a WebTransport client pinning pin connects.
func connects(t *testing.T, port int, pin string) bool {
	t.Helper()
	c, err := dialWT(t, port, pin)
	if err != nil {
		return false
	}
	c.close()
	return true
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for until := time.Now().Add(wait); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("%s: not within %s", what, wait)
}
