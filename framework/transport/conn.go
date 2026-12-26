// Package transport carries messages between players and a game server over one container port (arena plan P2.5 T03;
// docs/transports.md): WebTransport on its UDP side, WebSocket and TLS (tcp-tls) on its TCP side, or the game's own
// packets over plain UDP. A player's connection is a Conn whatever carries it, at the server (Listen) and in a Go
// client (Dial). It knows no game protocol: a message is bytes the game reads and writes.
//
// A reliable message arrives once and in order. On a WebTransport stream and on tcp-tls each is one line, so it can't
// hold a line break (JSON never does); on WebSocket it is one text message. An unreliable one is a datagram where the
// transport has them; elsewhere it goes the reliable way, but only the newest waits for a slow player: send the state
// of the game that way, and what must arrive with Send.
package transport

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/framework/match"
)

// Type is a transport's name in an assignment.
type Type string

// The transports.
const (
	WebTransport Type = "webtransport"
	WebSocket    Type = "ws"
	TCPTLS       Type = "tcp-tls"
	UDP          Type = "udp"
)

// The defaults of Limits.
const (
	DefaultMaxMessage = 64 << 10
	DefaultQueue      = 64
	DefaultIdle       = 10 * time.Second
	DefaultWriteWait  = 5 * time.Second
	DefaultHangUp     = 5 * time.Second
	// DefaultPerSecond is for the players a Listener serves. Our sample games' clients send at most 43 a second (keys
	// mashed in the web game), and a page that sends on each frame of a fast screen 240.
	DefaultPerSecond = 300
)

// heldBack is how many seconds of messages, at PerSecond, a network may hold back and then deliver at once.
const heldBack = 10

// Limits bound one connection; zero values take the defaults.
type Limits struct {
	// MaxMessage is the largest message taken (64 KiB): a larger one ends the connection.
	MaxMessage int
	// Queue is how many reliable messages wait for a slow peer (64) before it is dropped, and how many received ones
	// wait for the game.
	Queue int
	// Idle is how long a silent peer stays (10 s): clients send something, such as a ping, more often.
	Idle time.Duration
	// WriteWait is how long the peer may take to accept a message (5 s).
	WriteWait time.Duration
	// HangUp is how long a closed WebTransport or tcp-tls connection is kept for the peer to read the last messages (5 s).
	HangUp time.Duration
	// PerSecond is how many messages a peer may send a second (300 at a Listener; without a limit in a client, whose server
	// sends as it likes). Ten seconds' worth may come at once, after a gap in the network. One more ends the connection;
	// over plain UDP it is only dropped, for a source address can be forged. Below 0 there is no limit.
	PerSecond int
}

func (l *Limits) defaults() {
	def(&l.MaxMessage, DefaultMaxMessage)
	def(&l.Queue, DefaultQueue)
	def(&l.Idle, DefaultIdle)
	def(&l.WriteWait, DefaultWriteWait)
	def(&l.HangUp, DefaultHangUp)
}

func def[T comparable](v *T, d T) {
	var zero T
	if *v == zero {
		*v = d
	}
}

// Why a connection ended, as Receive and Send answer it.
var (
	ErrClosed   = errors.New("transport: closed")
	ErrIdle     = errors.New("transport: the peer was silent too long")
	ErrSlow     = errors.New("transport: the peer reads too slowly")
	ErrTooLarge = errors.New("transport: the message is too large")
	ErrFlood    = errors.New("transport: the peer sends too many messages")
	ErrLine     = errors.New("transport: a message on this transport can't hold a line break")
)

// Message is one message received.
type Message struct {
	Data []byte
	// Unreliable: it came as a datagram.
	Unreliable bool
}

// carrier is what one transport does; Conn does the rest.
type carrier interface {
	typ() Type
	remote() net.Addr
	// read returns the next reliable message; errors end the connection.
	read() ([]byte, error)
	write(b []byte, by time.Time) error
	// datagram sends b unreliably; false when this transport, or this size, can't.
	datagram(b []byte) bool
	// readDatagram returns the next datagram, or an error at once where there are none.
	readDatagram(ctx context.Context) ([]byte, error)
	// hangUp ends the connection after what was written; abort ends it now.
	hangUp()
	abort()
}

// Conn is one connection. Its methods are safe for concurrent use, but one goroutine at a time should Receive.
type Conn struct {
	c      carrier
	l      Limits
	ctx    context.Context //nolint:containedctx // the connection's own life
	cancel context.CancelCauseFunc
	in     chan Message
	out    chan []byte
	idle   *time.Timer
	// admitted tells the listener the game took the player (Admit); nil at a client.
	admitted func()

	came  sync.Mutex // guards rate: messages and datagrams are read side by side
	rate  match.Rate
	start time.Time

	mu      sync.Mutex
	closing bool
	latest  []byte // the newest unreliable message, where there are no datagrams
	fresh   chan struct{}
}

func newConn(c carrier, l Limits) *Conn {
	l.defaults()
	ctx, cancel := context.WithCancelCause(context.Background())
	x := &Conn{c: c, l: l, ctx: ctx, cancel: cancel, in: make(chan Message, l.Queue), out: make(chan []byte, l.Queue),
		fresh: make(chan struct{}, 1), start: time.Now(), rate: match.Rate{PerSecond: float64(l.PerSecond), Burst: l.PerSecond * heldBack}}
	x.idle = time.AfterFunc(l.Idle, func() { x.fail(ErrIdle) })
	go x.reading()
	go x.datagrams()
	go x.writing()
	return x
}

// Transport is what carries the connection.
func (x *Conn) Transport() Type { return x.c.typ() }

// RemoteAddr is the peer's address. It is personal data: do not log it.
func (x *Conn) RemoteAddr() net.Addr { return x.c.remote() }

// Done is closed once the connection has ended.
func (x *Conn) Done() <-chan struct{} { return x.ctx.Done() }

// Admit says the game took the player (after slot.Join): the connection no longer counts against the listener's limits
// on connections that never join, nor ends at its join deadline.
func (x *Conn) Admit() {
	if x.admitted != nil {
		x.admitted()
	}
}

// Receive waits for the next message. It fails once the connection has ended, with the reason, after the messages that
// came before.
func (x *Conn) Receive(ctx context.Context) (Message, error) {
	select {
	case m := <-x.in:
		return m, nil
	default:
	}
	select {
	case m := <-x.in:
		return m, nil
	case <-x.ctx.Done():
		select {
		case m := <-x.in:
			return m, nil
		default:
		}
		return Message{}, context.Cause(x.ctx)
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

// Send queues a reliable message. A peer whose queue is full is dropped: a message that must arrive can't be skipped.
func (x *Conn) Send(b []byte) error {
	if err := x.check(b); err != nil {
		return err
	}
	b = bytes.Clone(b)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closing || x.ctx.Err() != nil {
		return ErrClosed
	}
	select {
	case x.out <- b:
		return nil
	default:
		x.fail(ErrSlow)
		return ErrSlow
	}
}

// SendUnreliable sends a message that may be lost: a datagram, or SendLatest where the transport or its size rules one
// out.
func (x *Conn) SendUnreliable(b []byte) error {
	if err := x.check(b); err != nil {
		return err
	}
	x.mu.Lock()
	over := x.closing || x.ctx.Err() != nil
	x.mu.Unlock()
	if over {
		return ErrClosed
	}
	if x.c.datagram(b) {
		return nil
	}
	return x.SendLatest(b)
}

// SendLatest sends a message the reliable way, unless a newer one replaces it while it waits for a slow peer. It comes
// after every message of Send queued before it.
func (x *Conn) SendLatest(b []byte) error {
	if err := x.check(b); err != nil {
		return err
	}
	x.mu.Lock()
	if x.closing || x.ctx.Err() != nil {
		x.mu.Unlock()
		return ErrClosed
	}
	x.latest = bytes.Clone(b)
	x.mu.Unlock()
	select {
	case x.fresh <- struct{}{}:
	default:
	}
	return nil
}

func (x *Conn) check(b []byte) error {
	if len(b) > x.l.MaxMessage {
		return ErrTooLarge
	}
	if t := x.c.typ(); (t == WebTransport || t == TCPTLS) && bytes.IndexByte(b, '\n') >= 0 {
		return ErrLine
	}
	return nil
}

// Close sends what is queued, then hangs up. It returns at once. What the peer still sends is not read, and does not
// cost it the last messages.
func (x *Conn) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closing {
		return
	}
	x.closing = true
	close(x.out)
}

// fail ends the connection now.
func (x *Conn) fail(err error) {
	if x.ctx.Err() == nil {
		x.cancel(err)
		x.idle.Stop()
		go x.c.abort()
	}
}

// flood counts a message received, and reports whether it is one too many.
func (x *Conn) flood() bool {
	if x.l.PerSecond <= 0 {
		return false
	}
	x.came.Lock()
	defer x.came.Unlock()
	return !x.rate.Allow(float64(time.Since(x.start)) / float64(time.Millisecond))
}

func (x *Conn) reading() {
	for {
		b, err := x.c.read()
		if err != nil {
			x.fail(err)
			return
		}
		if x.flood() {
			x.fail(ErrFlood)
			return
		}
		x.idle.Reset(x.l.Idle)
		select {
		case x.in <- Message{Data: b}: // a game that reads slowly slows its peer down
		case <-x.ctx.Done():
			return
		}
	}
}

func (x *Conn) datagrams() {
	for {
		b, err := x.c.readDatagram(x.ctx)
		if err != nil {
			return
		}
		if len(b) > x.l.MaxMessage {
			continue
		}
		if x.flood() {
			if x.c.typ() == UDP { // perhaps not from the player; and if it is, the next packet would only connect again
				continue
			}
			x.fail(ErrFlood)
			return
		}
		x.idle.Reset(x.l.Idle)
		select {
		case x.in <- Message{Data: b, Unreliable: true}:
		default: // the game is behind: a newer one follows
		}
	}
}

// writing sends the queue in order, and between its messages the newest unreliable one.
func (x *Conn) writing() {
	send := func(b []byte) bool {
		if err := x.c.write(b, time.Now().Add(x.l.WriteWait)); err != nil {
			if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) {
				err = ErrSlow
			}
			x.fail(err)
			return false
		}
		return true
	}
	// queued sends one message of the queue; false once there is nothing more to do.
	queued := func(b []byte, ok bool) bool {
		if ok {
			return send(b)
		}
		if x.ctx.Err() == nil {
			x.cancel(ErrClosed)
			x.idle.Stop()
			x.c.hangUp()
		}
		return false
	}
	for {
		select {
		case b, ok := <-x.out:
			if !queued(b, ok) {
				return
			}
		case <-x.fresh:
			for more := true; more; { // what was queued before it goes first
				select {
				case b, ok := <-x.out:
					if !queued(b, ok) {
						return
					}
				default:
					more = false
				}
			}
			x.mu.Lock()
			b := x.latest
			x.latest = nil
			x.mu.Unlock()
			if b != nil && !send(b) {
				return
			}
		case <-x.ctx.Done():
			return
		}
	}
}
