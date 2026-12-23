// Package play connects a player in Go to a match's server (arena plan P2.5 T04; docs/player-flow.md, step 4): it picks
// the first transport of the assignment it can use, pins the slot's certificate by its hash, and joins with the
// player's seat. It is for native clients, bots and tests; package api gets the assignment.
package play

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/runonflux/arena-oss/framework/transport"
)

// Assignment is where a match runs and its players' seats, as a ticket carries it.
type Assignment struct {
	MatchID    string      `json:"matchId"`
	Region     string      `json:"region,omitempty"`
	Transports []Transport `json:"transports,omitempty"`
	Seats      []Seat      `json:"seats,omitempty"`
	// Ports are all the match's public ports; Transports are the first one's. For reads another by its name.
	Ports     []Port    `json:"ports,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// Transport is one way to reach the server.
type Transport struct {
	Type           transport.Type `json:"type"`
	URL            string         `json:"url,omitempty"`
	Host           string         `json:"host,omitempty"`
	Port           int            `json:"port,omitempty"`
	CertSHA256     string         `json:"certSha256,omitempty"`
	NextCertSHA256 string         `json:"nextCertSha256,omitempty"`
}

// Port is one public port of the match, in the build's order, with the build's name and protocol (udp, tcp, both or ws).
type Port struct {
	Name       string      `json:"name"`
	Host       string      `json:"host,omitempty"`
	Port       int         `json:"port"`
	Protocol   string      `json:"protocol,omitempty"`
	Transports []Transport `json:"transports,omitempty"`
}

// Seat is a player's place in the match: the join token shows it to the server. It is a secret.
type Seat struct {
	PlayerID  string `json:"playerId"`
	JoinToken string `json:"joinToken"`
}

// Seat is the player's join token, or "".
func (a *Assignment) Seat(playerID string) string {
	for _, s := range a.Seats {
		if s.PlayerID == playerID {
			return s.JoinToken
		}
	}
	return ""
}

// Named is the match's port of that name, such as query; false when the match has none.
func (a *Assignment) Named(name string) (Port, bool) {
	i := slices.IndexFunc(a.Ports, func(p Port) bool { return p.Name == name })
	if i < 0 {
		return Port{}, false
	}
	return a.Ports[i], true
}

// For is the assignment with the transports of the match's port of that name, for Dial and Join to go there. They never
// go to another port of the match by themselves.
func (a *Assignment) For(name string) (*Assignment, error) {
	p, ok := a.Named(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoPort, name)
	}
	b := *a
	b.Transports = p.Transports
	return &b, nil
}

// Why there is no connection.
var (
	ErrNoPort      = errors.New("play: the match has no port of that name")
	ErrExpired     = errors.New("play: the assignment has expired: queue again")
	ErrNoTransport = errors.New("play: none of the server's transports can be used")
	ErrNoSeat      = errors.New("play: the assignment has no seat for this player")
)

// Refused is the server's answer to a join it did not take.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "play: the join was refused: " + r.Reason }

// The defaults of Options.
const (
	DefaultTimeout = 5 * time.Second
	DefaultRetry   = time.Second
	DefaultTries   = 10
)

// Options tune connecting; zero values take the defaults.
type Options struct {
	// Only tries these transports alone.
	Only []transport.Type
	// Timeout is how long one transport may take to connect, and the server to answer the join (5 s).
	Timeout time.Duration
	// Retry is the wait between two joins while the server does not have the match yet (1 s), Tries how many (10).
	Retry  time.Duration
	Tries  int
	Limits transport.Limits
}

func (o *Options) defaults() {
	if o.Timeout == 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Retry == 0 {
		o.Retry = DefaultRetry
	}
	if o.Tries == 0 {
		o.Tries = DefaultTries
	}
}

// Dial connects by the first transport that works, in the assignment's order. The game's own protocol starts there.
func Dial(ctx context.Context, a *Assignment, o Options) (*transport.Conn, error) {
	o.defaults()
	if !a.ExpiresAt.IsZero() && !time.Now().Before(a.ExpiresAt) {
		return nil, ErrExpired
	}
	var failed error
	for _, t := range a.Transports {
		if len(o.Only) > 0 && !slices.Contains(o.Only, t.Type) {
			continue
		}
		to := transport.Target{Type: t.Type, URL: t.URL}
		switch t.Type {
		case transport.WebTransport, transport.WebSocket:
		case transport.TCPTLS, transport.UDP:
			to.Addr = net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
		default: // a newer server's: skip it
			continue
		}
		for _, h := range []string{t.CertSHA256, t.NextCertSHA256} {
			if h != "" {
				to.Pins = append(to.Pins, h)
			}
		}
		dctx, cancel := context.WithTimeout(ctx, o.Timeout)
		c, err := transport.Dial(dctx, to, o.Limits)
		cancel()
		if err == nil {
			return c, nil
		}
		failed = errors.Join(failed, fmt.Errorf("%s: %w", t.Type, err))
	}
	if failed != nil {
		return nil, fmt.Errorf("play: match %s: %w", a.MatchID, failed)
	}
	return nil, ErrNoTransport
}

// joinMessage is the join of the web game's protocol, which the Web SDK speaks too.
type joinMessage struct {
	Type     string `json:"type"`
	MatchID  string `json:"matchId"`
	PlayerID string `json:"playerId"`
	Seat     string `json:"seat"`
}

// Join connects and joins with the player's seat; it answers the server's `joined` message. It tries again while the
// server does not have the match yet, can't check the seat, or can't be reached. Joining again with the same
// assignment is how a player comes back after a lost connection.
func Join(ctx context.Context, a *Assignment, playerID string, o Options) (*transport.Conn, json.RawMessage, error) {
	o.defaults()
	seat := a.Seat(playerID)
	if seat == "" {
		return nil, nil, ErrNoSeat
	}
	for try := 1; ; try++ {
		c, joined, err := join(ctx, a, joinMessage{"join", a.MatchID, playerID, seat}, o)
		if err == nil {
			return c, joined, nil
		}
		if try >= o.Tries || !again(err) {
			return nil, nil, err
		}
		select {
		case <-time.After(o.Retry):
		case <-ctx.Done():
			return nil, nil, errors.Join(ctx.Err(), err)
		}
	}
}

func again(err error) bool {
	if errors.Is(err, ErrExpired) || errors.Is(err, ErrNoTransport) || errors.Is(err, transport.ErrPin) {
		return false
	}
	r := (*Refused)(nil)
	return !errors.As(err, &r) || r.Reason == "no_match" || r.Reason == "agent_unavailable"
}

func join(ctx context.Context, a *Assignment, m joinMessage, o Options) (*transport.Conn, json.RawMessage, error) {
	c, err := Dial(ctx, a, o)
	if err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(m)
	if err == nil {
		err = c.Send(b)
	}
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	for {
		got, err := c.Receive(ctx)
		if err != nil {
			c.Close()
			return nil, nil, err
		}
		var r struct{ Type, Reason string }
		if json.Unmarshal(got.Data, &r) != nil {
			continue
		}
		switch r.Type {
		case "joined":
			return c, got.Data, nil
		case "refused":
			c.Close()
			return nil, nil, &Refused{r.Reason}
		}
	}
}
