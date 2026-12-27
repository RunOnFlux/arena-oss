package comms

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// stunCookie is every STUN message's magic cookie, at its bytes 4 to 7 (RFC 8489 › STUN Message Structure).
const stunCookie = 0x2112A442

// Port shares one UDP socket between the latency beacon and the players' WebRTC connections (arena plan P2.4 voice D2),
// so a server needs no port beyond the one it is registered with. A datagram with STUN's cookie is WebRTC's, and so
// is any from an address WebRTC has answered; the rest is the beacon's.
type Port struct {
	conn  *net.UDPConn
	other func(b []byte, from netip.AddrPort) // the beacon

	// peers are the addresses WebRTC answered, with when one was last heard from (Unix ms).
	mu    sync.RWMutex
	peers map[netip.AddrPort]*atomic.Int64

	public atomic.Uint32 // the port players reach the socket at; 0: its own

	in     chan datagram
	closed chan struct{}
	once   sync.Once
	pool   sync.Pool
}

type datagram struct {
	b    *[]byte
	n    int
	from netip.AddrPort
}

// queued bounds the datagrams waiting for WebRTC, and datagramMax one's size: a slow module loses voice, not memory.
const (
	queued      = 512
	datagramMax = 1500
	// gone is how long an address is WebRTC's after its last datagram. A connection checks it is wanted every few seconds,
	// so a longer silence is one that ended, and the address the beacon's again.
	gone = 30 * time.Second
)

// NewPort shares conn; other gets what is not WebRTC's, and may use the bytes only until it returns.
func NewPort(conn *net.UDPConn, other func(b []byte, from netip.AddrPort)) *Port {
	return &Port{conn: conn, other: other, peers: map[netip.AddrPort]*atomic.Int64{}, in: make(chan datagram, queued), closed: make(chan struct{}),
		pool: sync.Pool{New: func() any { b := make([]byte, datagramMax); return &b }}}
}

// Serve reads the socket until it is closed.
func (p *Port) Serve() error {
	for {
		b := p.pool.Get().(*[]byte)
		n, from, err := p.conn.ReadFromUDPAddrPort(*b)
		if err != nil {
			p.pool.Put(b)
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue // one datagram's error, as an earlier reply's that could not be delivered
		}
		// A socket for both kinds of address names an IPv4 one as IPv6; WebRTC knows it by its own name.
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if !p.webrtc((*b)[:n], from) {
			p.other((*b)[:n], from)
			p.pool.Put(b)
			continue
		}
		select {
		case p.in <- datagram{b, n, from}:
		default:
			p.pool.Put(b)
		}
	}
}

func (p *Port) webrtc(b []byte, from netip.AddrPort) bool {
	now := time.Now().UnixMilli()
	p.mu.RLock()
	heard := p.peers[from]
	p.mu.RUnlock()
	stun := len(b) >= 20 && b[0] < 4 && binary.BigEndian.Uint32(b[4:]) == stunCookie
	if heard == nil || !stun && now-heard.Load() > gone.Milliseconds() {
		return stun
	}
	heard.Store(now)
	return true
}

// know notes an address WebRTC answers, and forgets those long silent.
func (p *Port) know(a netip.AddrPort) {
	p.mu.RLock()
	_, known := p.peers[a]
	p.mu.RUnlock()
	if known {
		return
	}
	now := time.Now().UnixMilli()
	heard := &atomic.Int64{}
	heard.Store(now)
	p.mu.Lock()
	defer p.mu.Unlock()
	for old, at := range p.peers {
		if now-at.Load() > gone.Milliseconds() {
			delete(p.peers, old)
		}
	}
	p.peers[a] = heard
}

// ReadFrom, WriteTo and the rest make Port the net.PacketConn WebRTC runs on.
func (p *Port) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case d := <-p.in:
		n := copy(b, (*d.b)[:d.n])
		p.pool.Put(d.b)
		return n, net.UDPAddrFromAddrPort(d.from), nil
	case <-p.closed:
		return 0, nil, io.EOF // the end, which WebRTC does not log as a fault
	}
}

func (p *Port) WriteTo(b []byte, to net.Addr) (int, error) {
	ua, ok := to.(*net.UDPAddr)
	if !ok {
		return 0, net.InvalidAddrError("not a UDP address")
	}
	ap := netip.AddrPortFrom(ua.AddrPort().Addr().Unmap(), ua.AddrPort().Port())
	p.know(ap)
	return p.conn.WriteToUDPAddrPort(b, ap)
}

// Close ends the port and its socket.
func (p *Port) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.conn.Close()
}

// Public sets the port players reach the socket at, where a server maps another to it, as Flux does.
func (p *Port) Public(port uint16) { p.public.Store(uint32(port)) }

// LocalAddr is the socket's address with the public port, which WebRTC tells the players.
func (p *Port) LocalAddr() net.Addr {
	a, ok := p.conn.LocalAddr().(*net.UDPAddr)
	if n := p.public.Load(); ok && n != 0 {
		a = &net.UDPAddr{IP: a.IP, Port: int(n), Zone: a.Zone}
	}
	return a
}

func (p *Port) SetDeadline(time.Time) error      { return nil }
func (p *Port) SetReadDeadline(time.Time) error  { return nil }
func (p *Port) SetWriteDeadline(time.Time) error { return nil }
