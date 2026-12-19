package game

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/runonflux/arena-oss/examples/web-game/wire"
)

// How players reach the game. FluxOS maps each container port of a game for TCP and for UDP alike, so one port
// serves both browser transports, each at Path:
//
//   - WebSocket on the TCP side: ws://<node ip>:<public port>/play, one text message per wire message. Plain, not
//     wss: the slot has no certificate a browser trusts by name, and a page on http:// may open ws://.
//   - WebTransport (HTTP/3) on the UDP side: https://<node ip>:<public port>/play, the slot certificate pinned by its
//     SHA-256 (serverCertificateHashes), one line of JSON per message on the one bidirectional stream the player opens.
//
// Both accept any Origin: the game sets no cookie and trusts no browser credential, and a player is admitted only with
// a seat the agent accepts.

// Path is where players connect, on both transports.
const Path = "/play"

// readHeader bounds reading an HTTP request's headers.
const readHeader = 10 * time.Second

// conn is one player's connection, whatever carries it.
type conn interface {
	// Read returns the next message; it fails once the player hung up, or was silent for Config.IdleAfter.
	Read() (wire.Message, error)
	// Write sends one message, and fails when the player does not take it within writeWait.
	Write(wire.Message) error
	// Close hangs up, after what was written has been sent.
	Close()
	// Transport is "ws" or "webtransport", for the logs.
	Transport() string
}

// listen serves the game's port on every interface, and returns what stops it.
func (g *game) listen(ctx context.Context) (func(), error) {
	addr := net.JoinHostPort("", strconv.Itoa(g.cfg.Port))
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(Path, g.webSocket)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: readHeader, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = srv.Serve(tcp) }()
	return func() { _ = srv.Close() }, nil
}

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
