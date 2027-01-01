# Changelog

What each tagged version of `github.com/runonflux/arena-oss` changes for the games, clients and tools that use it.
Earlier versions are described by their tags' commits.

## v0.20.0 (2027-01-01)

Deploy an image and release a build from the command line.

- **`arena deploy --image <repository:tag>`** (arena plan P2.2 T14, [guide](docs/deploy.md#the-image)) adds an image in your registry as
  a build, with the settings, `--wait` and `--json` of `--upload`, and `--data-path`, `--readiness file` and numbered ports
  (`--port 7001/udp:game`) beside them. `--test-client` goes with both.
- **`arena.toml`** ([guide](docs/deploy.md#keep-the-settings-in-arenatoml)) keeps the game and the build's settings, by the names of the
  flags, so that `arena deploy` needs no flags. A flag wins over it; a wrong key is named with its line. Every `arena deploy` and
  `arena release` in its folder reads it. It never holds the token or the API's address.
- **`arena release <bld_...> --env staging|production`** (arena plan P2.2 T15, [guide](docs/deploy.md#release-it)) releases a build or
  goes back to one, with `--mode`, `--compatible`, `--wait` and `--json`. When your studio wants a member to confirm an agent's release,
  it says which confirmation and how to go on, with `--confirmation`.
- **`arena deploy`** says what to do next when FluxArena refuses it, such as for an expired token. `--wait` outlives a short outage, and
  Ctrl-C says that the check goes on. Calls that worked before work as before.
- **The guides as a site**, with search and a reference of the contract and the CLI: `make docs-serve` shows it on your computer.
- **Go framework, `transport`: port 0 takes a port that is free on both TCP and UDP.** It failed when another program held the
  chosen one on UDP.

## v0.19.0 (2026-12-31)

Your backend is told what happens in your matches.

- **Webhooks** ([guide](docs/webhooks.md), arena plan P3.1 webhooks T12): FluxArena tells your backend when a match starts, ends or is lost, and
  its result. `sdk/go/webhooks` and `@fluxarena/sdk/webhooks` check that a request is ours and read its event; `sdk/testdata/webhooks.json` has
  signed requests to test another language's check with. FluxArena sends them from its next update on.
- [own-servers.md](docs/own-servers.md) checks the request for a server with the same package.
- **Go framework, `transport`: a server that stops while a player is still connecting stops.** `Listener.Close` waited for itself, for
  ever, when a WebSocket had not joined yet, so the server ran until it was killed. Every version since v0.7.0 may do so: build your
  game again.
- **The Web SDK as a package** again: this release carries `fluxarena-sdk-0.19.0.tgz` ([guide](docs/web-sdk.md)). The releases after
  v0.14.0 did not.

## v0.18.0 (2026-12-30)

A new game in one command, and end one match while the server's others play on.

Images: the agent 0.16.0, `mockagent` 0.7.0 and `webgame` 0.6.0. An older agent runs its game as before; it ends a match only by
starting its server's game again.

- **End one match from outside** ([guide](docs/game-server.md#matches-ended-from-outside), arena plan P2.3 T07). FluxArena's servers
  offer it from their next update on.
  - **Arena Contract 1.7:** a game that declares the capability `match.end` finds `end` in `GET /v1/match/seats` when its match is to
    end. A game that declares `rooms` has its control API's room end called, as the contract always said.
  - **Agent:** it asks the game that plays the match, in whichever container, and ends the match itself when the game does not in
    time. A game that can't end one match is started again, and only if it has no other match.
  - **Go framework:** every game on it can: the match ends with `slot.EndedByRequest` and its results so far
    ([guide](docs/framework.md#matches-ended-from-outside)). Build again to get it.
  - **Test kit:** `mockagent.Agent.EndMatch`, and `NoMatchEnd` and `IgnoreMatchEnd` of `mockgame`'s misbehaviours.
- **Voice** (arena plan P2.4 voice T06): `joinVoice` leaves no worker or listener behind when a match has no voice or cannot be
  connected. A match whose game has only one of Voice and Text chat says the other is `off`, whatever its queue or game server asks
  for; a server does so once its agent is 0.16.0. [web-sdk.md](docs/web-sdk.md#voice) says whom `team` reaches with each kind of
  teams, and which browsers voice was tried in: Chrome only, where it named Firefox and Safari too.
- **Matches on your own servers** ([guide](docs/own-servers.md), arena plan P2.3 T14): the request FluxArena sends when a match forms,
  how to check its signature, and what to answer. FluxArena sends it from its next update on.
- **On Windows,** `arena init` says so when the name given is a file's, and the sample game's tests no longer fail for want of a free port.
- **The guides are held to the code** (arena plan P2.10 T22): `make test MOD=tools/docscheck` fails on a page with a dead link, a
  command, flag, file, setting, tool, API path or error code that does not exist, or a sample that does not build. What it found is
  fixed: `arena deploy` without `--upload` in [unity.md](docs/unity.md), a wrong name in a sample of
  [framework.md](docs/framework.md#voice-and-text), an old image in the web game's README. Read by hand and fixed: Unity 6.6 for 6.7 LTS, which
  of the Web SDK's files a page needs, that v0.14.0's package has no keys and no live config, and what is available in the README.
- **`llms.txt` and `llms-full.txt`** at the root, the guides for a language model: a list with what each is about, and all of them in one
  file. `make gen` makes them from the guides, whose Go package now has `docs.Pages` (arena plan P2.10 T23).
- **`arena init web-game <folder>`** (arena plan P2.10 T26) makes a small browser game to start from: a server on the framework, a page
  with the whole Web SDK, a bot, tests, a queue's config, a README, and `AGENTS.md` for an AI agent. It builds on the version the
  command is a release of (`--sdk` for another), and never writes into a folder that holds anything. Its files are those of
  [`examples/web-game`](examples/web-game), with a main and pages of their own in [`templates/`](templates).
- **The sample web game** has a bot, [`examples/web-game/bot`](examples/web-game/bot), and its page reads `arena.json`, as `arena dev` and
  web game hosting answer it; `config.json` still works, and `web-game -page` serves both.
- **Docs:** [ai-agents.md](docs/ai-agents.md) starts from `arena init`, says which role an agent needs to create a game, how a member
  confirms its call, and where to see a match that is over. [errors.md](docs/errors.md) says what to do with a confirmation in each state.

## v0.17.2 (2026-12-30)

Images: none new.

- **Docs:** [errors.md](docs/errors.md) explains the answers about a studio's balance and payments, once FluxArena starts
  to charge, and [billing.md](docs/billing.md) how a studio pays: the balance, prices, topping up, what happens at zero, invoices.
- **Unity package:** it says its release's version again. v0.17.1's still said 0.17.0; nothing else in it differs.

## v0.17.1 (2026-12-29)

Images: none new.

- **Docs:** [errors.md](docs/errors.md) explains the answers to a server's restart and to a request for its output, once
  FluxArena's servers have their next update.

## v0.17.0 (2026-12-29)

Kick and ban players, small values for each player, a config you change while the game runs, and a preview for Unity.

Images: the agent 0.15.0, `mockagent` 0.6.0 and `webgame` 0.5.0. An older agent runs its game as before; it kicks nobody.

- **Agent:** a server that no game runs on also fetches the code it is told to have ahead, so a game given that server
  starts without waiting for a download.
- **Framework:** a server with room for several matches that is told to exit after one does so at once. It used to finish
  waiting for the next match first, for up to 30 seconds, and players had to wait for it.
- **Banned players.** A studio can ban a player from a game, once FluxArena's servers have their next update. The API then answers `player_banned` with `until`
  ([guide](docs/player-flow.md#1-sign-in)): the Web SDK's `ArenaError` has `until`, `Auth` does not sign a banned player in again,
  and the live connection ends with `player_banned` instead of coming back.
- **Kick a player from a match** ([guide](docs/game-server.md#kicked-players), arena plan P2.6 T16, T17). FluxArena's servers offer it
  from their next update on.
  - **Arena Contract 1.6:** `players/joined` refuses with `kicked`; `GET /v1/match/seats` says who was kicked, to a game whose hello
    says 1.6; the control API's kick may be repeated. A game on an earlier contract runs as before, and keeps a kicked player who
    is connected until they leave.
  - **Agent:** it lets a kicked player in no more, also after a restart, ends their voice and text in the match, and tells the
    game. Agents before it know no kick: the console says so.
  - **Go framework:** `slot.Options.Kicks` with your match's `PlayerKicked`, and `Match.Kicked`
    ([guide](docs/framework.md#kicked-players)). A game without them says contract 1.5, as before.
  - **`arena contract test`:** item 13, advice: a kicked player is removed.
  - **Test kit:** `mockagent.Agent.Kick`.
  - **Examples:** the web game, coins and planes remove kicked players.
- **Keys and live config.** FluxArena's servers answer them from their next update on.
  - **Web SDK:** `Keys`, a player's small JSON values by name ([guide](docs/web-sdk.md#keys)), and `LiveConfig`, JSON you change while
    the game runs ([guide](docs/web-sdk.md#live-config)).
  - **`arena dev`** answers both; `--live-config <file>` is the game's live config, read again as you change it.
- **Unity SDK, a preview**, new ([guide](docs/unity.md)): sign-in, matchmaking, lobbies, connecting, saves, leaderboards and chat, in C#
  with no dependency, installed by its Git address. **It has not been tried inside Unity**: its C# is tested with .NET, and plays the
  coins example on `arena dev`. **Phones, IL2CPP and WebGL are unproven.** It needs **Unity 6.7 LTS or newer**, for the TLS
  1.3 of a match's server, and the build's `tcp-tls`. The error code `wrong_certificate` is new, and only this SDK's.
- **`make test MOD=sdk/unity`** runs its tests; `make ui` plays it beside a browser.
- **`arena contract test`:** a port that misses one look after several matches is asked again for a few seconds before it counts as silent.

## v0.16.1 (2026-12-28)

Images: none new. No code changed; the web package only follows the version.

- **Docs:** what a game costs and its spending caps, for AI agents ([guide](docs/ai-agents.md#what-it-costs)), and two error codes:
  [`spend_cap_reached`](docs/errors.md#queues-tickets-and-matches) and [`over_spend_cap`](docs/errors.md#releasing). FluxArena's servers answer with
  them from their next update on.

## v0.16.0 (2026-12-28)

One server whose game containers work for two different games (arena plan P2.8 container lending, stage 3).

Images: the agent 0.14.0, `runtime` 0.2.0 and `runtime-go` 0.3.0. Each works with the versions before the others: an older launcher
is kept to no TCP ports and counts no traffic; an older agent gives its server to one game at a time, as before. A server with one
game does what it did, but for what is said of level 0 and of empty matches below.

- **Agent, a server for two games:** each container has its own code, secrets, certificate, drain, build check, logs and voice. A
  release, a clean-up or a restart of one leaves the other's matches alone ([guide](docs/game-server.md#a-server-shared-with-another-game)).
- **Agent API on a shared server:** `AGENT_URL` ends in a path that is one game's alone, and the API answers that game's container
  only. **Use `AGENT_URL` as it is**, and add the contract's paths to it. The Go framework and the TypeScript and C# clients do.
- **Agent, matches with nobody in them** are ended after the time FluxArena sets, with the reason `empty`, in a game that counts its
  players or reports who leaves ([guide](docs/game-server.md#the-arena-contract)). In the Go framework: `MatchEnded` with `slot.Empty`.
- **Agent, level 0 on a runtime:** a server that makes no contract calls is Ready when its ports answer, plays one match a process,
  and its exit ends the match (`exited`). `ARENA_PORTS` lists the build's ports, no longer all of the server's.
- **Launcher:** on a shared server a game listens only on its own TCP ports and on 7071, the control API's default, where the node's
  kernel can hold it to them; it counts the container's traffic ([more](launcher/README.md#beside-another-game)).
- **Launcher, fixed:** now and then a game was not started, with `sandbox not made: landlock: … bad file descriptor`: the sandbox
  closed a file twice. No game ran without its sandbox.
- **Test kit:** `mockagent.Agent.Drop` ends a match as the agent ends an empty one.
- **Docs:** FluxArena runs the servers for all games and gives yours one when a match needs it, so a release starts none, and
  `list_servers` is often empty. `no_ready_server` now also means that a server may be on its way: ask again
  ([errors](docs/errors.md#queues-tickets-and-matches)).
- **Web SDK:** its package says the release's version again; v0.15.0's still said 0.14.0. Its code has not changed.

## v0.15.0 (2026-12-27)

Servers in C, C++, .NET, Godot and other engines, sent as code like a Go one (arena plan P2.8 container lending, stage 1).

Images: `runtime` 0.1.0, new. It runs Go bundles as `runtime-go` does, and native Linux servers. `runtime-go` 0.2.0 is unchanged.

- **CLI, `arena build <folder> --runtime native --entry <program>`:** checks that the runtime can start a server your own tools
  built, and packs its folder ([guide](docs/deploy.md#a-native-linux-server)). It says what is wrong at once: a script, another
  processor, a library that is missing, a system newer than the runtime's.
- **CLI, `arena check`** runs a native bundle on the new image. In a checkout: `make image-runtime`.
- **Launcher:** it checks a native server the same way before it starts it, without running it, and reports `bad_entry` with the
  reason. Libraries beside the program are found without a run path. Go servers see no change.
- **`examples/dotnet-server`:** the echo game in C#, on the contract's client, at level 1.
- **Docs:** the error code `needs_reserved_servers`.

## v0.14.0 (2026-12-27)

Voice and text in a match, leaderboards, browser games on a link, faster releases, several game containers on a server, and
servers that go from one game to another (arena plans P2.4, P2.8 quick start, P2.9 and P2.11).

Images: the agent 0.13.0 and the Go runtime 0.2.0. An older agent or runtime runs its game as before; it does not fetch code
ahead, and it is not lent.

- **Agent, voice and text** (arena plan P2.4 voice): it carries the players' voices and text on the port of its beacon, when the
  match's queue, lobby or allocation says so. Voices are encrypted between the players, and the agent never has the key. It
  opens nothing for a match without them, and an older one answers `comms_unavailable` while its game runs as before.
- **`arena dev`** carries them too: `--voice team --text all` ([guide](docs/arena-dev.md)).
- **Arena Contract 1.5:** `PUT /v1/match/comms`, optional: a game server changes whom voice and text reach. In the Go framework,
  `match.Comms` ([guide](docs/framework.md#voice-and-text)).
- **Web SDK, `@fluxarena/sdk/voice`**, new ([guide](docs/web-sdk.md#voice)): `joinVoice`, push to talk, messages, who is talking, mute
  and volume.
- **Web SDK, `@fluxarena/sdk/lobbies`** ([guide](docs/web-sdk.md#lobbies)) and **`@fluxarena/sdk/chat`**
  ([guide](docs/web-sdk.md#chat)), new: rooms players open, find and start; parties, direct messages and your backend's channels, with
  messages at once. `arena dev` answers both.
- **The Web SDK as a package**: each release carries `fluxarena-sdk-<version>.tgz`, which `npm install` takes by its address
  ([guide](docs/web-sdk.md)).
- **Agent:** a release's code is fetched before the server's turn to switch, at a limited rate, so the switch waits for no
  download.
- **Agent and launcher:** a server that no game uses can be lent to one that needs a server now. Between two games the launcher
  ends every process of the last one and deletes its files and secrets, and the next runs as another user with new secrets.
- **Agent:** a server may have several game containers (arena plan P2.11, stage 3): `game`, `game2`, each with its matches,
  health, secrets, logs, code and agent API port (7070, 7071). With one container nothing changes: the same environment, the
  same files in the agent's volume, the same announce. A build's check runs on every container at once.
- **CLI:** `arena deploy --containers 2`, where your plan allows more than one game container per server.
- **`agent` package:** `Config.More` and `Agent.Slots` for the containers after the first; `code.Config` has `Cache` and `KeepDir`.
- **Conformance, `Options.Quick`:** the check of a new version without playing matches to their end: the game says hello, its
  ports answer, it confirms a match and its control API is closed.
- **Web SDK, `Leaderboards`**, new: the best players and one's own rank, a name to show, and the matches a player finished
  ([guide](docs/web-sdk.md#leaderboards)). Matches fill them when their results have the
  [form FluxArena reads](docs/game-server.md#results): change what your game gives `End` or `SetResults` to it.
- **`arena deploy --web <folder>`**, new: uploads your browser game and publishes it on a link of its own
  ([guide](docs/deploy.md#your-browser-game)).
- **`arena dev --leaderboard <name>`** plays with leaderboards, and its log says when a match's results count on none.
- **The examples** send their results in that form. If something of yours reads `winner`, `coins` or `scores` of a match's
  results, it finds them under `players` now, and those of `examples/planes` under `data`.
- **`examples/coins`:** its page shows the leaderboard `wins`, and players talk and write where voice is on. Its `sdk`
  folder has more files: copy it whole.

## v0.13.1 (2026-12-26)

Images: none new. No code changed.

- **[Error codes](docs/errors.md)**: the ones of lobbies, chat and leaderboards, which are on their way to the platform, each with its cause
  and fix.

## v0.13.0 (2026-12-26)

Images: none new.

- **Web SDK, `Saves`**, new: a player's progress in named slots, with a version each, so two devices never overwrite one another
  unseen ([guide](docs/web-sdk.md#saves), arena plan P2.4). The game needs Player data on.
- **`arena dev`** keeps saves too, with the platform's answers and limits, until it ends.
- **`arena dev --cmd`** gives the server a minute, not 10 s, to say hello: a command such as `go run .` compiles first.
- **`examples/coins`:** its page keeps the player's wins. Its `sdk` folder has a sixth file, `saves.js`: copy it with the others.

## v0.12.0 (2026-12-26)

Images: none new. **One default is new:** a player who sends more than 300 messages a second is disconnected, see below.

- **`framework/match`**, new: parts for the rules around a game's play. `Seats`: places that people and AI players hold in
  turn; who comes late plays on where the AI player was, and who comes back gets their own place. `Countdown`: starts with
  enough people, sooner when all are there or ready. `Vote`: a rematch or the next map. `Rate` and `Mover`: whether a
  client shoots too often or moved too far; they only tell the game ([guide](docs/framework.md#parts-for-a-match), arena
  plan P2.5-game-parts).
- **`framework/transport`:** `Limits.PerSecond` is how many messages a player may send a second: 300 when not set, with ten
  seconds' worth at once after a gap in the network. A flood ends its own connection (`ErrFlood`); over plain UDP the
  messages past the limit are dropped. Set it higher if your clients send more, or below 0 for no limit. Our sample games'
  clients send at most 43. A Go client (`Dial`) has no limit on what its server sends.
- **`examples/planes`**, new: a small air battle that uses all of these, with a page and a bot.
- **`examples/coins`:** its page pings, so a player who only watches is not taken for gone after 10 seconds. If you copied
  the page, copy this too, or have your client send something every few seconds.

## v0.11.0 (2026-12-25)

Images: none new.

- **CLI, `arena dev`:** your game on your own computer. It builds and runs your server, stands in for FluxArena, and opens
  players in browser tabs: no account, no release, no Docker. A saved change is played by the next match. `--bots` fills
  matches, and `--json --exit-after 1` runs one for a script or an AI agent. Matches are simple: parties, votes, teams and
  ratings play on staging only ([arena-dev.md](docs/arena-dev.md)). It was run on Linux and
  Windows; macOS is compiled for and not tried yet (arena plan P2.5-arena-dev).
- **`examples/coins`** has a page (`page/`, with the Web SDK's files) and a bot (`bot/`) to copy.
- **`framework/transport`** serves one address alone when `ARENA_LISTEN` names it, as `arena dev` does.
- **`contract/testkit/mockagent`:** `Config.On` is told each thing a game does, and the agent then keeps none of it.

## v0.10.0 (2026-12-25)

Images: none new; the agent stays at 0.11.1. **Rebuild a native game** (`tcp-tls`) with this version for the last message fix.

- **CLI:** `arena deploy --transport` says how players connect to a build (`webtransport:/play`, `ws:/play`, `udp`,
  `tcp-tls`), in the order clients try them, and the build it prints names the list and where it came from. It is a build
  setting now, not something to ask FluxArena for (arena plan P2.2-transports).
- **Docs, two pages for AI agents:** [from an empty folder to a live match](docs/ai-agents.md) and
  [every error code](docs/errors.md) with its cause and fix. A test fails when a code of this repository is missing there
  (arena plan P2.10 T36).
- **`arena build` on Windows** wrote a bundle whose server could not start (`bad_entry`): the entry is now executable
  whatever the source file's mode, and the bytes are those a Linux machine writes. `arena deploy` refuses a bundle whose
  entry is not executable before it uploads anything: build it again. It also finds the framework's version in a checkout
  whose lines end with CR LF (arena plan P2.10 T32).
- **CLI, `arena check <bundle or folder>`:** the checks your build gets before its release, on your own machine: the suite
  of `arena contract test --bundle` with this release's runtime and agent images, and the ports and matches a build gets
  when it says nothing. It needs Docker, and says so without it. The images come from `--images` or `ARENA_IMAGES`; without
  either a release builds them once from this repository, and `make image-agent image-runtime-go` does in a checkout
  (arena plan P2.10 T33).
- **CLI, `arena deploy --upload-only`:** uploads the code, prints its code version's ID and adds no build.
- **CLI, `arena deploy --wait`** says that a build's check starts with its first release, when it starts to wait and when it
  gives up.
- **`framework/transport`:** over `tcp-tls`, the last message before `Close` was lost when the player was still sending
  (388 of 1,000 in our test): the result of a match, for example. `Close` now reads and drops what still comes, for
  `Limits.HangUp` at most. WebTransport and WebSocket lost none (arena plan P2.10 T33).

## v0.9.1 (2026-12-24)

Image: the agent 0.11.1. **Do not use the agent 0.11.0**, nor v0.9.0's `agent` package.

- **Agent:** it no longer stops for good when it logs one of three things: a match refused for its ports (new in 0.11.0),
  a `match.json` it cannot write, and a game that says no hello and runs at level 0 (both in every agent before it). It
  logged them with its own lock held, which the slot's log takes too.
- `examples/echo-game`: a test no longer fails on a stalled machine.

## v0.9.0 (2026-12-24)

Arena Contract 1.4 (arena plan P2.11): several ports for each match, such as game and query. Additive: a game that reads
only `port` runs unchanged, and so does one whose build gives each match one port.

Images: the agent 0.11.0, the mock agent 0.5.0 (contract 1.4), the echo game 0.2.0 and the sample web game 0.4.1 (rebuilt
on this framework, no change of its own).

- **Contract 1.4, `ports` in the match context:** each of the match's ports with its name, public and container number and
  protocol. `port` and `containerPort` stay the first one's.
- **Agent:** a build may group its ports, in their order, and a match gets a whole group. Its room, its free ports and the
  most matches it takes are counted by group. An agent before 0.11.0 is given no match of such a build.
- **Conformance, item 12:** `--ports-per-match` gives each match its group, `--ports 7001/udp:game` names a port.
- **`framework/slot`:** `Match.Listener(name)` takes a match's own port: its `Accept` answers that port's connections to
  that match alone, until it is over. `Match.PortNamed` is the port's number. Set `Options.Listener`.
- **`framework/transport`:** `Listener.Take` gives one port's connections to one taker.
- **`framework/slottest`:** `Game.Ports` names each match's ports.
- **`sdk/go/play`** and the **Web SDK:** an assignment's `ports` by name; `Assignment.For(name)` and `onPort` connect to
  one that is not the first.
- **CLI:** `arena deploy --ports-per-match`.
- **The echo game** plays five matches at once (one before), and with a second port for each match answers who plays there.

## v0.8.0 (2026-12-23)

Arena Contract 1.3 (arena plan P2.11): how many matches a server holds. Additive: a game that speaks contract 1.0 to
1.2 runs unchanged, and an agent before it ignores the new field.

Images: the agent 0.10.0, the mock agent 0.4.0 (contract 1.3) and the sample web game 0.4.0 with its test client.

- **Contract 1.3, `matches` in hello.** The most matches your process runs at once; optional, and no limit without it.
- **Agent:** a slot takes no more matches than the lowest of its ports, its build's matches per server and hello's
  `matches`, and one at level 0; one more is refused as `full`, and a full slot announces no free port. Before, only
  the ports limited it, so a build with several ports and one match per server could be given several. Kept across an
  agent restart. Builds with one port behave as before.
- **Agent, build check:** a good game's check could fail when the slot's settings came while the agent was answering the
  game's hello: the agent restarted the game in the middle of its check. A test match is also timed from when the game
  could take it, not from the first try, and the heartbeats of the process before a restart the check asked for no
  longer count.
- **Agent, build check:** a check its slot's settings no longer ask for, while it runs, has no say: its outcome is dropped.
- **Conformance, item 12:** a build with several matches per server is given them all at once and must keep them apart.
  Not checked for a build with one. `arena contract test --matches <n>` runs it on your machine, and the check's
  report says how many matches the game's hello gave.
- **`framework/slot`:** `NewPerMatch` makes one value for each match and holds five at once; a panic in one ends that
  match only (`Match.Do`). `Match.Log` names the match on its lines, `Env().Ports` lists the server's ports, and hello
  says how many matches the game holds. A game made with `New` still holds one unless it says more.
- **`framework/transport`:** `ListenAll` serves several ports as one listener, with one limit on strangers.
- **`framework/slottest`** (new): `Isolated` plays several matches at once in your server, in your own tests, and fails
  when one shows in another. `slot.EnvFrom` reads the server's environment from a test.
  `Game.Wait` keeps a waiting match's players connected.
- **CLI:** `arena build` says which version of the framework a server is written with, and `arena deploy` sends it, so
  the build gets the framework's defaults: 5 matches per server on 5 ports. For a bundle made earlier, say
  `--framework go/0.8.0`; `none` keeps the defaults of any other game.
- **The sample web game** (image 0.4.0) and **`examples/coins`** play five matches at once, on ports 7001 to 7005. The web
  game's protocol is unchanged; it logs at each match's end how its ticks went.

## v0.7.0 (2026-12-23)

The SDK's first slice (arena plan P2.5): a Go server framework, a Go client and the Web SDK from sign-in to a joined
match. Additive: the contract, the agent and the images are unchanged.

- **`framework/slot`**: Arena Contract level 1 for a Go server: matches, seat checks, their ends, drains and stops.
- **`framework/transport`**: players' connections on one port by WebTransport, WebSocket, TLS or plain UDP, with limits on
  strangers and slow readers; `Dial` for clients, pinning the slot certificate.
- **`framework/slotcert`**: the slot's certificate, reloaded and rotated.
- **`framework/netcode`**: a fixed-step ticker, clock offset, input numbers, snapshots and rewinding.
- **`sdk/go`**: `api` signs a player in and queues it, `play` connects and joins.
- **Web SDK**: `Auth`, `connect`, `join`, and the same netcode helpers. Not on npm yet.
- **The sample web game** is written with them; its protocol, port and behaviour are the same.
- **`examples/coins`**: a small whole game in one file, to copy and start from.
- **Guides**: [framework.md](docs/framework.md), [web-sdk.md](docs/web-sdk.md); their examples are compiled by the tests.

## v0.6.0 (2026-12-21)

Server code on runtimes (arena plan P2.8): a studio pushes its Go server as a code bundle, and FluxArena runs it in
its own runtime image, with no image per game; the agent 0.9.0 runs it. Additive: nothing of contract 1.2 changes,
and a slot config without code runs as before.

- **Code bundles** (`launcher/bundle`): the `.arenabundle` format (a gzip tar, manifest first, plain files only, named
  by its SHA-256), its writer and capped reader; `launcher/bundle/schema`, the manifest's JSON Schema, for services
  that check a declared manifest without opening a bundle.
- **`arena build`** for Go: a static linux/amd64 binary in a bundle, reproducible.
- **`arena deploy --upload`**: uploads a bundle (or builds a Go package first) through the public API in parallel
  parts, resuming a part that fails on a fresh link, and adds it as a code build with the build's settings; `--wait`
  follows its check. The caller is the token in `ARENA_TOKEN`.
- **The launcher's API** (`launcher/api/launcher.yaml`, package `launcherapi`): the agent's private paths under
  `/launcher/v1/` with `LAUNCHER_KEY`, which the runtime images' launcher calls for its desired state and to report.
- **The launcher** (`launcher`, `launcher/sandbox`): the process contract and the sandbox code runs under (an
  unprivileged user per game, no capabilities, no new privileges, a call filter, limits, Landlock where present).
- **The dev launcher** (tag `devlauncher`): the launcher with no sandbox, for `arena-dev` on a developer's machine;
  the released launcher has no such switch.
- **The web game runs as server code**: on a runtime it serves the first of `ARENA_PORTS` and finds its volume above
  `ARENA_DATA_DIR`.
- **The launcher command** (`launcher/cmd/launcher`) and **the Go runtime image `runtime-go-0.1.0`**
  (`images/runtime-go`, linux/amd64 only): the launcher as its first process, CA certificates, time zones and `/tmp`
  pointing at `/data/tmp`; `TestRuntimeImage` runs a program in it from an agent in another container.
- **The agent runs code** (`agent/code`): a slot config with `code` makes the agent fetch the version by the link
  fleet gives on `slot.<id>.code` (resuming with a fresh link when one expires mid-download), check its SHA-256
  (fetching once more, then failing `hash_mismatch`), unpack it under the slot's caps into its cache (least recently
  used evicted), copy it to `.arena/code/<sha256>/`, and serve the launcher its desired state at `/launcher/v1/` on
  the agent API with the slot's launcher key. A new version starts only once the slot holds no match; the slot is not
  Ready while its code is not running. The announce carries `code` (`CodeState`). On a runtime slot `.arena/` and its
  folders stay root's and only the files the agent writes are the tenancy user's.
- **`arena contract test --bundle`** checks a code bundle on its runtime image: the agent's driver mode (`agent serve
  -bundle`, with `LAUNCHER_KEY`) serves it to the image's launcher through the same download, check, unpack and copy
  as on a slot (`conformance.Options.Bundle`). `TestRuntimeImage/go-passes-level-1` passes the echo game this way;
  `/writable-paths` checks that code can write only `/data/home`, `/data/tmp`, `/data/logs` and `/data/crash`.
- **The agent's image builds again**: it copies `launcher/api` and `launcher/bundle`, which the code side imports.
- The image workflow takes `platforms` (`image-publish.yml`).
- **The probe 0.2.0** (`images/probe`): what a node gives a container, as JSON.

## v0.5.0 (2026-12-21)

Arena Contract 1.2 and the agent 0.8.0 (arena plan P2.3 T06, Q16). Additive: a game that speaks contract 1.0 or 1.1
keeps working unchanged, and an agent before 0.8.0 keeps working with an Arena that gives seats after a match starts
(its game is not told of them, but admits the players by their seats).

- **The sample web game's image is `webgame-0.2.0`** (and `webgame-client-0.2.0`): late joiners, rejoins, the mode picker
  and the map vote below. Image tags are never moved, so 0.1.0 stays as it was.

- **Contract 1.2, seats after the start.** `GET /v1/match/seats?matchId&after&wait` long-polls the seats given in a
  running match: a late joiner (a queue with late join, backfill) or a player who left and rejoins (a queue with a
  rejoin window, `rejoin: true`), each with the player's `team`, `partyId` and `attrs`. `MatchSeats`, `SeatNotice`
  are new schemas; `match.json` is unchanged. `POST /v1/players/left` now also starts the rejoin window.
- **Conformance item 11** (advice, like item 10: no level depends on it): the game reads a seat given during its
  match. `mockgame` reads them and simulates the late player's join; `Misbehaviour.IgnoreSeats` fails item 11.
- **Agent 0.8.0** answers `slot.<id>.seats` (`AddSeatsRequest`, `AddSeatsReply`), keeps the seats with its match
  across its own restart, serves them to the game, and reports a player's leave as `MatchEvent.left`.
- **Web game example:** speaks contract 1.2: it reads the seats given during its match and tells its players who is
  joining late or coming back (the players' protocol's `seat` message), gives a rejoining player their dot back, and
  its page says when a ticket joined a match in progress (`joined: late_join`) or gave the seat back (`rejoin`). The
  echo game stays at contract 1.1, as a game unaware of 1.2.
- **Web SDK, first part** (`sdk/web`, `@fluxarena/sdk` 0.1.0, unpublished): `Matchmaking` with `queueOptions`,
  `createTicket` (a player's option choices), `getTicket`, `cancelTicket`, `vote`, and `wait` (through `VOTING` with
  the tally, to `HOST_ASSIGNED`); `joined`, `tally`, `byChooser`; `ArenaError`. TypeScript, no runtime dependency;
  `make test MOD=sdk/web`. The web game's page uses it for a mode picker and a map vote (shown only when the queue has
  such options), and `make gen` copies its module into the page.
- **Testkit:** `mockagent.Agent.AddSeats`, the driver's `POST /seats` and `Remote.AddSeats`, and
  `Observations.SeatReads`.
