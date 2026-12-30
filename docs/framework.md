# The Go server framework

Write your game's rules; the framework does the rest of a FluxArena server. It is six packages, each usable without the
others:

| Package | What it does | Instead of |
| --- | --- | --- |
| [`framework/slot`](../framework/slot) | The Arena Contract at level 1: hello, heartbeats, matches, seat checks, the end of a match, drains and stops | The steps of [game-server.md](game-server.md) |
| [`framework/transport`](../framework/transport) | Players' connections on the server's ports: WebTransport, WebSocket, TLS, or your own UDP packets | The listeners of [transports.md](transports.md) |
| [`framework/slotcert`](../framework/slotcert) | The slot's certificate, reloaded and rotated | The rules of [transports.md](transports.md#the-slot-certificate) |
| [`framework/slottest`](../framework/slottest) | A test that several matches in one server stay apart | Your own |
| [`framework/netcode`](../framework/netcode) | A fixed-step ticker, clock offset, input numbers, snapshots, rewinding | Your own |
| [`framework/match`](../framework/match) | [Parts for a match](#parts-for-a-match): places shared by people and AI players, a countdown, a vote, checks against cheats | Your own |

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

**`arena init web-game <folder>`** makes a small browser game on the framework to start from
([how](ai-agents.md#2-make-the-server)). [`examples/coins`](../examples/coins) is a small whole game to copy and start from: a race for coins, with a winner and
results, five races at a time, in one file. [`examples/planes`](../examples/planes) comes next: a small air battle with AI
planes that people take over, a countdown, a vote to fly again, and checks on what clients say. The sample web game ([`examples/web-game/game/game.go`](../examples/web-game/game/game.go)) is a whole game on it: a
tick, a player coming back to their place, late joiners.

## Matches

- `NewPerMatch` calls your function for each match, and `Ended` on what it made once the match is over. End one with `Match.End(reason, results)`; the framework ends it
  itself at its longest time (`max_duration`), when somebody ends it from outside (`ended_by_request`) or when the server is stopped (`server_shutdown`). `Match.SetResults` keeps
  results for those ends. Give them the form of [game-server.md](game-server.md#results), and they count on leaderboards.
- **Call `Slot.Join` before a player plays.** Its error is why not: tell the player, and hang up. When the seat can't be
  checked the player is refused, never let in.
- Call `Match.Leave` when a player is gone, unless they are back on a new connection.
- `Slot.Run` returns nil when the process should exit: exit with code 0. Another code counts as a crash.
- Optional methods: `SeatGiven` hears of late joiners and returning players, `Ending` of the longest time coming near.

### Kicked players

You or your backend can kick a player from a running match ([how](game-server.md#kicked-players)). `Slot.Join` refuses them from
then on by itself. To remove one who is connected, set `slot.Options.Kicks` and give your match this method:

```go
func (r *room) PlayerKicked(id, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.players[id]; c != nil {
		_ = c.Send([]byte(`{"type":"kicked"}`))
		c.Close()
		delete(r.players, id)
	}
}
```

- **They may not be connected.** Forget what you keep for their return too.
- **They may be on their way in.** Where you add a player to your state, under the same lock, turn them away if
  `Match.Kicked(id)` says so.
- `reason` is what whoever kicked them wrote, and may be empty. Show it only if your players should read it.
- The framework reports them as gone; call `Match.Leave` for them or not. End the match if nobody is left.
- Without `Kicks` a connected player stays until they leave, and the console says so.

### Matches ended from outside

You or your backend can end one running match ([how](game-server.md#matches-ended-from-outside)). There is nothing to write: the
match ends like any other, and `Ended` is called with `slot.EndedByRequest`. The process's other matches play on.

To keep a score for a match that ends this way, call `Match.SetResults` during the match, or in `Ended`.

A server built with an older version of the framework can't end one match. Build again to get it.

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

### Voice and text

Players can talk and write beside your game ([Web SDK](web-sdk.md#voice)). The match's queue or lobby says whom they reach, and your
server has nothing to do. To change it while the match is played:

```go
// The round is over: everyone may talk to everyone. slot.Team is a player's own team, slot.Off nobody.
err := r.m.Comms(ctx, slot.All, slot.All)
```

It holds for everyone in the match, also those who connect later. Voice and Chat must be enabled in the console, or they stay off.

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
silence, a slow reader, a flood. The defaults suit a small web game.

**A player may send 300 messages a second** (`Limits.PerSecond`), and ten seconds' worth at once after a gap in the network.
One more ends their connection, before your game reads it; over plain UDP the message is only dropped. Our sample games'
clients send at most 43 a second. Raise it if yours send more, or set it below 0 for no limit.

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

## Parts for a match

[`framework/match`](../framework/match) has what many games need around their play. Take the parts you want: each is a plain
value that you keep in your match, guard with its lock, and use with your own messages. None sends anything or reads a clock:
you give the time, in milliseconds, so your tests need not wait.

```go compile
package main

import (
	"fmt"
	"math/rand/v2"

	"github.com/runonflux/arena-oss/framework/match"
)

type plane struct{ score int } // what your game keeps of a place, whoever plays it

func main() {
	seats := match.NewSeats[plane](4)
	count := match.Countdown{Need: 1, All: 4, WaitMs: 15_000, ShortMs: 3_000}
	seats.Enter("ann")

	now := 0.0
	for ; ; now += 1000 { // your tick, here a slow one
		phase, left := count.Tick(now, seats.People(), 0) // 0 people said they are ready
		if phase == match.Started {
			break
		}
		fmt.Println("starts in", left)
	}
	for _, ai := range seats.Fill() { // AI players take the free places
		ai.State = plane{}
	}

	bob, how := seats.Enter("bob") // comes late: plays on where the AI player was, with its score
	fmt.Println(bob.N, how == match.TookOver)
	seats.Leave("bob") // the AI player goes on, and bob gets the same place back
	bob, how = seats.Enter("bob")
	fmt.Println(bob.N, how == match.Back)

	vote := match.Vote[string]{Choices: []string{"hills", "sea"}, EndMs: now + 10_000, Dice: rand.IntN}
	vote.Cast("ann", "sea")
	vote.Cast("bob", "sea")
	if next, over := vote.Tick(now, seats.People()); over {
		fmt.Println("next:", next)
	}
}
```

### Places for people and AI players

`Seats` has a fixed number of places, each a person's, an AI player's or nobody's. The AI player is yours: FluxArena neither
counts it nor gives it a seat, and `Seats` only says which places it plays.

- **`Enter`** gives a person their own place, else a free one, else an AI player's, and says which: `New` (set its `State`),
  `TookOver`, `Back`. `Full` means people have them all: refuse the player. The platform should not send them: give
  `Seats` as many places as a match of your queue has players at most.
- **`Leave`** gives the place to an AI player and keeps it for the person. Keep it for your queue's rejoin window, then
  call `Release`. A place that is kept goes last to others, but it does go, when no other is left. Who comes back then gets
  another AI player's.
- **`Remove`** empties a place: for one who leaves before the start, or when your game has no AI players.
- **End the match when `People()` is 0.** Else AI players hold a server for nobody.

### A countdown

`Countdown` counts once `Need` people are there, for `WaitMs`. All of them there, or all ready, shortens it to `ShortMs`.
Too few left stops it. Show the seconds `Tick` answers. `Reset` it for another round.

### A vote

`Vote` is a question to the people in a match: a rematch, the next map. Each has one vote and may change it. It is over at
`EndMs`, or as soon as those who have not voted can't change the outcome. Call `Leave` for one who leaves. `Dice` settles a
tie; without it the first of `Choices` wins, so list first what happens when nobody cares.

**To choose the map or mode of a match that has no server yet, use the queue's vote** ([player-flow.md](player-flow.md)): the
server then starts with the answer.

### Checks against cheats

**First: let the server move the players.** In [`examples/coins`](../examples/coins) a client only says where it wants to go. It
can't go faster, whatever it sends, and the game needs no check. Do that if you can.

A fast game may have to believe its clients, so that a player's own moves show at once. Then check what they say:

```go
at, ok := p.moves.Move(now, match.Point{X: m.X, Y: m.Y}) // match.Mover{Speed: 26}, for a game's 25 a second
p.x, p.y = at.X, at.Y                                     // there, or as far as they can have come
if !ok {
	p.placed++
	send(p.c, placed{N: p.placed, X: at.X, Y: at.Y}) // the client goes on from here
}
if p.shots.Allow(now) { // match.Rate{PerSecond: 4}
	fire(p)
}
```

- **They tell, and you decide.** Ignore the action, or put the player back. Do not throw a player out for one: a bad network
  looks like a cheat now and then.
- **`Mover` counts time, not messages.** Moves that the network held back and delivers at once pass. `LagMs` is how
  unevenly they may arrive.
- **Give `Mover` a few percent more than your game's speed.** Clocks differ a little.
- **`Mover.Place` is for your own moves**: a start, a respawn, a door. Not for the place `Move` answered.
- **Number the places you set**, and have the client send the last number back with each move. Ignore moves with an older
  number: they were sent before the client heard. [`examples/planes/sky.go`](../examples/planes/sky.go) does it.
- `Rate`'s `Burst` lets the shots of a short gap through.
