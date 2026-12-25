# The Go server framework

Write your game's rules; the framework does the rest of a FluxArena server. It is five packages, each usable without the
others:

| Package | What it does | Instead of |
| --- | --- | --- |
| [`framework/slot`](../framework/slot) | The Arena Contract at level 1: hello, heartbeats, matches, seat checks, the end of a match, drains and stops | The steps of [game-server.md](game-server.md) |
| [`framework/transport`](../framework/transport) | Players' connections on the server's ports: WebTransport, WebSocket, TLS, or your own UDP packets | The listeners of [transports.md](transports.md) |
| [`framework/slotcert`](../framework/slotcert) | The slot's certificate, reloaded and rotated | The rules of [transports.md](transports.md#the-slot-certificate) |
| [`framework/slottest`](../framework/slottest) | A test that several matches in one server stay apart | Your own |
| [`framework/netcode`](../framework/netcode) | A fixed-step ticker, clock offset, input numbers, snapshots, rewinding | Your own |

It is Go only. A server in another language speaks the contract itself. Either runs on your own computer with
[`arena dev`](arena-dev.md).

## A server in one file

Every player's message goes to every player of the match, until they have all left. The server plays five matches at
once, each a `room` of its own. It reads the ports and folder FluxArena's Go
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

// room is one match.
type room struct {
	m       *slot.Match
	mu      sync.Mutex
	players map[string]*transport.Conn
}

func newRoom(m *slot.Match) slot.MatchHandler {
	return &room{m: m, players: map[string]*transport.Conn{}}
}

// Ended comes when the match is over, for any reason.
func (r *room) Ended(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.players {
		_ = c.Send([]byte(`{"type":"ended"}`))
		c.Close()
	}
}

// play is a player's visit, from the join to the last message.
func (r *room) play(ctx context.Context, id string, c *transport.Conn) {
	r.enter(id, c)
	defer r.leave(id, c)
	for {
		msg, err := c.Receive(ctx)
		if err != nil {
			return
		}
		r.tell(msg.Data)
	}
}

func (r *room) enter(id string, c *transport.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.players[id] = c
	_ = c.Send([]byte(`{"type":"joined"}`))
}

func (r *room) tell(data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.players {
		_ = p.Send(data)
	}
}

func (r *room) leave(id string, c *transport.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.players[id] != c { // back on a new connection
		return
	}
	delete(r.players, id)
	r.m.Leave(id, "")
	if len(r.players) == 0 {
		r.m.End("", nil)
	}
}

// session is a new connection: it finds its match by the seat.
func session(ctx context.Context, s *slot.Slot, c *transport.Conn) {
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
	m.Do(func() { m.Handler().(*room).play(ctx, join.PlayerID, c) }) // a panic ends this match only
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	env := slot.Env()
	s := slot.NewPerMatch(slot.Options{AgentURL: env.AgentURL}, newRoom)
	certs := slotcert.New(slotcert.Options{Dir: filepath.Join(env.Volume, ".arena", "tls")})
	go certs.Watch(ctx)
	l, err := transport.ListenAll(transport.Options{Certs: certs}, env.Ports(7001, 7002, 7003, 7004, 7005)...)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			go session(context.Background(), s, c)
		}
	}()
	if err := s.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
```

[`examples/coins`](../examples/coins) is a small whole game to copy and start from: a race for coins, with a winner and
results, five races at a time, in one file. The sample web game ([`examples/web-game/game/game.go`](../examples/web-game/game/game.go)) is a whole game on it: a
tick, a player coming back to their place, late joiners.

## Matches

- `NewPerMatch` calls your function for each match, and `Ended` on what it made once the match is over. End one with `Match.End(reason, results)`; the framework ends it
  itself at its longest time (`max_duration`) or when the server is stopped (`server_shutdown`). `Match.SetResults` keeps
  results for those ends.
- **Call `Slot.Join` before a player plays.** Its error is why not: tell the player, and hang up. When the seat can't be
  checked the player is refused, never let in.
- Call `Match.Leave` when a player is gone, unless they are back on a new connection.
- `Slot.Run` returns nil when the process should exit: exit with code 0. Another code counts as a crash.
- Optional methods: `SeatGiven` hears of late joiners and returning players, `Ending` of the longest time coming near.

### Several matches at once

A server made with `slot.NewPerMatch` plays up to five matches at once, each on a port of its own (or [several](#several-ports-for-each-match)), and tells the platform
so. It is given fewer when its build says fewer or has fewer ports; `Options.Matches` lowers it.

- **Keep a match's state in its own value**, never in a package variable or a map all matches share. A player's match is
  `Match.Handler()`, after `Slot.Join`.
- **Serve every port**: `transport.ListenAll` with `Env().Ports(...)`, the ports your build declares. A player may come in
  on any of them; the seat says which match is theirs.
- **A panic ends its match only**, with the reason `crashed`, when it comes in a call from the framework or inside
  `Match.Do`. Go ends the whole process, and every match, for a panic in a goroutine you start yourself: give such a
  goroutine's work to `Match.Do` too, as in `go m.Do(room.tick)`. Unlock with `defer`: a lock a panic leaves held stops
  the match's `Ended`, which is then given up on.
- **Log with `Match.Log()`**, which names the match on each line.

### Several ports for each match

A build can give each match more than one port, in the build's order: ports 7001 to 7004 with 2 ports per match are two
matches, on 7001 and 7002, and on 7003 and 7004. Name them in the build, such as `game` and `query`. Listen on all of them
as above, set `slot.Options.Listener` to that listener, and take a match's own port where its match starts:

```go
func (r *room) queries(ctx context.Context) {
	l, err := r.m.Listener("query")
	if err != nil {
		return // the build gives a match no such port, or the match is over
	}
	for {
		c, err := l.Accept(ctx)
		if err != nil {
			return // transport.ErrClosed once the match is over
		}
		go r.answer(c)
	}
}
```

- **`Match.Listener` answers this match's port only.** No other match gets its connections, and the server's own `Accept`
  no longer does while the match has the port.
- **The port is no proof of who connects.** Check a player's seat with `Slot.Join` on whichever port they come in.
- `Match.PortNamed("query")` is the port's number, for a protocol you listen for yourself.
- In your test, `slottest.Game.Ports` names the ports of each match: `[]string{"game", "query"}`.

`slot.New` with one `Handler` for the whole server is the other form (`MatchStarted`, `MatchEnded`), and plays one match
unless `Options.Matches` says more: its state must then be kept by match ID. It does not contain panics by itself.

### Test that matches stay apart

FluxArena checks what your server tells the platform, not what it tells its players: only your own test sees match A's
state sent to match B. [`framework/slottest`](../framework/slottest) runs your server with five matches of two players
each, over real connections, plays one to its end while the others wait, then the rest together. It fails when a message
or a result names another match or its players, and when a match ends with another.

```go compile
package game

import (
	"context"
	"testing"

	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slottest"
)

func run(ctx context.Context, env slot.Environment) error { return nil } // what your main does

func TestMatchesStayApart(t *testing.T) {
	slottest.Isolated(t, slottest.Game{
		Run: run,
		Play: func(p *slottest.Player, msg []byte) { // answer what the server sent, so the match ends
			p.Send([]byte(`{"type":"move","x":1,"y":2}`))
		},
	})
}
```

A player that waits is silent, and `transport` hangs up on one silent for 10 seconds: have `Game.Wait` send what your
clients send to stay connected.

State that names no player, such as where the ball is, can be shared unseen: list such values with `Game.Own`, and one
seen in two matches fails the test too.

## Messages

| Call | Arrives | For |
| --- | --- | --- |
| `Send` | Once, in order. A player who stops reading is dropped | What must arrive: joined, scored, ended |
| `SendLatest` | In order, but a newer one replaces it while it waits | The state of the game, whole each time |
| `SendUnreliable` | Perhaps, by datagram where the transport has them; else as `SendLatest` | State sent so often that a lost one does not matter |

On WebTransport and TLS a message is one line, so it can't hold a line break: JSON never does. The page must read
datagrams itself to use `SendUnreliable` over WebTransport: the Web SDK's connection reads the stream.

**Keep receiving when `Send` is refused.** `Send` fails as soon as the other side hung up, but what it sent before, such
as a match's result, is still to be read: call `Receive` until it returns an error. `Receive` gives the waiting messages
first, then the error.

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
