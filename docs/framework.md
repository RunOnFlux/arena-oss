# The Go server framework

Write your game's rules; the framework does the rest of a FluxArena server. It is four packages, each usable without the
others:

| Package | What it does | Instead of |
| --- | --- | --- |
| [`framework/slot`](../framework/slot) | The Arena Contract at level 1: hello, heartbeats, matches, seat checks, the end of a match, drains and stops | The steps of [game-server.md](game-server.md) |
| [`framework/transport`](../framework/transport) | Players' connections on one port: WebTransport, WebSocket, TLS, or your own UDP packets | The listeners of [transports.md](transports.md) |
| [`framework/slotcert`](../framework/slotcert) | The slot's certificate, reloaded and rotated | The rules of [transports.md](transports.md#the-slot-certificate) |
| [`framework/netcode`](../framework/netcode) | A fixed-step ticker, clock offset, input numbers, snapshots, rewinding | Your own |

It is Go only. A server in another language speaks the contract itself.

## A server in one file

Every player's message goes to every player, until they have all left. It reads the port and folder FluxArena's Go
runtime gives it, so `arena deploy --upload` takes it as it is ([deploy.md](deploy.md)).

```go compile
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

type game struct {
	mu      sync.Mutex
	players map[string]*transport.Conn
}

func (g *game) MatchStarted(m *slot.Match) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.players = map[string]*transport.Conn{}
}

func (g *game) MatchEnded(m *slot.Match, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.players {
		_ = c.Send([]byte(`{"type":"ended"}`))
		c.Close()
	}
}

func (g *game) session(ctx context.Context, s *slot.Slot, c *transport.Conn) {
	defer c.Close()
	first, err := c.Receive(ctx)
	if err != nil {
		return
	}
	var join struct{ MatchID, PlayerID, Seat string }
	_ = json.Unmarshal(first.Data, &join)
	m, err := s.Join(ctx, join.MatchID, join.PlayerID, join.Seat) // the agent checks the seat
	if err != nil {
		_ = c.Send([]byte(`{"type":"refused","reason":"` + slot.Reason(err) + `"}`))
		return
	}
	c.Admit()
	_ = c.Send([]byte(`{"type":"joined"}`))
	g.mu.Lock()
	g.players[join.PlayerID] = c
	g.mu.Unlock()
	for {
		msg, err := c.Receive(ctx)
		g.mu.Lock()
		if err != nil {
			if g.players[join.PlayerID] == c { // not back on a new connection
				delete(g.players, join.PlayerID)
				m.Leave(join.PlayerID, "")
			}
			if len(g.players) == 0 {
				m.End("", nil)
			}
			g.mu.Unlock()
			return
		}
		for _, p := range g.players {
			_ = p.Send(msg.Data)
		}
		g.mu.Unlock()
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	env := slot.Env()
	g := &game{}
	s := slot.New(slot.Options{AgentURL: env.AgentURL}, g)
	certs := slotcert.New(slotcert.Options{Dir: filepath.Join(env.Volume, ".arena", "tls")})
	go certs.Watch(ctx)
	l, err := transport.Listen(transport.Options{Port: env.Port(7001), Certs: certs})
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			go g.session(context.Background(), s, c)
		}
	}()
	if err := s.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
```

[`examples/coins`](../examples/coins) is a small whole game to copy and start from: a race for coins, with a winner and
results, in one file. The sample web game ([`examples/web-game/game/game.go`](../examples/web-game/game/game.go)) is a whole game on it: a
tick, a player coming back to their place, late joiners.

## Matches

- `MatchStarted`, then `MatchEnded`, for each match. End one with `Match.End(reason, results)`; the framework ends it
  itself at its longest time (`max_duration`) or when the server is stopped (`server_shutdown`). `Match.SetResults` keeps
  results for those ends.
- **Call `Slot.Join` before a player plays.** Its error is why not: tell the player, and hang up. When the seat can't be
  checked the player is refused, never let in.
- Call `Match.Leave` when a player is gone, unless they are back on a new connection.
- `Slot.Run` returns nil when the process should exit: exit with code 0. Another code counts as a crash.
- Optional: `SeatGiven` hears of late joiners and returning players, `MatchEnding` of the longest time coming near.
- `Options.Matches` above 1 holds several matches at once: match state must then be kept by match ID.

## Messages

| Call | Arrives | For |
| --- | --- | --- |
| `Send` | Once, in order. A player who stops reading is dropped | What must arrive: joined, scored, ended |
| `SendLatest` | In order, but a newer one replaces it while it waits | The state of the game, whole each time |
| `SendUnreliable` | Perhaps, by datagram where the transport has them; else as `SendLatest` | State sent so often that a lost one does not matter |

On WebTransport and TLS a message is one line, so it can't hold a line break: JSON never does. The page must read
datagrams itself to use `SendUnreliable` over WebTransport: the Web SDK's connection reads the stream.

`transport.Options` and `transport.Limits` bound what strangers can do: connections that never join, message size,
silence, a slow reader. The defaults suit a small web game.

## Netcode

Each part works on your own types, in Go and in the browser ([web-sdk.md](web-sdk.md#netcode)).

```go compile
package main

import (
	"context"
	"fmt"

	"github.com/runonflux/arena-oss/framework/netcode"
)

type world struct{ x float64 }

func mix(a, b world, at float64) world { return world{a.x + (b.x-a.x)*at} }

func main() {
	var (
		now   float64
		w     world
		past  = netcode.History[world]{KeepMs: 200}
		ticks = netcode.Ticker{StepMs: 50} // 20 steps a second
	)
	ctx, stop := context.WithCancel(context.Background())
	ticks.Run(ctx, func(skipped int) {
		now += 50 * float64(1+skipped)
		w.x++
		past.Add(now, w)
		if then, ok := past.Rewind(now-75, mix); ok { // the world as a player 75 ms behind saw it
			fmt.Println(then.x)
			stop()
		}
	})
}
```
