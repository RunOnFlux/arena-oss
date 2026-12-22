package game

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/examples/web-game/wire"
)

// How players reach the game. FluxOS maps each container port of a game for TCP and for UDP alike, so one port
// serves both browser transports, each at Path:
//
//   - WebSocket on the TCP side: ws://<node ip>:<public port>/play, one text message per wire message. Plain, not
//     wss: the slot has no certificate a browser trusts by name, and a page on http:// may open ws://.
//   - WebTransport (HTTP/3) on the UDP side: https://<node ip>:<public port>/play, the slot certificate pinned by its
//     SHA-256 (serverCertificateHashes), one line of JSON per message on the one bidirectional stream the player opens.
//   - TLS on the TCP side (tcp-tls), for native clients: the slot certificate, which the client pins by its SHA-256,
//     then one line of JSON per message. It shares the TCP side with WebSocket: a connection whose first byte is a TLS
//     handshake record (0x16) is TLS, anything else (an HTTP request: "GET ...") goes to the WebSocket server.
//
// All accept any Origin: the game sets no cookie and trusts no browser credential, and a player is admitted only with
// a seat the agent accepts.

// Path is where players connect by WebSocket and by WebTransport (tcp-tls has no path).
const Path = "/play"

// NodeReport, when set, is served at GET /report on the TCP side (one-off, arena plan P2.8 T02).
var NodeReport []byte

// readHeader bounds reading an HTTP request's headers.
const readHeader = 10 * time.Second

// tlsRecord is the first byte of a TLS connection: a handshake record (the ClientHello).
const tlsRecord = 0x16

// hangUp is how long the game keeps a WebTransport session after its last message, for the player to read it and
// hang up: closing the session at once could drop what is still unsent.
const hangUp = 5 * time.Second

// conn is one player's connection, whatever carries it.
type conn interface {
	// Read returns the next message; it fails once the player hung up, or was silent for Config.IdleAfter.
	Read() (wire.Message, error)
	// Write sends one message, and fails when the player does not take it within writeWait.
	Write(wire.Message) error
	// Close hangs up, after what was written has been sent.
	Close()
	// Transport is "ws", "webtransport" or "tcp-tls", for the logs.
	Transport() string
}

// listen serves the game's port on every interface, and returns what stops it.
func (g *game) listen(ctx context.Context) (func(), error) {
	addr := net.JoinHostPort("", strconv.Itoa(g.cfg.Port))
	certs := newCerts(g.cfg.TLSDir, or(g.cfg.NextCertAfter, nextCertAfter), g.cfg.Log)
	tlsConf := func(protos ...string) *tls.Config {
		return &tls.Config{GetCertificate: certs.get, NextProtos: protos, MinVersion: tls.VersionTLS13}
	}

	// The TCP side: WebSocket, and TLS for tcp-tls, told apart by the first byte (split).
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	wsMux := http.NewServeMux()
	wsMux.HandleFunc(Path, g.webSocket)
	if NodeReport != nil {
		wsMux.HandleFunc("GET /report", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(NodeReport)
		})
	}
	ws := &http.Server{Handler: wsMux, ReadHeaderTimeout: readHeader, BaseContext: func(net.Listener) context.Context { return ctx }}
	toHTTP := &handoff{Listener: tcp, conns: make(chan net.Conn), done: make(chan struct{})}
	go func() { _ = ws.Serve(toHTTP) }()
	go g.split(ctx, tcp, toHTTP, tlsConf())

	// The UDP side: WebTransport over HTTP/3, with the slot certificate (cert.go).
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		_ = ws.Close()
		_ = tcp.Close()
		return nil, err
	}
	go certs.watch(ctx, or(g.cfg.CertPoll, certPoll))
	wtMux := http.NewServeMux()
	wt := &webtransport.Server{
		H3:          &http3.Server{Handler: wtMux, TLSConfig: tlsConf(http3.NextProtoH3)},
		CheckOrigin: func(*http.Request) bool { return true }, // any Origin: see above
	}
	wtMux.HandleFunc(Path, func(w http.ResponseWriter, r *http.Request) { g.webTransport(ctx, wt, w, r) })
	go func() { _ = wt.Serve(udp) }()

	return func() { _ = ws.Close(); _ = tcp.Close(); toHTTP.close(); _ = wt.Close(); _ = udp.Close() }, nil
}

// split accepts the TCP side's connections and reads each one's first byte: a TLS handshake record is a tcp-tls
// player, served here; anything else is handed to the WebSocket server as it came, the byte included.
func (g *game) split(ctx context.Context, tcp net.Listener, toHTTP *handoff, conf *tls.Config) {
	for {
		c, err := tcp.Accept()
		if err != nil {
			return // the listener was closed
		}
		go func() {
			_ = c.SetReadDeadline(time.Now().Add(readHeader))
			r := bufio.NewReaderSize(c, wire.MaxSize)
			first, err := r.Peek(1)
			_ = c.SetReadDeadline(time.Time{})
			if err != nil {
				_ = c.Close()
				return
			}
			peeked := &peekedConn{Conn: c, r: r}
			if first[0] != tlsRecord {
				toHTTP.give(peeked)
				return
			}
			t := tls.Server(peeked, conf)
			hs, cancel := context.WithTimeout(ctx, readHeader)
			defer cancel()
			if err := t.HandshakeContext(hs); err != nil {
				_ = c.Close()
				return
			}
			g.session(ctx, &tlsConn{c: t, r: bufio.NewReaderSize(t, wire.MaxSize), idle: g.cfg.IdleAfter})
		}()
	}
}

// peekedConn is a connection whose first bytes were read into r: reads come from r.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekedConn) Read(b []byte) (int, error) { return p.r.Read(b) }

// handoff is the listener the WebSocket server accepts from: the TCP side's connections that are not TLS.
type handoff struct {
	net.Listener // for Addr; split accepts from it
	conns        chan net.Conn
	done         chan struct{}
	once         sync.Once
}

func (h *handoff) Accept() (net.Conn, error) {
	select {
	case c := <-h.conns:
		return c, nil
	case <-h.done:
		return nil, net.ErrClosed
	}
}

func (h *handoff) give(c net.Conn) {
	select {
	case h.conns <- c:
	case <-h.done:
		_ = c.Close()
	}
}

func (h *handoff) Close() error { h.close(); return nil }
func (h *handoff) close()       { h.once.Do(func() { close(h.done) }) }

// tlsConn is a tcp-tls player: one JSON message per line, as on a WebTransport stream.
type tlsConn struct {
	c    *tls.Conn
	r    *bufio.Reader
	idle time.Duration
}

func (c *tlsConn) Read() (wire.Message, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(c.idle))
	line, err := c.r.ReadSlice('\n') // fails for a line longer than wire.MaxSize
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(line)
}

func (c *tlsConn) Write(m wire.Message) error {
	_ = c.c.SetWriteDeadline(time.Now().Add(writeWait))
	_, err := c.c.Write(append(wire.Encode(m), '\n'))
	return err
}

// Close sends TLS's close_notify after what was written, then hangs up.
func (c *tlsConn) Close()            { _ = c.c.Close() }
func (c *tlsConn) Transport() string { return "tcp-tls" }

// webSocket upgrades a request on the TCP side to a WebSocket and serves the player.
func (g *game) webSocket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // any Origin: see above
	if err != nil {
		return // Accept has answered
	}
	c.SetReadLimit(wire.MaxSize)
	g.session(r.Context(), &wsConn{c: c, idle: g.cfg.IdleAfter})
}

type wsConn struct {
	c    *websocket.Conn
	idle time.Duration
}

func (w *wsConn) Read() (wire.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), w.idle)
	defer cancel()
	typ, b, err := w.c.Read(ctx)
	if err != nil {
		return wire.Message{}, err
	}
	if typ != websocket.MessageText {
		return wire.Message{}, errors.New("a binary message")
	}
	return wire.Decode(b)
}

func (w *wsConn) Write(m wire.Message) error {
	ctx, cancel := context.WithTimeout(context.Background(), writeWait)
	defer cancel()
	return w.c.Write(ctx, websocket.MessageText, wire.Encode(m))
}

func (w *wsConn) Close()            { _ = w.c.Close(websocket.StatusNormalClosure, "") }
func (w *wsConn) Transport() string { return "ws" }

// webTransport upgrades an HTTP/3 request on the UDP side to a WebTransport session, takes the stream the player
// opens and serves the player.
func (g *game) webTransport(ctx context.Context, wt *webtransport.Server, w http.ResponseWriter, r *http.Request) {
	sess, err := wt.Upgrade(w, r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	accept, cancel := context.WithTimeout(ctx, g.cfg.IdleAfter)
	defer cancel()
	s, err := sess.AcceptStream(accept)
	if err != nil {
		_ = sess.CloseWithError(0, "no stream")
		return
	}
	g.session(ctx, &wtConn{sess: sess, s: s, r: bufio.NewReaderSize(s, wire.MaxSize), idle: g.cfg.IdleAfter})
}

// wtConn is one bidirectional WebTransport stream with one JSON message per line.
type wtConn struct {
	sess *webtransport.Session
	s    *webtransport.Stream
	r    *bufio.Reader
	idle time.Duration
}

func (c *wtConn) Read() (wire.Message, error) {
	_ = c.s.SetReadDeadline(time.Now().Add(c.idle))
	line, err := c.r.ReadSlice('\n') // fails for a line longer than wire.MaxSize
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(line)
}

func (c *wtConn) Write(m wire.Message) error {
	_ = c.s.SetWriteDeadline(time.Now().Add(writeWait))
	_, err := c.s.Write(append(wire.Encode(m), '\n'))
	return err
}

// Close ends the stream, then the session once the player has hung up, or after hangUp.
func (c *wtConn) Close() {
	_ = c.s.Close()
	go func() {
		select {
		case <-c.sess.Context().Done():
		case <-time.After(hangUp):
		}
		_ = c.sess.CloseWithError(0, "")
	}()
}

func (c *wtConn) Transport() string { return "webtransport" }
