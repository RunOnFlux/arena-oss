# Your game on your own computer: `arena dev`

`arena dev` builds and runs your game's server, stands in for FluxArena, and opens players in browser tabs. No account, no
upload, no release, no Docker, no cost. Save a file, and the next match plays the change.

```sh
bin/arena dev . --page page
```

- **No game yet?** `arena init web-game my-game` makes a small one to start from, with a page and a bot:
  [ai-agents.md](ai-agents.md#2-make-the-server) goes from an empty folder to a match.
- **What was run:** all of it on Linux. On Windows Server, a match of two bots and the tests; its pages in a browser there not yet.
  It is written for macOS too and compiled for it, but **nobody has run it there yet**. Tell us what breaks.

## What it does

1. **Builds** the Go package in the folder for this computer, and runs it as on a server of FluxArena: with `AGENT_URL`,
   `ARENA_PORTS`, `ARENA_DATA_DIR` and a data folder, which is deleted at the end. Anything that is not Go starts with
   `--cmd "<command>"`, run in the folder.
2. **Answers the calls of [player-flow.md](player-flow.md)** at `http://localhost:8787`: sign in, queue, wait, cancel, a player's
   [saves](web-sdk.md#saves), [keys](web-sdk.md#keys), [live config](web-sdk.md#live-config), [leaderboards](web-sdk.md#leaderboards), [lobbies](web-sdk.md#lobbies) and [chat](web-sdk.md#chat). It gives the server its matches and checks each player's seat, as the agent does.
3. **Shows a page** at the same address: what the server does, its log, the matches and their results, and *Add a player*.
4. **Builds again** when a file changes. A match in play ends with *replaced by the new version*. When the build fails, the
   server before goes on and the page shows why. `--no-watch` turns it off.

Everything listens on this computer only, and stops with `arena dev` (Ctrl+C), even when it is killed. The client key and the
seats are made up: they work nowhere else.

## Your page

With `--page <folder>`, each player opens your own page, its `index.html`, at an address of its own: `http://p1.localhost:8787`,
`http://p2.localhost:8787` and on. A browser keeps what a page stores by address, so **two tabs are two players**. The same
address twice is one player.

Your page asks `/arena.json` where to play:

```js
import { Auth, Matchmaking, join } from "./sdk/index.js";

const game = await (await fetch("/arena.json")).json(); // {"api": "…", "clientKey": "ck_…", "queue": "default"}
const auth = new Auth(game);
const { playerId } = await auth.signIn();
const matchmaking = new Matchmaking({ api: game.api, token: () => auth.token() });
const ticket = await matchmaking.createTicket(game.queue, [{ playerId }]);
```

`arena dev` answers `/arena.json` itself. On your own site, put a file of that name there with your game's API address and
client key, and the page needs no change.

**The SDK's files** are in your page's folder: `arena init` puts them there, or copy [`examples/coins/page/sdk`](../examples/coins/page/sdk), files with no
dependency (a page without voice, lobbies and chat can leave out `voice.js`, `lobbies.js`, `chat.js` and `live.js`). The SDK is not on npm yet. A page made with a bundler works too: give `--page` the folder it builds, or let it run
on its own port and read `http://localhost:8787/arena.json`, which every page on `localhost` may.

A native game needs no `--page`: it reads the same `/arena.json`, or the first line of `--json`.

## Matches

| Flag | A match starts |
| --- | --- |
| `--players 2` | At once, with this many players. 2 when not given |
| `--min-players 2 --start-after 10s` | With fewer, once the first has waited this long |
| `--late-join`, `--max-players 8` | And later players join it while it runs, up to so many in all |

Any queue name works, and each queue forms its own matches. Players' `attrs` and `options` reach your server. A player who left
gets their seat back when they queue again within two minutes.

**Saves** are kept until `arena dev` ends, with the limits a game starts with. A page left open across a restart finds none, and
starts at `expectedVersion` 0 again.

**Keys** ([Web SDK](web-sdk.md#keys)) are kept the same way. **Live config** ([Web SDK](web-sdk.md#live-config)) is a file you name,
`--live-config config.json`: change it while the game runs, and clients get it within seconds. Without the flag it is empty.

**Leaderboards** are those you name, empty at each start: `--leaderboard wins:sum:match_wins:weekly` is a name, an order
(`highest`, `lowest`, `sum`), where scores come from (`match_score`, `match_wins`, `player`) and a reset (`never`, `weekly`,
`monthly`). Only the name is needed: the rest is `highest`, `match_score` and `never`. Repeat it for several. A match's
[results](game-server.md#results) count on them as on staging; when they are not in the form that counts, the server's log
says why. On staging a leaderboard is made once, in the console or by your AI agent.

**Voice and text:** `--voice team --text all` lets the players of a match talk and write ([Web SDK](web-sdk.md#voice)), as `comms` in
a queue's config does on staging. Both are off when not given, and your server may change them
([framework](framework.md#voice-and-text)). A match has no teams here, so `team` reaches everyone; there is no word filter.

**Lobbies** ([Web SDK](web-sdk.md#lobbies)) start on the same server, whatever `--players` says. **Chat**
([Web SDK](web-sdk.md#chat)) has parties, direct messages and the live connection, without a word filter; messages are kept until
`arena dev` ends, and a report is checked and thrown away.

**What only staging plays:** tickets of several players, votes, teams, ratings and rules, a queue's own options, webhooks, your
backend's calls with a server key (and so guild and world channels), and servers of level 0. A call for one of them is refused,
with a message that says so.

## Your server

| Flag | What |
| --- | --- |
| `--transport webtransport:/play` | How players connect, in the order they try them, as for `arena deploy`. On our framework `webtransport:/play` and `ws:/play` when not given, else `udp` |
| `--match-port udp:game` | A port each match has: `udp`, `tcp`, `both` or `ws`, and its name. Repeat it for several |
| `--matches 5` | Matches at once. When not given, what your server says, up to 5; one when it says nothing |
| `--max-match 30m` | The longest a match may run |
| `--env KEY=VALUE` | A variable of the server. `ARENA_TOKEN` is never passed on |
| `--leaderboard wins:sum:match_wins` | A [leaderboard](#matches) of the game. Repeat it for several |
| `--live-config config.json` | The game's [live config](#matches), a file with a JSON object |
| `--port 8787` | The page's port. When it is taken, another is used and printed |

`ARENA_LISTEN=127.0.0.1` tells [`framework/transport`](framework.md) to serve this computer only. A server that listens by
itself should read it too: else it may be open to your network, and Windows may ask about its firewall.

## Bots

A bot is a program that plays as one player. `--bots 1 --bot-cmd "go run ./bot"` keeps one playing beside you, and
`--bots 2` plays without you. Each copy gets `ARENA_API`, `ARENA_CLIENT_KEY`, `ARENA_QUEUE` and its number, `ARENA_BOT`, and is
started again when it ends. [`examples/web-game/bot`](../examples/web-game/bot), which `arena init` gives a game, and [`examples/coins/bot`](../examples/coins/bot) are two to copy: the same program plays on staging.
These bots play as people do. AI players of the game itself are its server's own ([framework.md](framework.md#places-for-people-and-ai-players)).

## For a script or an AI agent

`--json` prints one event a line; everything else goes to the error output. `--exit-after 1` ends after one match: exit code 0
when it ended by itself, 1 at the first thing that goes wrong. `--timeout 2m` gives up in any case.

| `event` | When | With |
| --- | --- | --- |
| `page` | The page and the API answer | `url`, `api`, `clientKey`, `queue` |
| `built` | The server was built | `durationMs` |
| `running` | The server takes matches | `message` |
| `formed` | A match formed, or took a player later | `matchId`, `queue`, `players`, `how` (`late_join`, `rejoin`) |
| `joined`, `left` | The server let a player in, or said they left | `matchId`, `players`, `reason` |
| `refused` | The server asked about a seat that is not good | `matchId`, `players`, `reason` |
| `ended` | A match is over | `matchId`, `ok`, `reason`, `results`, `durationS` |
| `stopped` | The server ended by itself; it is started again | `message`, `log` |
| `error` | A build, the server or a bot failed | `message`, `log` |

## Then staging

What this does not show: other people's networks, regions, load, and the check of a build. [ai-agents.md](ai-agents.md) goes on
to staging with the same folder.
