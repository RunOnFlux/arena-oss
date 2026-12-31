package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/framework/slotcert"
)

// The defaults of Options.
const (
	DefaultPath              = "/play"
	DefaultJoinWithin        = 10 * time.Second
	DefaultMaxPending        = 256
	DefaultMaxPendingPerAddr = 32
)

// ListenEnv is the environment variable with the one address to serve ports on; empty is every one (Options.Port).
const ListenEnv = "ARENA_LISTEN"

// tlsRecord is the first byte of a TLS connection: a handshake record. An HTTP request starts with a letter.
const tlsRecord = 0x16

// Options say what a port serves; zero values take the defaults.
type Options struct {
	// Port is the container port, served on every interface: players and the agent come from outside. ListenAll has its
	// ports beside the options. ARENA_LISTEN names one address to serve instead: `arena dev` sets it to 127.0.0.1, so a game
	// tried on a studio's computer is open to that computer alone.
	Port int
	// Path is where WebSocket and WebTransport connect (/play).
	Path string
	// Certs is the slot's certificate, for WebTransport and tcp-tls. Without it only WebSocket, and UDP, are served.
	Certs *slotcert.Certs
	// UDP serves the port's UDP side as plain packets of the game's own protocol, in place of WebTransport. The game
	// must check who sends them: a source address can be forged.
	UDP bool
	// Limits bound each connection.
	Limits Limits
	// JoinWithin is how long a connection may take to be admitted (Conn.Admit) before it is dropped (10 s).
	JoinWithin time.Duration
	// MaxPending is how many connections not yet admitted are held (256), MaxPendingPerAddr how many of them from one
	// address (32), over all the ports together. Past either, new ones are refused; admitted players are untouched.
	MaxPending, MaxPendingPerAddr int
	Log                           *slog.Logger
}

// Listener is a port being served, or several.
type Listener struct {
	o     Options
	conns chan *Conn
	ctx   context.Context //nolint:containedctx // the listener's own life
	stop  context.CancelFunc
	ports []int

	mu      sync.Mutex
	taken   map[int]*Port  // ports whose connections go to one Port instead of Accept
	pending map[string]int // connections not yet admitted, by address
	total   int
	closers []func()
}

// Listen serves the port until Close.
func Listen(o Options) (*Listener, error) { return ListenAll(o, o.Port) }

// ListenAll serves several ports until Close, one for each match a server holds at once (slot.Environment.Ports), all or
// none. They share the certificate, Accept and the limits on strangers. A player may come in on any of them: the seat
// says which match is theirs, not the port. Take gives one port's connections to one match.
func ListenAll(o Options, ports ...int) (*Listener, error) {
	if len(ports) == 0 {
		return nil, errors.New("transport: no port to serve")
	}
	def(&o.Path, DefaultPath)
	def(&o.JoinWithin, DefaultJoinWithin)
	def(&o.MaxPending, DefaultMaxPending)
	def(&o.MaxPendingPerAddr, DefaultMaxPendingPerAddr)
	o.Limits.defaults()
	def(&o.Limits.PerSecond, DefaultPerSecond) // only here: a client's server may send as it likes
	if o.Log == nil {
		o.Log = slog.Default()
	}
	l := &Listener{o: o, conns: make(chan *Conn), pending: map[string]int{}, taken: map[int]*Port{}}
	l.ctx, l.stop = context.WithCancel(context.Background())
	for _, port := range ports {
		if err := l.serve(port); err != nil {
			l.Close()
			return nil, err
		}
	}
	return l, nil
}

// bindTries is how many ports bind lets the system choose before it gives up.
const bindTries = 20

// bind takes a port on TCP and UDP. For 0 the system chooses one that is free on TCP, which another program may hold on UDP:
// then it chooses again.
func bind(port int) (net.Listener, net.PacketConn, error) {
	host := os.Getenv(ListenEnv)
	for try := 1; ; try++ {
		tcp, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, nil, err
		}
		udp, err := listenUDP("udp", net.JoinHostPort(host, strconv.Itoa(tcp.Addr().(*net.TCPAddr).Port)))
		if err == nil {
			return tcp, udp, nil
		}
		_ = tcp.Close()
		if port != 0 || try == bindTries {
			return nil, nil, err
		}
	}
}

var listenUDP = net.ListenPacket // a test's own finds ports taken

// serve adds a port, on TCP and UDP.
func (l *Listener) serve(port int) error {
	tcp, udp, err := bind(port)
	if err != nil {
		return err
	}
	port = tcp.Addr().(*net.TCPAddr).Port
	l.closers = append(l.closers, func() { _ = tcp.Close() })
	l.closers = append(l.closers, func() { _ = udp.Close() })

	mux := http.NewServeMux()
	mux.HandleFunc(l.o.Path, func(w http.ResponseWriter, r *http.Request) { l.webSocket(w, r, port) })
	ws := &http.Server{Handler: mux, ReadHeaderTimeout: l.o.JoinWithin, IdleTimeout: l.o.JoinWithin, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		if p, ok := c.(*peekedConn); ok {
			return context.WithValue(ctx, leaveKey{}, p.leave)
		}
		return ctx
	}}
	toHTTP := &handoff{Listener: tcp, conns: make(chan net.Conn), done: l.ctx.Done()}
	l.closers = append(l.closers, func() { _ = ws.Close() })
	go func() { _ = ws.Serve(toHTTP) }()
	go l.tcp(tcp, toHTTP, port)

	switch {
	case l.o.UDP:
		go l.udp(udp, port)
	case l.o.Certs != nil:
		if err := l.quic(udp, port); err != nil {
			return err
		}
	}
	l.ports = append(l.ports, port)
	return nil
}

// Port is the port served: the one asked for, or the one the system chose for 0. Of several, the first.
func (l *Listener) Port() int { return l.ports[0] }

// Ports are the ports served, in the order asked.
func (l *Listener) Ports() []int { return slices.Clone(l.ports) }

// ErrPort is Take's error for a port that is not served, or is another's.
var ErrPort = errors.New("transport: the port is not served, or is taken")

// Port is one served port, taken for one match: its connections come to its own Accept and to no other.
type Port struct {
	l      *Listener
	number int
	conns  chan *Conn
	done   chan struct{}
	once   sync.Once
}

// Take gives the connections that come in on a port to the Port it answers, instead of to Accept, until Release.
func (l *Listener) Take(port int) (*Port, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Contains(l.ports, port) || l.taken[port] != nil {
		return nil, ErrPort
	}
	p := &Port{l: l, number: port, conns: make(chan *Conn), done: make(chan struct{})}
	l.taken[port] = p
	return p, nil
}

// Number is the container port.
func (p *Port) Number() int { return p.number }

// Accept waits for the next connection on the port, as Listener.Accept does. After Release it answers ErrClosed.
func (p *Port) Accept(ctx context.Context) (*Conn, error) {
	select { // released first: a connection that came for the next holder is not this one's
	case <-p.done:
		return nil, ErrClosed
	default:
	}
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.done:
		return nil, ErrClosed
	case <-p.l.ctx.Done():
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Release gives the port back: those waiting in Accept stop, connections not yet accepted are dropped, and later ones go
// to Listener.Accept or to who takes it next. Connections already accepted go on.
func (p *Port) Release() {
	p.once.Do(func() {
		p.l.mu.Lock()
		defer p.l.mu.Unlock()
		delete(p.l.taken, p.number)
		close(p.done)
	})
}

// Accept waits for the next player's connection. The game reads its first message, checks the seat (slot.Join) and calls
// Admit, or Closes it.
func (l *Listener) Accept(ctx context.Context) (*Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.ctx.Done():
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops taking connections. Those accepted go on, but for WebTransport's and UDP's, whose socket ends with it: Close
// the players' connections first.
func (l *Listener) Close() {
	l.stop()
	l.mu.Lock()
	closers := l.closers
	l.closers = nil
	l.mu.Unlock()
	// Not under mu: closing a connection that has not joined uncounts it (enter), which takes mu.
	for i := len(closers) - 1; i >= 0; i-- {
		closers[i]()
	}
}

// enter counts a connection that has not joined; it answers nil past a limit, else what uncounts it, once.
func (l *Listener) enter(addr net.Addr) func() {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= l.o.MaxPending || l.pending[host] >= l.o.MaxPendingPerAddr {
		return nil
	}
	l.total++
	l.pending[host]++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total--
		if l.pending[host]--; l.pending[host] == 0 {
			delete(l.pending, host)
		}
	})
}

// give hands a connection to Accept, or to the Accept of who took its port, and drops it when it is not admitted in time.
func (l *Listener) give(c *Conn, port int, leave func()) {
	deadline := time.AfterFunc(l.o.JoinWithin, func() { c.fail(ErrIdle) })
	c.admitted = func() { deadline.Stop(); leave() }
	context.AfterFunc(c.ctx, c.admitted)
	conns, released := l.conns, (chan struct{})(nil)
	l.mu.Lock()
	if p := l.taken[port]; p != nil {
		conns, released = p.conns, p.done
	}
	l.mu.Unlock()
	select {
	case conns <- c:
	case <-released:
		c.fail(ErrClosed)
	case <-c.ctx.Done():
	case <-l.ctx.Done():
		c.fail(ErrClosed)
	}
}

// tcp reads each connection's first byte: TLS is a tcp-tls player, anything else goes to the WebSocket server.
func (l *Listener) tcp(tcp net.Listener, toHTTP *handoff, port int) {
	for {
		c, err := tcp.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // out of files, or the peer was gone already: go on
			time.Sleep(time.Millisecond)
			continue
		}
		leave := l.enter(c.RemoteAddr())
		if leave == nil {
			_ = c.Close()
			continue
		}
		go func() {
			by := time.Now().Add(l.o.JoinWithin)
			_ = c.SetReadDeadline(by)
			r := bufio.NewReader(c)
			first, err := r.Peek(1)
			_ = c.SetReadDeadline(time.Time{})
			peeked := &peekedConn{Conn: c, r: r, leave: leave}
			switch {
			case err != nil, first[0] == tlsRecord && l.o.Certs == nil:
				_ = peeked.Close()
			case first[0] != tlsRecord:
				toHTTP.give(peeked)
			default:
				t := tls.Server(peeked, &tls.Config{GetCertificate: l.o.Certs.Get, MinVersion: tls.VersionTLS13})
				ctx, cancel := context.WithDeadline(l.ctx, by)
				defer cancel()
				if t.HandshakeContext(ctx) != nil {
					_ = peeked.Close()
					return
				}
				l.give(newConn(newTLSCarrier(t, l.o.Limits), l.o.Limits), port, leave)
			}
		}()
	}
}

func (l *Listener) webSocket(w http.ResponseWriter, r *http.Request, port int) {
	// Any origin: a player is admitted by its seat, never by a cookie.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has answered
	}
	addr, err := net.ResolveTCPAddr("tcp", r.RemoteAddr)
	if err != nil {
		_ = c.CloseNow()
		return
	}
	// The TCP side counted it as it came in, and uncounts it when its socket closes: Admit uncounts it before that.
	leave, _ := r.Context().Value(leaveKey{}).(func())
	if leave == nil {
		leave = func() {}
	}
	l.give(newConn(newWSCarrier(c, addr, l.o.Limits.MaxMessage), l.o.Limits), port, leave)
}

// quic serves WebTransport on the UDP side. An address is made to prove itself once connections pile up.
func (l *Listener) quic(udp net.PacketConn, port int) error {
	mux := http.NewServeMux()
	wt := &webtransport.Server{
		H3:          &http3.Server{Handler: mux},
		CheckOrigin: func(*http.Request) bool { return true }, // as for WebSocket
	}
	webtransport.ConfigureHTTP3Server(wt.H3)
	mux.HandleFunc(l.o.Path, func(w http.ResponseWriter, r *http.Request) {
		sess, err := wt.Upgrade(w, r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		leave := l.enter(sess.RemoteAddr())
		if leave == nil {
			_ = sess.CloseWithError(0, "busy")
			return
		}
		ctx, cancel := context.WithTimeout(l.ctx, l.o.JoinWithin)
		defer cancel()
		s, err := sess.AcceptStream(ctx)
		if err != nil {
			leave()
			_ = sess.CloseWithError(0, "no stream")
			return
		}
		l.give(newConn(newWTCarrier(sess, s, l.o.Limits, nil), l.o.Limits), port, leave)
	})
	tr := &quic.Transport{Conn: udp, VerifySourceAddress: func(net.Addr) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.total >= l.o.MaxPending/2 //nolint:mnd // half full: more than players arriving
	}}
	ln, err := tr.ListenEarly(http3.ConfigureTLSConfig(&tls.Config{GetCertificate: l.o.Certs.Get, MinVersion: tls.VersionTLS13}),
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, RequireStreamCreditRelease: true, HandshakeIdleTimeout: l.o.JoinWithin})
	if err != nil {
		return err
	}
	l.closers = append(l.closers, func() { _ = wt.Close(); _ = ln.Close(); _ = tr.Close() })
	go func() {
		for {
			c, err := ln.Accept(l.ctx)
			if err != nil {
				return
			}
			go func() { _ = wt.ServeQUICConn(c) }()
		}
	}()
	return nil
}

// udp gives each address that sends packets a connection of its own.
func (l *Listener) udp(pc net.PacketConn, port int) {
	var mu sync.Mutex
	peers := map[string]*udpCarrier{}
	buf := make([]byte, l.o.Limits.MaxMessage+1)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil || n > l.o.Limits.MaxMessage {
			continue
		}
		key := addr.String()
		mu.Lock()
		u := peers[key]
		if u == nil {
			leave := l.enter(addr)
			if leave == nil {
				mu.Unlock()
				continue
			}
			u = &udpCarrier{addr: addr, in: make(chan []byte, l.o.Limits.Queue), over: make(chan struct{})}
			u.send = func(b []byte) error { _, err := pc.WriteTo(b, addr); return err }
			u.stop = sync.OnceFunc(func() {
				mu.Lock()
				delete(peers, key)
				mu.Unlock()
				close(u.over)
			})
			peers[key] = u
			go l.give(newConn(u, l.o.Limits), port, leave)
		}
		mu.Unlock()
		select {
		case u.in <- bytes.Clone(buf[:n]):
		default: // the game is behind
		}
	}
}

// peekedConn is a TCP connection whose first bytes were read into r; closing it uncounts it.
type peekedConn struct {
	net.Conn
	r     *bufio.Reader
	leave func()
}

func (p *peekedConn) Read(b []byte) (int, error) { return p.r.Read(b) }
func (p *peekedConn) Close() error               { p.leave(); return p.Conn.Close() }

// leaveKey is where a WebSocket's request finds its connection's leave.
type leaveKey struct{}

// handoff is the listener the WebSocket server accepts from: the TCP side's connections that are not TLS.
type handoff struct {
	net.Listener // for Addr; tcp accepts from it
	conns        chan net.Conn
	done         <-chan struct{}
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
func (h *handoff) Close() error { return nil }
