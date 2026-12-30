# Your game server on FluxArena

What a game server sees when FluxArena runs it: the container it runs in, its ports, the agent beside it and the
Arena Contract calls it makes, and the files on its volume. The sample web game
([`examples/web-game`](../examples/web-game)) does every step below. A Go server gets them from the framework
([framework.md](framework.md)); read on to write one in another language, or to know what it does.

Related: [transports.md](transports.md) (how players reach the game, the certificate), [player-flow.md](player-flow.md)
(how a player gets from your page to your server), [deploy.md](deploy.md) (sending your server as code or an image, and releasing it).

## Where it runs

Each server, a *slot*, is a Flux app with two containers, your game's and ours, on the app's own network:

| Container | What | Name on the network |
| --- | --- | --- |
| `game` | Your image, run as it is: its `ENTRYPOINT` and `CMD`, its `USER`, no arguments added | `fluxgame_<app>` |
| `agent` | FluxArena's agent: it talks to FluxArena, hands your game its matches and checks players' seats | `fluxagent_<app>` |

Your game gets one environment variable that matters: `AGENT_URL`, the agent's API (`http://fluxagent_<app>:7070`).

Read it, use it as it is, path and all, and never write the address into your code: on a server shared with another game it
ends in a path that is your game's alone (`http://fluxagent_<app>:7071/t/3f…`), and the contract's calls go below it. A build may ask for **two game containers per server** (its
*game containers per server*, if your plan allows it): `game` and `game2`, each with your image, its own CPU, memory, `/data`,
public ports, `SLOT_SECRET` and `AGENT_URL` (`http://fluxagent_<app>:7071` for the second), and up to *matches per server*
matches of its own. Your code does nothing for it. One container's crash ends its own matches alone, but the server moves,
updates and stops as a whole; and a container that fills the disk outside `/data` takes the other down with it.
The other container may also be another studio's: [A server shared with another game](#a-server-shared-with-another-game).

**No variable names the data folder.** Your game's volume is mounted at **`/data`** (FluxArena's slot setting
`spec.gameData`), and nothing in the environment says so: hard-code `/data`, or take it as a flag defaulting to `/data`
as the sample does (`main.go`, `-data`).

## Ports

Your build declares 1 to 5 container ports (7001 if you declare none). For each one, FluxArena takes a public port on
the node and FluxOS maps it to yours, **for TCP and for UDP alike**. So one container port can serve a UDP protocol
and a TCP protocol at once; the sample serves WebTransport on UDP 7001, and WebSocket and TLS on TCP 7001.

- Listen on every interface (`0.0.0.0` or `::`), never `127.0.0.1`: the agent and the players come from outside your
  container.
- A server may hold several matches at once, each on a port of its own (level 1 and up). It takes the lowest of your
  build's *matches per server*, its ports, and the `matches` your hello gives (contract 1.3); without `matches`, your
  game sets no limit of its own. If your process can only hold one match, say `"matches":1`.
  FluxArena's check of such a build gives it that many matches at once, one on each port, and it must pass (item 12): all
  are confirmed, each heartbeat lists the ones being played, each ends under its own ID and when its own time is up, the
  same process takes the next one, and every port still answers.
- A match may have several ports, such as game and query: the build's *ports per match* groups its ports in their order, and
  the match context lists the match's own in `ports` (contract 1.4), each with its `name`, `port`, `containerPort` and
  `protocol`. Listen on every port of the build, and answer on each only for the match that has it now. A server holds at
  most as many matches as it has whole groups.
- Players never see your container port. Each deployment gets other public ports, and a player learns the one of its
  match from its assignment. The match context tells your game both: `port` (public) and `containerPort` (yours).
- Every port must be listening soon after the container starts; the conformance suite allows 60 s.

## The Arena Contract

The agent's API is HTTP/1.1 with JSON bodies at `AGENT_URL` + `/v1`, specified in
[`contract/openapi/agent.yaml`](../contract/openapi/agent.yaml); [`contract/agentapi`](../contract/agentapi) is its Go
client, and TypeScript and C# clients sit beside it. It asks for no credentials of yours: only your app's network reaches it,
and on a shared server it answers your container alone, below the path in your `AGENT_URL`.

A game picks a level. **Level 0** makes no calls at all: it listens on its ports, and the agent runs it by probing
them and through files on the volume (below); after each match it exits and FluxOS starts it again. **Level 1** makes
the calls below, and gets seat checks, accurate player counts, a watchdog and in-memory resets between matches. The
sample is level 1:

| Step | Call | When | In [`framework/slot`](../framework/slot/slot.go) |
| --- | --- | --- | --- |
| 1. Listen | none | On start, before anything else | `Listen` ([`framework/transport`](../framework/transport)) |
| 2. Hello | `POST /v1/hello` `{"contract":"1.7","level":1,"matches":1}` | Within 60 s of the agent's start, or the agent runs your game at level 0. Retry while the agent is not up yet: it may start after your game | `hello` |
| 3. Heartbeats | `POST /v1/heartbeat` `{"matches":[{"matchId":"...","players":2}]}` (the list may be empty) | Every `heartbeatMs` of the hello reply (5 s). Three missed while you hold a match trip the watchdog: the match ends and the game is asked to restart. The reply carries `drain` (take no more matches) and `restart` (exit 0 once the match ends) | `heartbeats` |
| 4. Ready | `POST /v1/ready` `{}` | Once you can take a match | `Run` |
| 5. Wait for a match | `GET /v1/allocation?wait=30` | A long poll: `200` with the match context, or `204`: call again at once | `take` |
| 6. Confirm it | `POST /v1/ready` `{"matchId":"..."}` | Within 30 s of getting it | `take` |
| 7. Check each player's seat | `POST /v1/players/joined` `{"matchId","playerId","seat"}` | When a player connects and says who it is. Admit it only on `{"ok":true}`; otherwise `reason` says why (`bad_signature`, `expired`, `wrong_match`, `wrong_player`, `unknown_key`, `kicked`) | `Join` |
| 8. Report leavers | `POST /v1/players/left` `{"matchId","playerId","reason"}` | When a player hangs up or goes silent. Arena keeps the seat for the queue's rejoin window | `Leave` |
| 8a. Seats after the start (1.2) | `GET /v1/match/seats?matchId=...&after=N&wait=30` | Optional: a long poll during the match, `200` with the seats given since `after` and `next` (call again with `after=next`), `204` when none came, `404` once the match is over | `seats` |
| 9. End the match | `POST /v1/match/ended` `{"matchId","reason","durationS","results"}` | When the game is over, and **never later than `maxDurationS` after `allocatedAt`** | `play` |
| 10. Next | the reply's `next` | `reset`: take the next match in memory (back to step 5); `exit` or `restart`: exit with code 0, and FluxOS starts the container again | `Run` |

### Results

`results` is what FluxArena keeps of a match, for [leaderboards](web-sdk.md#leaderboards) and the players' lists of matches. It
reads this form:

```json
{
  "players": [
    {"playerId": "p_a", "place": 1, "score": 12},
    {"playerId": "p_b", "place": 2, "score": 7.5}
  ],
  "data": {"map": "harbor", "rounds": 3}
}
```

- `place` (from 1; two may share one), `score` and `team` are each optional. A leaderboard of wins counts each `place` of 1.
- Name only players of the match, each once. AI players have no ID there: put them in `data`.
- `data` is your own, in any shape. So is a result without any of these keys. Neither is counted anywhere.
- A result with another key beside these, or with a score that is no number, is kept as data only and **counts for nobody**. One that names a player who was not in the match is refused whole.

**When the agent restarts** (contract 1.1). The agent runs in its own container, which FluxOS may restart while your
game plays, or which may crash. For a few seconds its API refuses connections or drops a call in flight; then it is
back with the matches it held, and keeps those your next heartbeat lists. To keep your players' match through it:
retry a call that did not reach the agent (the long poll too) instead of exiting; keep sending heartbeats; list a match
in them until `match/ended` for it has been answered; and never say hello again in the same process, since a hello
means a new process, whose predecessor's matches are over (`game_restarted`). A match the agent held that your
heartbeat does not list ends with reason `agent_restarted`. A level 0 game needs nothing: the agent reads its files
again. `arena contract test` checks this as advice, by restarting the agent during a match; the sample does all four.

The match context (`GET /v1/allocation`, also written to `.arena/match.json`) holds what a match needs: `matchId`,
`players` (each `playerId` with its `seat`, and `team`, `partyId`, `attrs` when the matchmaker set them), `port`,
`containerPort`, `ports` (contract 1.4: all the match's ports by name, the first of them `port`), `allocatedAt`, `maxDurationS`, `region`, `config` (the matchmaker's payload, as is) and `seq`, which
grows with every allocation, so a game that resets in memory tells a new match from one it already read.

**Seats after the start** (contract 1.2). A queue with late join gives seats in a running match to players who queued
after it started, while it has room, and a queue with a rejoin window gives a player who left a fresh join token for
the seat they hold. The agent admits these players by their seats at `players/joined` like any other, so a game that
never reads them keeps working. To know who is coming, with their `team`, `partyId` and `attrs` (to put a late joiner
on a team, or to keep a rejoining player's place), long-poll `GET /v1/match/seats`: each entry is
`{"player": {...}, "rejoin": false, "at": "..."}`, where `player` has the shape of the match context's players and
`rejoin` is true for a player who held the seat already. `arena contract test` checks it as advice (item 11), by giving
a seat during a match and watching for its read. The sample shows each late joiner and rejoin.

**A match with nobody in it** is ended by the agent, after 5 minutes unless FluxArena has set another time, with the reason
`empty`: nobody plays it and nobody is billed for it. Who is in it is what your game says: the `players` of its heartbeats,
or, in a game that has never counted any, the seats checked at `players/joined` whose players it has not reported as left. So
count your players, or report who leaves; a game that has done neither is left alone. `GET /v1/match/seats` answers `404` once
the match is over: drop it then, and stop listing it, or its port stays taken and the agent asks your game to restart.
[`framework/slot`](../framework/slot/slot.go) does this for you (`MatchEnded` with `slot.Empty`).

The seat is the player's join token from its assignment ([player-flow.md](player-flow.md)). A player shows it to your
game over your own protocol, however you like; your game passes it to `players/joined` and never checks it itself.
The players' protocol is entirely yours: the contract only hears who joined, who left and when the match ended.

### Kicked players

You kick a player from a running match in the console, with the MCP tool `kick_player`, or from your backend with a server key:

```bash
curl -X POST "$ARENA_API/v1/allocations/m_.../kick" -H "Authorization: Bearer $ARENA_SERVER_KEY" \
  -H 'Content-Type: application/json' -d '{"playerId":"p_...","reason":"cheating"}'
```

From then on `players/joined` refuses them with `kicked`, they get no seat in this match again, and their voice and text there end.
The kick lasts until the match is over: it is no ban, and they may queue for another match.

**Only your game can hang up on a player who is connected.** It hears of a kick in one of two ways (contract 1.6):

- **Level 1:** say `"contract":"1.6"` or later in the hello, and long-poll `GET /v1/match/seats`. A kick is an entry with `"kicked": true`,
  the player's ID and, if one was given, a `reason`. It is no seat: remove the player, and report `players/left` with the reason
  `kicked`.
- **Level 2:** declare `kick` and `rooms`. The agent finds the match's room in `GET /v1/rooms` by its `matchId`, and calls
  `POST /v1/rooms/{roomId}/kick` on your control API. Answer `204` also for a player who is not there.

The answer to whoever kicked says whether your game was told, and why not. A game that says neither keeps the player connected until
they leave. In the Go framework it is [one method](framework.md#kicked-players). `arena contract test` checks it as advice (item 13).

### Matches ended from outside

You end one running match in the console, with the MCP tool `end_match`, or from your backend with a server key
(`DELETE $ARENA_API/v1/allocations/{matchId}`). The server's other matches play on. What happens to the match depends on your game:

- **It can end one match** (contract 1.7). It is asked to, ends the match with its results so far, and goes on with the others. There
  are two ways:
  - **Level 1:** declare the capability `match.end` in the hello, and long-poll `GET /v1/match/seats`. The answer then has
    `"end": {"reason": "ended_by_request", "at": "..."}`. End the match now, and report `match/ended` with that `reason`.
    `next` counts the end too, so pass it back as `after` as always.
  - **Level 2:** declare `rooms`. The agent finds the match's room in `GET /v1/rooms` by its `matchId`, and calls
    `POST /v1/rooms/{roomId}/end` on your control API with `{"reason": "ended_by_request"}`. Answer `202`, then end the match as above.
- **It can't.** Its container is started again, which ends the match. While your game has other matches in it, the request is refused
  with `match_not_alone`, and nothing happens. This is also how a level 0 game's match ends.

Your game has 30 seconds, unless FluxArena has set another time. Then the agent ends the match for you, without results. If your
heartbeats go on listing it, the game gets no new match, and is started again once it holds no other.

Players get no more seats in a match that is to end. In the Go framework all this is
[done for you](framework.md#matches-ended-from-outside).

## The volume

Your game owns `/data`. FluxArena uses three things in it:

| Path | Who writes it | What |
| --- | --- | --- |
| `/data/.arena/` | The agent, owned by your image's user | The contract's files, below |
| `/data/logs/` | Your game | Log files: the agent reads them and sends their lines to FluxArena (or send lines with `POST /v1/logs`) |
| `/data/crash/` | Your game | Crash dumps: the agent reports each one; it never uploads them |

The files of `/data/.arena/`:

| File | Mode | What |
| --- | --- | --- |
| `match.json` | 0644 | The current match context, removed when the match ends: how a level 0 game learns its match |
| `secret` | 0600 | The slot secret, for level 2's control API; a level 1 game does not need it |
| `tls/cert.pem`, `tls/key.pem` | 0600 | The slot certificate and its key ([transports.md](transports.md#the-slot-certificate)) |
| `tls/cert.next.pem`, `tls/key.next.pem` | 0600 | The next certificate and key, from day 10 of the current one until it is promoted |
| `drain`, `restart` | 0644 | Present while the slot drains, or asks the game to restart (the files' form of the heartbeat's flags) |
| `ready` | yours | A level 0 game whose build says so writes it when it can take a match |
| `ended` | yours | A level 0 game writes it to end its match, optionally with its results as JSON |

Every file the agent writes appears **after** your game may have started, and changes while it runs: read them
when you need them, or watch the folder, and never assume they exist at start. The agent writes each file through a
temporary file and a rename, so a single file is never half-written; but it writes **one file at a time**, so two
files that belong together (a certificate and its key) can briefly disagree. See
[transports.md](transports.md#the-slot-certificate).

## The user

Run as a non-root user: `USER 65532:65532` in a `FROM scratch` image works, as the sample's does. The agent gives
`/data/.arena` and its files to your image's user, so the game reads its certificate (mode 0600) as that user. A
named user must be in the image's `/etc/passwd`; a numeric one needs nothing.

## Server code on a runtime (no image of your own)

A build may instead be a **code bundle** run on FluxArena's runtime image, a Go server or any
Linux program (`runtime`, before it `runtime-go`; arena plan P2.8): the `game`
container is then the runtime, whose launcher runs your server as an unprivileged user drawn for the slot, under a
sandbox. What your code may rely on there is the launcher's process contract
([`launcher/README.md`](../launcher/README.md#what-your-server-finds-on-a-runtime-the-process-contract)). Two
differences from an image of your own: your code is at `/data/.arena/code/<sha256>/` (read-only to it), and
`/data/.arena/` and its folders stay root's, with only the files the agent writes given to your user; so your server
does not write `ready` or `ended`: it speaks the agent API (level 1 or higher), or, at level 0, it exits with code 0 when its
match is over, which ends the match with the reason `exited`, and is started again for the next one. A level 0 server is
Ready when each of its ports answers, and gets no `restart` file: it is stopped with SIGTERM when it is to start again. `ARENA_PORTS` lists the ports your build declares. A new version is fetched, checked and
started by the agent only between matches; until it runs, the slot takes no match.

A server in another language than Go does the same calls: [`examples/dotnet-server`](../examples/dotnet-server) is a whole one in
C#. What it must be to run, and how to pack it: [deploy.md](deploy.md#a-native-linux-server).

## A server shared with another game

FluxArena may give the two containers of a server to two games, also of two studios (servers on the runtime only; an image of
your own has its server to itself). Your code changes nothing for it, if it keeps to this page. What is yours alone: your
container with its processes and files, its share of CPU and memory, its volume, its secret, certificate and launcher key, its
agent API, its logs, and its rooms for voice and text. A release, a restart or a crash of one game leaves the other's matches
alone.

What the two share, and what you do about it:

- **The network between the containers.** The other game can connect to every port yours listens on, published or not. Trust
  nobody by address: check a player's seat, and `Authorization: Bearer <slot secret>` on the control API. Do not open debug
  or admin ports.
- **TCP ports.** Listen on the ports of `ARENA_PORTS`, and for the control API (level 2) on `7071`, its default. Any other
  TCP port is refused there (`EACCES`), as is port 0, which asks the system for one. The node's kernel must be 6.7 or later for it;
  on an older one nothing is refused. UDP and connections out are not limited.
- **The network's bandwidth, and the processor's caches and memory bandwidth.** A heavy neighbour can cost your game some of
  them. The traffic of each container is counted.

## Test it on your machine

The conformance suite runs your image the way a slot does, beside a mock agent in Docker, plays matches and says which
level it passes:

```sh
make build image-mockagent
bin/arena contract test --image <your image> --agent-image arena:mockagent-<version> --ports 7001/both \
  --client-image <your test client image>
```

`--ports` lists your container ports with `udp`, `tcp` or `both`. With `--matches <n>`, up to one for each port, the
suite also gives your game that many matches at once and checks that it keeps them apart (item 12). For a build with several
ports for each match add `--ports-per-match <n>`, and name the ports: `--ports 7001/udp:game,7002/udp:query`. The test client is an image of your own that joins
as one player (the suite runs it with a good seat and with a bad one), with `GAME_HOST`, `GAME_PORT`, `MATCH_ID`,
`PLAYER_ID`, `SEAT` and `SLOT_CERT_SHA256` set: the sample's is
[`examples/web-game/client`](../examples/web-game/client). `go test ./examples/web-game -run TestPassesConformance -v`
runs the sample through the suite.
