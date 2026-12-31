package transport

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// TestTransportCloseWhileConnecting: a server that stops while players are still on their way in over WebSocket ends their
// connections and stops. Close waited for itself, for ever, when the WebSocket server had such a connection.
func TestTransportCloseWhileConnecting(t *testing.T) {
	l, err := Listen(Options{MaxPendingPerAddr: 8})
	if err != nil {
		t.Fatal(err)
	}
	var on []net.Conn
	for range 4 {
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(l.Port())))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		// A whole request that is no WebSocket: its answer says that the WebSocket server has the connection, and keeps it.
		if _, err := io.WriteString(c, "GET /not-here HTTP/1.1\r\nHost: game\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err != nil {
			t.Fatalf("no answer: %v", err)
		}
		on = append(on, c)
	}
	closed := make(chan struct{})
	go func() { l.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return in 10 s")
	}
	for _, c := range on {
		if _, err := io.Copy(io.Discard, c); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() { //nolint:errorlint // what Read answers
				t.Error("a connection is still open after Close")
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total != 0 || len(l.pending) != 0 {
		t.Errorf("%d connections still counted, %v", l.total, l.pending)
	}
}
