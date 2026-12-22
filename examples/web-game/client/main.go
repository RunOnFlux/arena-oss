// Command client is the web game's test client (arena plan P2.G T14, P1.2 D14), on FluxArena's Go SDK (sdk/go/play): a
// player in Go that speaks the web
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
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/examples/web-game/wire"
	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

const (
	within    = 2 * time.Minute
	retry     = 500 * time.Millisecond // between two tries to connect or join
	dialWait  = 5 * time.Second        // one try to connect, and one answer
	keepAlive = 2 * time.Second        // a ping, well inside the game's 10 s idle limit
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
	limit := within
	if v := os.Getenv("WEBGAME_CLIENT_WITHIN"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("WEBGAME_CLIENT_WITHIN: %w", err)
		}
		limit = d
	}
	to, err := target(env["GAME_HOST"], env["GAME_PORT"], os.Getenv("WEBGAME_TRANSPORT"), os.Getenv("SLOT_CERT_SHA256"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	// The assignment, as a ticket would carry it. Join tries again while the game is not listening, has no certificate,
	// or does not run the match yet.
	a := &play.Assignment{MatchID: env["MATCH_ID"], Transports: []play.Transport{to}, Seats: []play.Seat{{PlayerID: env["PLAYER_ID"], JoinToken: env["SEAT"]}}}
	c, _, err := play.Join(ctx, a, env["PLAYER_ID"], play.Options{Timeout: dialWait, Retry: retry, Tries: int(limit / retry),
		Limits: transport.Limits{MaxMessage: wire.MaxSize}})
	if refused := (*play.Refused)(nil); errors.As(err, &refused) && ctx.Err() == nil {
		fmt.Printf("refused: %s\n", refused.Reason)
		return nil
	}
	if err != nil {
		return fmt.Errorf("no answer to the join of match %s over %s: %w", a.MatchID, to.Type, err)
	}
	defer c.Close()
	fmt.Printf("joined over %s\n", c.Transport())
	return match(ctx, c)
}

// target is the game's address by the transport asked for, WebTransport by default. pins is one hash, or two around a
// rotation, comma-separated.
func target(host, port, name, pins string) (play.Transport, error) {
	n, err := strconv.Atoi(port)
	if err != nil {
		return play.Transport{}, fmt.Errorf("GAME_PORT: %w", err)
	}
	t := play.Transport{Type: transport.Type(name), Host: host, Port: n}
	first, second, _ := strings.Cut(pins, ",")
	t.CertSHA256, t.NextCertSHA256 = strings.TrimSpace(first), strings.TrimSpace(second)
	at := net.JoinHostPort(host, port) + transport.DefaultPath
	switch t.Type {
	case "", transport.WebTransport:
		t.Type, t.URL = transport.WebTransport, "https://"+at
	case transport.WebSocket:
		t.URL = "ws://" + at
		return t, nil
	case transport.TCPTLS:
	default:
		return t, fmt.Errorf("WEBGAME_TRANSPORT: %q is not %s, %s or %s", name, transport.WebTransport, transport.WebSocket, transport.TCPTLS)
	}
	if t.CertSHA256 == "" {
		return t, fmt.Errorf("SLOT_CERT_SHA256 is not set: %s pins the slot certificate", t.Type)
	}
	return t, nil
}

// match checks the game while admitted: the field arrives, a ping is answered with the same clock, and the game later
// ends the match. There is no limit on when it does.
func match(ctx context.Context, c *transport.Conn) error {
	const probe = 7.0 // the clock of the first ping; the game must answer it as is
	send := func(t float64) error { return c.Send(wire.Encode(wire.Message{Type: wire.Ping, T: t})) }
	if err := send(probe); err != nil {
		return err
	}
	go func() {
		ping := time.NewTicker(keepAlive)
		defer ping.Stop()
		for {
			select {
			case <-ping.C:
				_ = send(float64(time.Now().UnixMilli())) // a lost connection shows in Receive
			case <-c.Done():
				return
			}
		}
	}()
	var sawState, sawPong bool
	for {
		got, err := c.Receive(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("the match did not end: %w", ctx.Err())
		}
		if err != nil {
			return fmt.Errorf("the connection dropped before the match ended: %w", err)
		}
		m, err := wire.Decode(got.Data)
		if err != nil {
			return err
		}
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
	}
}
