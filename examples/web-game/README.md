# Web game

FluxArena's sample web game: players open a page, sign in as guests, are matched, and move dots in a shared field.
The browser connects straight to the game server, by WebTransport when it can and by WebSocket (`ws://`) otherwise,
with no proxy in between. The server is written with FluxArena's Go framework, which
speaks Arena Contract level 1 for it, serves its transports on one port and keeps the slot's TLS certificate; the page
uses the Web SDK, and the test client the Go SDK. Read it as a reference for your own game, with the guides in
[`docs/`](../../docs) ([framework](../../docs/framework.md), [Web SDK](../../docs/web-sdk.md), [game server](../../docs/game-server.md),
[transports](../../docs/transports.md), [player flow](../../docs/player-flow.md), [deploying](../../docs/deploy.md)):

| File | What it holds |
| --- | --- |
| `game/game.go` | The whole server: its match, its players and its rules, on `framework/slot`, `framework/transport` and `framework/slotcert` |
| `wire/wire.go` | The players' protocol |
| `web/` | The page: plain HTML and JavaScript, on the Web SDK, whose modules `make gen` copies to `web/sdk/` |
| `main.go`, `page.go` | The binary: the game server, or with `-page` the page |
| `bot/` | A player without a browser, which finds its match as the page does: for `arena dev`, or beside you on staging |
| `client/` | The test client: a player in Go over either transport, which the conformance suite runs |

## What it shows

| Step | Contract call | Where |
| --- | --- | --- |
| Listen on ports 7001 to 7005, TCP and UDP, on `0.0.0.0` | none: the agent and players come from outside the container | `Run`, by `framework/transport` |
| Declare level 1, and that it holds five matches, to the agent at `AGENT_URL` | `POST /v1/hello` | `framework/slot` |
| Report liveness and the player count; obey drain and restart | `POST /v1/heartbeat` | `framework/slot` |
| Report ready, wait for a match, confirm it | `POST /v1/ready`, `GET /v1/allocation` | `framework/slot`; `newRoom`, which makes the match its own room |
| Admit a player only with a seat the agent accepts | `POST /v1/players/joined` | `join` |
| Move the dots and send the field 20 times a second | none | `step` |
| Report a player who hung up or went silent for 10 s | `POST /v1/players/left` | `session`, `leave` |
| Tell the players of a late joiner or a rejoin (contract 1.2), and give a rejoining player their dot back | `GET /v1/match/seats` | `SeatGiven`, `join` |
| Remove a kicked player: tell them, hang up, take their dot (contract 1.6) | `GET /v1/match/seats` | `PlayerKicked` |
| End the match when everyone left, or by `maxDurationS` after `allocatedAt` | `POST /v1/match/ended` | `leave`; `framework/slot` for the longest time; the room's `Ended` |
| End the match when it is ended from outside (contract 1.7) | `GET /v1/match/seats`, `POST /v1/match/ended` | `framework/slot`; the room's `Ended` |
| Take the next match in memory (`reset`), or exit with code 0 (`exit`, `restart`) | the reply to `match/ended` | `framework/slot` |

## Ports

Five container ports, 7001 to 7005, one for each match the server can hold at once (arena plan P2.11). A server with
fewer, by its build's settings, listens on all five and is given matches on its own. FluxOS publishes every container
port for TCP and for UDP, so the game serves every transport on each:

| Transport | Side | URL a player connects to |
| --- | --- | --- |
| WebTransport (HTTP/3) | UDP | `https://<node ip>:<public port>/play`, the slot certificate pinned by its SHA-256 |
| WebSocket | TCP | `ws://<node ip>:<public port>/play` |
| TLS (`tcp-tls`), for native clients | TCP | `<node ip>:<public port>`, the slot certificate pinned by its SHA-256; one JSON message per line |

WebSocket and TLS share the TCP side: the game reads each connection's first byte, and a TLS handshake record
(`0x16`) is TLS while anything else (`GET /play ...`) goes to the WebSocket server (`framework/transport`).

Players never see 7001: fleet maps each port to a public port per deployment, and a player learns the URLs and the hashes from
its assignment. The game accepts any `Origin`: it sets no cookie and trusts no browser credential, and admits a player
only with a seat the agent accepts.

## The players' protocol

JSON messages, defined in `wire/wire.go`: one per WebSocket text message, or one per line on the one bidirectional
WebTransport stream the player opens. It is this game's own: the contract says nothing about how players talk to a
game, only that the game asks the agent about each player's seat.

| From | Message | Meaning |
| --- | --- | --- |
| player | `{"type":"join","matchId":"m1","playerId":"p1","seat":"<join token>"}` | The first message: join the match with the seat from the assignment |
| game | `{"type":"joined","matchId":"m1","playerId":"p1","width":800,"height":600,"tickHz":20}` | Admitted; the field's size and how many states a second follow |
| game | `{"type":"refused","reason":"bad_signature"}` | Refused, then hung up on: the agent's reason, `no_match` (not this match yet: try again shortly), `agent_unavailable` (try again) or `not_joined` |
| player | `{"type":"input","dx":1,"dy":0}` | The direction held, each from -1 to 1, sent when it changes |
| game | `{"type":"state","tick":42,"dots":[{"id":"p1","x":120.5,"y":80}]}` | Every dot, after each tick |
| player | `{"type":"ping","t":1234.5}` | Any value of the player's clock; also keeps the player in the match (silent for 10 s has left) |
| game | `{"type":"pong","t":1234.5}` | The same `t`: now minus `t` is the round trip |
| game | `{"type":"seat","matchId":"m1","playerId":"p2","rejoin":false}` | A seat was given in the running match: to a late joiner, or with `rejoin` to a player coming back |
| game | `{"type":"kicked","matchId":"m1","reason":"spam"}` | You were removed from the match, with the reason if one was given; the game hangs up |
| game | `{"type":"ended","matchId":"m1","reason":"max_duration"}` | The match is over; the game hangs up |

A player leaves by hanging up. A player who joins again on a new connection (a reloaded page) keeps its seat and its
dot, and the old connection is dropped. A player who left and comes back with the seat Arena gave again (a rejoin)
finds their dot where it was.

## The certificate

WebTransport needs TLS. Each deployment of a game server gets its own certificate, minted by FluxArena: ECDSA P-256,
self-signed, no host name, valid 13 days, so a browser accepts it pinned by its SHA-256
([`serverCertificateHashes`](https://www.w3.org/TR/webtransport/#dom-webtransportoptions-servercertificatehashes)),
which players get in their assignment. The agent writes it to the game's volume:

| File | What |
| --- | --- |
| `/data/.arena/tls/cert.pem` | The certificate, PEM |
| `/data/.arena/tls/key.pem` | Its private key, PEM, mode 0600, owned by the game's user |
| `/data/.arena/tls/cert.next.pem`, `key.next.pem` | The next pair, from day 10 of the current certificate until it is promoted |

The files may appear after the game starts and change while it runs, so the game reads the folder every second and
loads a pair once its certificate and key match (`framework/slotcert`). Rotation: while `cert.next.pem` exists, assignments
carry both hashes and clients accept either. The game serves `cert.pem` until `cert.next.pem` has existed for 24 hours
(longer than any match), then the next pair; at once if `cert.pem` has expired. When the next pair is promoted the
agent rewrites `cert.pem` and removes the `next` files, and the game serves the same certificate from `cert.pem`. No
restart, ever.

WebSocket uses no certificate: `ws://` is plain.

## The page

`web-game -page <address>` serves `web/` and an `arena.json` made from its flags, and runs no game:

```sh
web-game -page :8080 -api https://api.example.com -client-key ck_... [-queue default] [-regions eu,na]
```

`-api` is the FluxArena API's URL, or `:<port>` for the page's own host on that port. The client key is the game's
(`ck_...`), made to ship in game clients. The page (`web/game.js`) then:

1. signs in as a guest: `POST /v1/auth/players/anonymous` with `Authorization: Bearer <client key>` and
   `{"deviceId": "..."}`, a random ID kept for the tab, so two tabs are two players; the answer's `tokens` hold
   `playerId` and `accessToken`;
2. queues a ticket: `POST /v1/matchmaking/tickets` with `Authorization: Bearer <access token>` and
   `{"queue": "default", "players": [{"playerId": "..."}]}`, then reads it, `GET /v1/matchmaking/tickets/<ticketId>`,
   every second until its `state` is `TICKET_STATE_HOST_ASSIGNED`. A region the player picks from `-regions` is sent
   as its only latency, `"latenciesMs": {"eu": 1}`;
3. hands the ticket's `assignment` to the SDK's `join`, which reads the `matchId`, the player's `joinToken` from
   `seats`, and from `transports` the `webtransport` entry (`url`, `certSha256`, and `nextCertSha256` around a
   rotation) and the `ws` entry (`url`);
4. connects by WebTransport, pinned by the hashes, if the browser has it and the page is a secure context (an
   `https://` page or `http://localhost`); otherwise, or when WebTransport does not connect within 4 s, by `ws://`;
5. joins with the seat, retrying while the answer is `no_match`, and plays. It shows the transport and the round trip,
   says when the ticket joined a match in progress (`"joined": "late_join"`) or gave the player their seat back
   (`"rejoin"`), and shows the game's news of other players joining late or coming back.

When the queue has options (a queue with a config), the page shows a picker for those the player chooses and, while
the ticket is `VOTING`, a vote screen for those the match's players vote on, then the decided options; it reads them
and votes through the Web SDK's `Matchmaking` ([`sdk/web`](../../sdk/web)), whose module `make gen` copies to
`web/sdk/matchmaking.js`. A queue with no options (the built-in `default`) shows neither.

`?transport=ws` or `?transport=webtransport` in the page's URL forces one transport.

Browsers allow `ws://` and calls to an `http://` API only from a page that is itself on `http://`; an `https://` page
needs `wss://` and an `https://` API, which this sample does not use.

## Run it locally

Play it in browser tabs, on your own computer ([guide](../../docs/arena-dev.md)):

```sh
bin/arena dev ./examples/web-game --page ./examples/web-game/web --late-join
```

Or let two bots play a match, without a browser:

```sh
bin/arena dev ./examples/web-game --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1
```

To start a game of your own from it: `arena init web-game my-game` ([`templates/web-game`](../../templates/web-game)).

The tests run the game against the conformance kit's mock agent, in-process:

```sh
go test ./examples/web-game/...
```

| Test | What |
| --- | --- |
| `TestWebGame/*` | Seats, the field to every player, a leave, a silent player, the end at `maxDurationS`, the next match, a reconnect, a late seat and a rejoin (contract 1.2), exit |
| `TestWebGameApart` | Five matches at once stay apart: no player gets another match's dots, and one that ends leaves the others playing (`framework/slottest`) |
| `TestWebGameTransports/*` | Go clients pinning the hash play over WebTransport, and over TLS on TCP, each with one over WebSocket in the same match; a wrong hash does not connect |
| `TestCertRotation` | A certificate that appears after the start, the next one served only after its wait, the promoted one |
| `TestPageServes` | The page, its script and `arena.json` |
| `TestRuntimeDefaults` | As server code on a runtime (arena plan P2.8 D10), the ports are those of `ARENA_PORTS` and the volume the folder above `ARENA_DATA_DIR`; as an image, `7001` to `7005` and `/data` |
| `TestPassesConformance` | The game as an image passes the conformance suite at level 1, its test client joining by WebTransport, by WebSocket and by TLS on TCP, once with five matches at a time on five ports; the same image serves the page given `-page` and its flags as arguments (needs Docker) |

## The image

[`images/webgame/`](../../images/webgame) builds the game, `webgame-<version>`, and its test client,
`webgame-client-<version>`, both `FROM scratch` and running as user 65532; `make image-webgame` builds them locally.
The same image runs the game and serves the page: its `ENTRYPOINT` is the binary and it has no `CMD`, so it takes
arguments only, none for the game server on a slot, or `-page :8080 -api <api> -client-key <key> [-queue default]
[-regions <a,b>]` for the page. To run the conformance suite against it:

```sh
make build image-webgame image-mockagent
bin/arena contract test --image arena:webgame-<version> --agent-image arena:mockagent-<version> \
  --ports 7001/both,7002/both,7003/both,7004/both,7005/both --matches 5 --client-image arena:webgame-client-<version>
```

The test client reads `GAME_HOST`, `GAME_PORT`, `MATCH_ID`, `PLAYER_ID`, `SEAT` and `SLOT_CERT_SHA256` from the
suite, and `WEBGAME_TRANSPORT` (`webtransport`, the default, `ws` or `tcp-tls`), which `--client-env WEBGAME_TRANSPORT=ws` sets. The
versions are in `images/webgame/VERSION` and `images/mockagent/VERSION`.
