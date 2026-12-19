// Command client is the web game's test client (arena plan P2.G T14, P1.2 D14): a player in Go that speaks the web
// game's protocol (package wire) over one of its transports, as the page does from a browser. The conformance suite
// runs it as a player, on the app's network, with
//
//	GAME_HOST, GAME_PORT        where the game listens (its container name and the match's container port)
//	MATCH_ID, PLAYER_ID, SEAT   the match, the player and the player's seat (the join token of its assignment)
//	SLOT_CERT_SHA256            the slot certificate's SHA-256 (hex), which WebTransport and tcp-tls pin; around
//	                            a rotation an assignment carries two, and a comma-separated list pins either
//
// and WEBGAME_TRANSPORT, webtransport (the default), ws or tcp-tls, and WEBGAME_CLIENT_WITHIN, how long it tries to be
// answered (default 2m). It joins, retrying while the game is not running the match yet, and once admitted checks
// that the game sends the field and answers a ping, keeps the connection alive and waits for the end of the match. It
// exits 0 when the game answered the join (admitted or refused: the suite decides which was right) and, if admitted,
// ended the match; 1 otherwise.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/examples/web-game/wire"
)

const (
	within    = 2 * time.Minute
	retry     = 500 * time.Millisecond // between two tries to connect or join
	dialWait  = 5 * time.Second        // one try to connect
	keepAlive = 2 * time.Second        // a ping, well inside the game's 10 s idle limit
	answer    = 10 * time.Second       // how long one answer may take
	path      = "/play"                // where the game serves both transports
)

// The transports this client speaks: the game's names, as assignments list them.
const (
	webTransport = "webtransport"
	webSocket    = "ws"
	tcpTLS       = "tcp-tls"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		os.Exit(1)
	}
}

func run() error {
	env := map[string]string{}
	for _, k := range []string{"GAME_HOST", "GAME_PORT", "MATCH_ID", "PLAYER_ID", "SEAT"} {
		if env[k] = os.Getenv(k); env[k] == "" {
			return fmt.Errorf("%s is not set", k)
		}
	}
	transport := webTransport
	if v := os.Getenv("WEBGAME_TRANSPORT"); v != "" {
		transport = v
	}
	if transport != webTransport && transport != webSocket && transport != tcpTLS {
		return fmt.Errorf("WEBGAME_TRANSPORT: %q is not %s, %s or %s", transport, webTransport, webSocket, tcpTLS)
	}
	var pins []string
	for _, h := range strings.Split(os.Getenv("SLOT_CERT_SHA256"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			pins = append(pins, h)
		}
	}
	if transport != webSocket && len(pins) == 0 {
		return errors.New("SLOT_CERT_SHA256 is not set: " + transport + " pins the slot certificate")
	}
	limit := within
	if v := os.Getenv("WEBGAME_CLIENT_WITHIN"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("WEBGAME_CLIENT_WITHIN: %w", err)
		}
		limit = d
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	addr := net.JoinHostPort(env["GAME_HOST"], env["GAME_PORT"])
	dial := func(ctx context.Context) (conn, error) {
		switch transport {
		case webSocket:
			return dialWS(ctx, "ws://"+addr+path)
		case tcpTLS:
			return dialTLS(ctx, addr, pins)
		}
		return dialWT(ctx, "https://"+addr+path, pins)
	}

	// Join, until the game answers with something other than "not this match yet" or "ask again". The game hangs up
	// after a refusal, so each try is a new connection.
	join := wire.Message{Type: wire.Join, MatchID: env["MATCH_ID"], PlayerID: env["PLAYER_ID"], Seat: env["SEAT"]}
	for {
		c, r, err := tryJoin(ctx, dial, join)
		switch {
		case err != nil: // not listening yet, or no certificate yet: try again
		case r.Type == wire.Joined:
			fmt.Printf("joined over %s\n", transport)
			defer c.Close()
			return play(ctx, c)
		case r.Reason == wire.NoMatch || r.Reason == wire.AgentUnavailable:
			c.Close()
		default:
			c.Close()
			fmt.Printf("refused: %s\n", r.Reason)
			return nil
		}
		if err := sleep(ctx, retry); err != nil {
			return fmt.Errorf("no answer to the join of match %s over %s: %w", join.MatchID, transport, err)
		}
	}
}

// tryJoin connects, sends the join and reads the answer: joined or refused.
func tryJoin(ctx context.Context, dial func(context.Context) (conn, error), join wire.Message) (conn, wire.Message, error) {
	dctx, cancel := context.WithTimeout(ctx, dialWait)
	defer cancel()
	c, err := dial(dctx)
	if err != nil {
		return nil, wire.Message{}, err
	}
	if err := c.Send(join); err != nil {
		c.Close()
		return nil, wire.Message{}, err
	}
	for {
		m, err := c.Recv(answer)
		if err != nil {
			c.Close()
			return nil, wire.Message{}, err
		}
		if m.Type == wire.Joined || m.Type == wire.Refused {
			return c, m, nil
		}
	}
}

// play checks the game while admitted: the field arrives, a ping is answered with the same clock, and the game
// later ends the match. There is no limit on when it does.
func play(ctx context.Context, c conn) error {
	msgs := make(chan wire.Message)
	failed := make(chan error, 1)
	go func() {
		for {
			m, err := c.Recv(answer)
			if err != nil {
				failed <- err
				return
			}
			msgs <- m
		}
	}()
	ping := time.NewTicker(keepAlive)
	defer ping.Stop()
	const probe = 7.0 // the clock of the first ping; the game must answer it as is
	if err := c.Send(wire.Message{Type: wire.Ping, T: probe}); err != nil {
		return err
	}
	var sawState, sawPong bool
	for {
		select {
		case <-ping.C:
			if err := c.Send(wire.Message{Type: wire.Ping, T: float64(time.Now().UnixMilli())}); err != nil {
				return fmt.Errorf("the connection dropped before the match ended: %w", err)
			}
		case err := <-failed:
			return fmt.Errorf("the connection dropped before the match ended: %w", err)
		case m := <-msgs:
			switch {
			case m.Type == wire.State && !sawState:
				sawState = true
				fmt.Printf("field: tick %d, %d dot(s)\n", m.Tick, len(m.Dots))
			case m.Type == wire.Pong && m.T == probe:
				sawPong = true
				fmt.Println("ponged")
			case m.Type == wire.Ended:
				fmt.Printf("match ended: %s\n", m.Reason)
				if !sawPong {
					return errors.New("the game ended the match without answering the ping")
				}
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("the match did not end: %w", ctx.Err())
		}
	}
}

// conn is one connection to the game, whatever carries it.
type conn interface {
	Send(wire.Message) error
	// Recv returns the next message, waiting at most within.
	Recv(within time.Duration) (wire.Message, error)
	Close()
}

// dialWS connects by WebSocket: one wire message per text message.
func dialWS(ctx context.Context, url string) (conn, error) {
	c, _, err := websocket.Dial(ctx, url, nil) //nolint:bodyclose // closed with the connection
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(wire.MaxSize)
	return &wsConn{c: c}, nil
}

type wsConn struct{ c *websocket.Conn }

func (w *wsConn) Send(m wire.Message) error {
	ctx, cancel := context.WithTimeout(context.Background(), answer)
	defer cancel()
	return w.c.Write(ctx, websocket.MessageText, wire.Encode(m))
}

func (w *wsConn) Recv(within time.Duration) (wire.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	_, b, err := w.c.Read(ctx)
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(b)
}

func (w *wsConn) Close() { _ = w.c.Close(websocket.StatusNormalClosure, "") }

// dialWT connects by WebTransport, accepting only a certificate whose SHA-256 is one of pins (as a browser does with
// serverCertificateHashes), and opens the one stream the player speaks on: one wire message per line.
func dialWT(ctx context.Context, url string, pins []string) (conn, error) {
	tr := &webtransport.Transport{TLSClientConfig: pinned(pins, http3.NextProtoH3)}
	_, sess, err := tr.Dial(ctx, url, nil) //nolint:bodyclose // the body is the session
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
	return &wtConn{s: s, r: bufio.NewReaderSize(s, wire.MaxSize), close: func() { _ = sess.CloseWithError(0, ""); _ = tr.Close() }}, nil
}

type wtConn struct {
	s     *webtransport.Stream
	r     *bufio.Reader
	close func()
}

func (c *wtConn) Send(m wire.Message) error {
	_ = c.s.SetWriteDeadline(time.Now().Add(answer))
	_, err := c.s.Write(append(wire.Encode(m), '\n'))
	return err
}

func (c *wtConn) Recv(within time.Duration) (wire.Message, error) {
	_ = c.s.SetReadDeadline(time.Now().Add(within))
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(line)
}

func (c *wtConn) Close() { c.close() }

// dialTLS connects by tcp-tls: TLS on the game port's TCP side, accepting only a certificate whose SHA-256 is one of
// pins, then one wire message per line.
func dialTLS(ctx context.Context, addr string, pins []string) (conn, error) {
	c, err := (&tls.Dialer{Config: pinned(pins)}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &tlsConn{c: c, r: bufio.NewReaderSize(c, wire.MaxSize)}, nil
}

type tlsConn struct {
	c net.Conn
	r *bufio.Reader
}

func (c *tlsConn) Send(m wire.Message) error {
	_ = c.c.SetWriteDeadline(time.Now().Add(answer))
	_, err := c.c.Write(append(wire.Encode(m), '\n'))
	return err
}

func (c *tlsConn) Recv(within time.Duration) (wire.Message, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(within))
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		return wire.Message{}, err
	}
	return wire.Decode(line)
}

func (c *tlsConn) Close() { _ = c.c.Close() }

// pinned is the TLS a client uses with the slot certificate: self-signed and with no host name, so it is accepted by
// its SHA-256 (hex, of the DER), one of pins, instead of by a CA.
func pinned(pins []string, protos ...string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // the certificate is checked by its pinned hash below
		NextProtos:         protos,
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(raw[0])
			if !slices.Contains(pins, hex.EncodeToString(sum[:])) {
				return errors.New("the certificate matches no pinned hash")
			}
			return nil
		},
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
