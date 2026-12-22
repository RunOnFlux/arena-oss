package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// ErrPin is a server whose certificate is none of those pinned.
var ErrPin = errors.New("transport: the server's certificate is not the match's")

// Target is one way to reach a server, as an assignment lists it.
type Target struct {
	Type Type
	// URL is for WebTransport and WebSocket; Addr ("host:port") for tcp-tls and UDP.
	URL, Addr string
	// Pins are the SHA-256 of the certificates accepted, in hex: the current one, and the next around a rotation.
	Pins []string
}

// Dial connects to a server; ctx bounds the connecting only.
func Dial(ctx context.Context, t Target, l Limits) (*Conn, error) {
	l.defaults()
	if (t.Type == WebTransport || t.Type == TCPTLS) && len(t.Pins) == 0 {
		return nil, errors.New("transport: no certificate hash to pin")
	}
	switch t.Type {
	case WebTransport:
		d := &webtransport.Transport{TLSClientConfig: pinned(t.Pins, http3.NextProtoH3)}
		_, sess, err := d.Dial(ctx, t.URL, nil) //nolint:bodyclose // the body is the session
		if err != nil {
			_ = d.Close()
			return nil, err
		}
		s, err := sess.OpenStreamSync(ctx)
		if err != nil {
			_ = sess.CloseWithError(0, "")
			_ = d.Close()
			return nil, err
		}
		return newConn(newWTCarrier(sess, s, l, func() { _ = d.Close() }), l), nil
	case WebSocket:
		c, _, err := websocket.Dial(ctx, t.URL, nil) //nolint:bodyclose // the library closes it
		if err != nil {
			return nil, err
		}
		return newConn(newWSCarrier(c, nil, l.MaxMessage), l), nil
	case TCPTLS:
		c, err := (&tls.Dialer{Config: pinned(t.Pins)}).DialContext(ctx, "tcp", t.Addr)
		if err != nil {
			return nil, err
		}
		return newConn(newTLSCarrier(c.(*tls.Conn), l.MaxMessage), l), nil
	case UDP:
		c, err := (&net.Dialer{}).DialContext(ctx, "udp", t.Addr)
		if err != nil {
			return nil, err
		}
		u := &udpCarrier{addr: c.RemoteAddr(), in: make(chan []byte, l.Queue), over: make(chan struct{})}
		u.send = func(b []byte) error { _, err := c.Write(b); return err }
		u.stop = sync.OnceFunc(func() { close(u.over); _ = c.Close() })
		go func() {
			buf := make([]byte, l.MaxMessage+1)
			for {
				n, err := c.Read(buf)
				if errors.Is(err, net.ErrClosed) {
					return
				}
				if err != nil { // refused by the host: the server may not listen yet
					select {
					case <-u.over:
						return
					default:
						continue
					}
				}
				select {
				case u.in <- slices.Clone(buf[:n]):
				default:
				}
			}
		}()
		return newConn(u, l), nil
	}
	return nil, errors.New("transport: unknown type " + string(t.Type))
}

// pinned accepts the certificates pinned, and no other: the slot's is self-signed and names no host.
func pinned(pins []string, protos ...string) *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, NextProtos: protos, MinVersion: tls.VersionTLS13, //nolint:gosec // checked by its hash below
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return ErrPin
			}
			sum := sha256.Sum256(s.PeerCertificates[0].Raw)
			got := hex.EncodeToString(sum[:])
			if !slices.ContainsFunc(pins, func(p string) bool { return strings.EqualFold(p, got) }) {
				return ErrPin
			}
			return nil
		}}
}
