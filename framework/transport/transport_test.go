package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/framework/slotcert"
)

const wait = 10 * time.Second

// certs writes a slot certificate and loads it, as a server does; it answers its hash too.
func certs(t *testing.T) (*slotcert.Certs, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(13 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, b := range map[string]*pem.Block{"cert.pem": {Type: "CERTIFICATE", Bytes: der}, "key.pem": {Type: "PRIVATE KEY", Bytes: k}} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cs := slotcert.New(slotcert.Options{Dir: dir, Poll: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go cs.Watch(ctx)
	for end := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := cs.Get(nil); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the certificate was not loaded")
		}
	}
	sum := sha256.Sum256(der)
	return cs, hex.EncodeToString(sum[:])
}

func listen(t *testing.T, o Options) *Listener {
	t.Helper()
	l, err := Listen(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func target(l *Listener, typ Type, pins ...string) Target {
	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(l.Port()))
	switch typ {
	case WebTransport:
		return Target{Type: typ, URL: "https://" + addr + DefaultPath, Pins: pins}
	case WebSocket:
		return Target{Type: typ, URL: "ws://" + addr + DefaultPath}
	}
	return Target{Type: typ, Addr: addr, Pins: pins}
}

// pair connects a client and answers both ends; the client speaks first, as a join does.
func pair(t *testing.T, l *Listener, to Target, lim Limits) (client, server *Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	client, err := Dial(ctx, to, lim)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(client.Close)
	if err := client.Send([]byte("join")); err != nil {
		t.Fatal(err)
	}
	if server, err = l.Accept(ctx); err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(server.Close)
	if got := next(t, server); string(got.Data) != "join" {
		t.Fatalf("first message %q", got.Data)
	}
	return client, server
}

func next(t *testing.T, c *Conn) Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	m, err := c.Receive(ctx)
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return m
}

// ends waits for the connection's end and answers why.
func ends(t *testing.T, c *Conn) error {
	t.Helper()
	select {
	case <-c.Done():
		return context.Cause(c.ctx)
	case <-time.After(wait):
		t.Fatal("the connection did not end")
		return nil
	}
}

func TestTransport(t *testing.T) {
	t.Parallel()
	cs, pin := certs(t)
	for _, typ := range []Type{WebTransport, WebSocket, TCPTLS, UDP} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			l := listen(t, Options{Certs: cs, UDP: typ == UDP})
			client, server := pair(t, l, target(l, typ, strings.Repeat("0", 64), pin), Limits{})
			server.Admit()
			if server.Transport() != typ || client.Transport() != typ || server.RemoteAddr() == nil {
				t.Errorf("transports %s, %s; address %v", server.Transport(), client.Transport(), server.RemoteAddr())
			}
			if typ != UDP { // packets may be lost or reordered
				for i := range 50 {
					if err := server.Send(fmt.Appendf(nil, "m%d", i)); err != nil {
						t.Fatal(err)
					}
				}
				for i := range 50 {
					if got := next(t, client); string(got.Data) != fmt.Sprintf("m%d", i) || got.Unreliable {
						t.Fatalf("message %d: %q, unreliable %v", i, got.Data, got.Unreliable)
					}
				}
			}
			if err := client.SendUnreliable([]byte("state")); err != nil {
				t.Fatal(err)
			}
			if got := next(t, server); string(got.Data) != "state" || got.Unreliable != (typ == WebTransport || typ == UDP) {
				t.Errorf("unreliable message %q, %v", got.Data, got.Unreliable)
			}
			if err := server.SendUnreliable(make([]byte, DefaultMaxMessage+1)); !errors.Is(err, ErrTooLarge) {
				t.Errorf("a message too large: %v", err)
			}
			if typ == UDP {
				return // nothing tells a UDP peer of the end
			}
			// What was sent before Close arrives, and then the end.
			_ = server.Send([]byte("ended"))
			server.Close()
			if got := next(t, client); string(got.Data) != "ended" {
				t.Errorf("last message %q", got.Data)
			}
			_ = ends(t, client)
			if err := client.Send([]byte("late")); !errors.Is(err, ErrClosed) {
				t.Errorf("send after the end: %v", err)
			}
		})
	}
}

func TestTransportPinning(t *testing.T) {
	t.Parallel()
	cs, _ := certs(t)
	l := listen(t, Options{Certs: cs})
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for _, typ := range []Type{WebTransport, TCPTLS} {
		if _, err := Dial(ctx, target(l, typ, strings.Repeat("0", 64)), Limits{}); err == nil {
			t.Errorf("%s: another certificate was accepted", typ)
		}
		if _, err := Dial(ctx, target(l, typ), Limits{}); err == nil {
			t.Errorf("%s: connected without a hash", typ)
		}
	}
}

func TestTransportLimits(t *testing.T) {
	t.Parallel()
	t.Run("too-large", func(t *testing.T) {
		t.Parallel()
		cs, pin := certs(t)
		l := listen(t, Options{Certs: cs, Limits: Limits{MaxMessage: 100}})
		for _, typ := range []Type{WebTransport, WebSocket, TCPTLS} {
			client, server := pair(t, l, target(l, typ, pin), Limits{})
			_ = client.Send(make([]byte, 5000))
			if err := ends(t, server); !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s ended with %v", typ, err)
			}
		}
	})
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		l := listen(t, Options{Limits: Limits{Idle: 200 * time.Millisecond}})
		_, server := pair(t, l, target(l, WebSocket), Limits{})
		server.Admit()
		if err := ends(t, server); !errors.Is(err, ErrIdle) {
			t.Errorf("ended with %v", err)
		}
	})
	// A flood ends its own connection, before the game has read more than the limit, and no other.
	t.Run("flood", func(t *testing.T) {
		t.Parallel()
		cs, pin := certs(t)
		const perSecond, most = 20, 20 * heldBack
		l := listen(t, Options{Certs: cs, Limits: Limits{PerSecond: perSecond}})
		for _, typ := range []Type{WebTransport, WebSocket, TCPTLS} {
			for _, send := range []func(*Conn, []byte) error{(*Conn).Send, (*Conn).SendUnreliable} {
				honest, other := pair(t, l, target(l, WebSocket), Limits{})
				client, server := pair(t, l, target(l, typ, pin), Limits{})
				read := make(chan int, 1)
				start := time.Now()
				go func() {
					for n := 0; ; n++ {
						if _, err := server.Receive(context.Background()); err != nil {
							read <- n
							return
						}
					}
				}()
				for client.ctx.Err() == nil && time.Since(start) < wait {
					_ = send(client, []byte("x"))
					time.Sleep(100 * time.Microsecond) // else the client's own queue is full
				}
				if err := ends(t, server); !errors.Is(err, ErrFlood) {
					t.Errorf("%s ended with %v", typ, err)
				}
				if n := <-read; n > most+int(time.Since(start).Seconds()*perSecond) {
					t.Errorf("%s: the game read %d messages of the flood", typ, n)
				}
				_ = honest.Send([]byte("still here"))
				if got := next(t, other); string(got.Data) != "still here" {
					t.Errorf("%s: another player: %q", typ, got.Data)
				}
			}
		}
	})
	// Plain UDP drops what is too much and goes on; a listener's limit is on by default and can be turned off, and a
	// client has none.
	t.Run("flood-taken", func(t *testing.T) {
		t.Parallel()
		// wait is short only where messages are meant to be lost: on a WebSocket a wait that ends closes the connection.
		many := func(from, to *Conn, n int, wait time.Duration) (got int) {
			for range n {
				_ = from.Send([]byte("x"))
				ctx, cancel := context.WithTimeout(context.Background(), wait)
				if _, err := to.Receive(ctx); err == nil {
					got++
				}
				cancel()
				if got == 0 {
					break
				}
			}
			return got
		}
		l := listen(t, Options{UDP: true, Limits: Limits{PerSecond: 1}})
		client, server := pair(t, l, target(l, UDP), Limits{})
		if got := many(client, server, 15, 200*time.Millisecond); got < heldBack-1 || got > heldBack+4 || server.ctx.Err() != nil {
			t.Errorf("udp: %d of 15 packets came, and the connection's end is %v", got, server.ctx.Err())
		}
		l = listen(t, Options{Limits: Limits{PerSecond: -1}})
		client, server = pair(t, l, target(l, WebSocket), Limits{})
		const n = DefaultPerSecond*heldBack + 1000
		if got := many(client, server, n, 20*time.Second); got != n {
			t.Errorf("without a limit %d of %d messages came", got, n)
		}
		l = listen(t, Options{})
		client, server = pair(t, l, target(l, WebSocket), Limits{})
		if got := many(server, client, n, 20*time.Second); got != n {
			t.Errorf("a client got %d of its server's %d messages", got, n)
		}
		if server.l.PerSecond != DefaultPerSecond { // not by a flood: a slow machine can't send one
			t.Errorf("a player may send %d a second by default", server.l.PerSecond)
		}
	})
	t.Run("line", func(t *testing.T) {
		t.Parallel()
		cs, pin := certs(t)
		l := listen(t, Options{Certs: cs})
		client, _ := pair(t, l, target(l, TCPTLS, pin), Limits{})
		if err := client.Send([]byte("a\nb")); !errors.Is(err, ErrLine) {
			t.Errorf("a line break: %v", err)
		}
	})
	// A connection that never joins is dropped, and too many of them are refused while admitted players stay.
	t.Run("pending", func(t *testing.T) {
		t.Parallel()
		l := listen(t, Options{MaxPendingPerAddr: 2, JoinWithin: 1500 * time.Millisecond})
		player, admitted := pair(t, l, target(l, WebSocket), Limits{})
		admitted.Admit()
		_, first := pair(t, l, target(l, WebSocket), Limits{})
		_, second := pair(t, l, target(l, WebSocket), Limits{})
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if c, err := Dial(ctx, target(l, WebSocket), Limits{}); err == nil {
			c.Close()
			t.Error("a third pending connection was taken")
		}
		_ = ends(t, first)
		_ = ends(t, second)
		_ = player.Send([]byte("still here"))
		if got := next(t, admitted); string(got.Data) != "still here" {
			t.Errorf("the admitted player: %q", got.Data)
		}
		pair(t, l, target(l, WebSocket), Limits{}) // their places are free again
	})
}

// TestListenAll (arena plan P2.11 T05, D7): one listener on several ports, with one Accept and one allowance for
// strangers.
func TestListenAll(t *testing.T) {
	t.Parallel()
	cs, pin := certs(t)
	l, err := ListenAll(Options{Certs: cs, MaxPendingPerAddr: 3}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	ports := l.Ports()
	if len(ports) != 3 || ports[0] == ports[1] || ports[1] == ports[2] || l.Port() != ports[0] {
		t.Fatalf("ports %v, first %d", ports, l.Port())
	}
	on := func(port int, typ Type) Target {
		return target(&Listener{ports: []int{port}}, typ, pin)
	}
	for _, p := range ports {
		for _, typ := range []Type{WebTransport, WebSocket, TCPTLS} {
			_, server := pair(t, l, on(p, typ), Limits{})
			server.Admit()
		}
	}
	for _, p := range ports { // three strangers, one on each port, are all one address may have
		pair(t, l, on(p, WebSocket), Limits{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for _, p := range ports {
		if c, err := Dial(ctx, on(p, WebSocket), Limits{}); err == nil {
			c.Close()
			t.Errorf("port %d took a fourth stranger", p)
		}
	}

	if _, err := ListenAll(Options{}, 0, ports[1]); err == nil {
		t.Error("a port in use was served")
	}
	if _, err := ListenAll(Options{}); err == nil {
		t.Error("no port was served")
	}
}

// TestTransportLastWords: a peer's last message is still there to read after it hung up and Send is refused.
func TestTransportLastWords(t *testing.T) {
	t.Parallel()
	cs, pin := certs(t)
	l := listen(t, Options{Certs: cs})
	for _, typ := range []Type{WebTransport, WebSocket, TCPTLS} {
		client, server := pair(t, l, target(l, typ, pin), Limits{})
		_ = server.Send([]byte("state"))
		_ = server.Send([]byte("result"))
		server.Close()
		for end := time.Now().Add(wait); client.Send([]byte("move")) == nil; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: Send is never refused", typ)
			}
		}
		for _, want := range []string{"state", "result"} {
			if got := next(t, client); string(got.Data) != want {
				t.Errorf("%s: got %q, not %q", typ, got.Data, want)
			}
		}
	}
}

// stuck is a peer that accepts nothing until freed.
type stuck struct {
	udpCarrier
	free chan struct{}
	got  chan string
}

func (s *stuck) typ() Type { return WebSocket }
func (s *stuck) write(b []byte, _ time.Time) error {
	select {
	case <-s.free:
	case <-s.over:
		return ErrClosed
	}
	s.got <- string(b)
	return nil
}
func (s *stuck) datagram([]byte) bool { return false }

func newStuck() *stuck {
	s := &stuck{free: make(chan struct{}), got: make(chan string, 100)}
	s.over = make(chan struct{})
	s.stop = func() { close(s.over) }
	return s
}

func TestTransportSlowReader(t *testing.T) {
	t.Parallel()
	// Of the states only the newest waits.
	s := newStuck()
	c := newConn(s, Limits{Queue: 2})
	_ = c.Send([]byte("first"))
	for i := range 500 {
		if err := c.SendUnreliable(fmt.Appendf(nil, "s%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	close(s.free)
	var got []string
	for end := time.After(wait); len(got) == 0 || got[len(got)-1] != "s499"; {
		select {
		case m := <-s.got:
			got = append(got, m)
		case <-end:
			t.Fatalf("got %v", got)
		}
	}
	if len(got) > 3 {
		t.Errorf("old states were kept: %v", got)
	}
	c.Close()

	// Reliable messages can't be skipped: a peer that takes none is dropped.
	c = newConn(newStuck(), Limits{Queue: 2})
	var err error
	for range 10 {
		if err = c.Send([]byte("x")); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrSlow) || !errors.Is(ends(t, c), ErrSlow) {
		t.Errorf("a full queue: %v", err)
	}
}
