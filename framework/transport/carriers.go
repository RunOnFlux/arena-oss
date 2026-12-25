package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/webtransport-go"
)

var errNoDatagrams = errors.New("transport: no datagrams")

// lines reads and writes one message a line on a stream.
type lines struct {
	r   *bufio.Reader
	w   io.Writer
	by  func(time.Time) error
	max int
}

func newLines(s io.ReadWriter, by func(time.Time) error, limit int) lines {
	return lines{r: bufio.NewReaderSize(s, limit+1), w: s, by: by, max: limit}
}

func (l lines) read() ([]byte, error) {
	b, err := l.r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, ErrTooLarge
	}
	if err != nil {
		return nil, err
	}
	return bytes.Clone(b[:len(b)-1]), nil
}

func (l lines) write(b []byte, by time.Time) error {
	if err := l.by(by); err != nil {
		return err
	}
	_, err := l.w.Write(append(b, '\n'))
	return err
}

// tlsCarrier is tcp-tls: a stream, no datagrams.
type tlsCarrier struct {
	lines
	c    *tls.Conn
	wait time.Duration
}

func newTLSCarrier(c *tls.Conn, l Limits) *tlsCarrier {
	return &tlsCarrier{newLines(c, c.SetWriteDeadline, l.MaxMessage), c, l.HangUp}
}

func (t *tlsCarrier) typ() Type                                    { return TCPTLS }
func (t *tlsCarrier) remote() net.Addr                             { return t.c.RemoteAddr() }
func (t *tlsCarrier) datagram([]byte) bool                         { return false }
func (t *tlsCarrier) readDatagram(context.Context) ([]byte, error) { return nil, errNoDatagrams }
func (t *tlsCarrier) abort()                                       { _ = t.c.NetConn().Close() }

// hangUp says the end, then throws away what the peer still sends until it hangs up too, or the wait is over: a socket
// closed with input unread resets the connection, and the peer can lose the last messages.
func (t *tlsCarrier) hangUp() {
	_ = t.c.CloseWrite()
	go func() {
		_ = t.c.SetReadDeadline(time.Now().Add(t.wait))
		_, _ = io.Copy(io.Discard, t.c)
		_ = t.c.NetConn().Close()
	}()
}

// wsCarrier is WebSocket: one text message each.
type wsCarrier struct {
	c    *websocket.Conn
	addr net.Addr
}

func newWSCarrier(c *websocket.Conn, addr net.Addr, limit int) *wsCarrier {
	c.SetReadLimit(int64(limit))
	return &wsCarrier{c, addr}
}

func (w *wsCarrier) typ() Type        { return WebSocket }
func (w *wsCarrier) remote() net.Addr { return w.addr }
func (w *wsCarrier) read() ([]byte, error) {
	_, b, err := w.c.Read(context.Background()) // ended by abort: a context here would end the connection with it
	if errors.Is(err, websocket.ErrMessageTooBig) {
		return nil, ErrTooLarge
	}
	return b, err
}

func (w *wsCarrier) write(b []byte, by time.Time) error {
	ctx, cancel := context.WithDeadline(context.Background(), by)
	defer cancel()
	return w.c.Write(ctx, websocket.MessageText, b)
}
func (w *wsCarrier) datagram([]byte) bool                         { return false }
func (w *wsCarrier) readDatagram(context.Context) ([]byte, error) { return nil, errNoDatagrams }
func (w *wsCarrier) hangUp()                                      { _ = w.c.Close(websocket.StatusNormalClosure, "") }
func (w *wsCarrier) abort()                                       { _ = w.c.CloseNow() }

// wtCarrier is a WebTransport session: its first stream, and its datagrams.
type wtCarrier struct {
	lines
	sess *webtransport.Session
	s    *webtransport.Stream
	wait time.Duration
	// after runs once the session is over: a client closes what it dialled with.
	after func()
}

func newWTCarrier(sess *webtransport.Session, s *webtransport.Stream, l Limits, after func()) *wtCarrier {
	if after != nil {
		context.AfterFunc(sess.Context(), after)
	}
	return &wtCarrier{lines: newLines(s, s.SetWriteDeadline, l.MaxMessage), sess: sess, s: s, wait: l.HangUp, after: after}
}

func (t *wtCarrier) typ() Type              { return WebTransport }
func (t *wtCarrier) remote() net.Addr       { return t.sess.RemoteAddr() }
func (t *wtCarrier) datagram(b []byte) bool { return t.sess.SendDatagram(b) == nil } // too large for the path: the stream
func (t *wtCarrier) readDatagram(ctx context.Context) ([]byte, error) {
	return t.sess.ReceiveDatagram(ctx)
}

// hangUp ends the stream, then the session once the peer has hung up, or after the wait: closing it at once could drop
// what is not sent yet.
func (t *wtCarrier) hangUp() {
	_ = t.s.Close()
	go func() {
		select {
		case <-t.sess.Context().Done():
		case <-time.After(t.wait):
		}
		_ = t.sess.CloseWithError(0, "")
	}()
}
func (t *wtCarrier) abort() { _ = t.sess.CloseWithError(0, "") }

// udpCarrier is one peer of a plain UDP socket: its packets, all unreliable. Send sends a packet too.
type udpCarrier struct {
	addr net.Addr
	in   chan []byte
	send func([]byte) error
	stop func()
	over chan struct{}
}

func (u *udpCarrier) typ() Type        { return UDP }
func (u *udpCarrier) remote() net.Addr { return u.addr }
func (u *udpCarrier) read() ([]byte, error) {
	<-u.over
	return nil, ErrClosed
}
func (u *udpCarrier) write(b []byte, _ time.Time) error { return u.send(b) }
func (u *udpCarrier) datagram(b []byte) bool            { _ = u.send(b); return true }
func (u *udpCarrier) readDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-u.in:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (u *udpCarrier) hangUp() { u.stop() }
func (u *udpCarrier) abort()  { u.stop() }
