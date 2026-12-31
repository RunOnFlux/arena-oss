# FluxArena

**Dedicated game servers and a game backend for multiplayer games, running on [Flux](https://runonflux.com)'s
global cloud.**

FluxArena keeps servers warm and ready around the world, hands each match a server in seconds, and gives
your game the backend pieces it needs, so your team ships the game rather than the infrastructure. This repository is
the open-source half of FluxArena: the contract your game server speaks, the agent that runs beside it, the CLI and
the examples. It is Apache-2.0 licensed.

> **Status: in development.** FluxArena is being built in the open, here. What is available today and what is on
> the way are marked below.

## Why FluxArena

- **Matches start in seconds.** We keep servers running and ready in each region, and give your game one when a match
  needs it. You never choose, start or stop servers.
- **Your game, unchanged.** Bring any Docker image. FluxArena runs it as it is, with our small agent in a separate
  container beside it. Implement more of the open Arena Contract when you want more features; you never have to.
- **One platform instead of five vendors.** Hosting, matchmaking, a player backend, chat and voice, analytics and a
  console are designed to work as one, for any engine, and each can also be used on its own.
- **Built for untrusted hardware.** Flux nodes are run by independent operators, so nothing long-lived ever sits on
  them: each deployment gets its own short-lived secrets and certificate, the agent only ever dials out, and every
  Flux message is signed centrally.
- **You can't be stranded.** The contract, the agent and the SDKs are open source, your servers are standard
  containers, and your data is yours to export.

## How it works

```mermaid
flowchart LR
    players(["Players"])
    studio(["Your matchmaker or ours"])
    subgraph arena["FluxArena control plane"]
        alloc["Allocator<br/>picks a warm server"]
        fleet["Fleet<br/>keeps servers warm per region"]
    end
    subgraph flux["Flux network"]
        subgraph slot["A warm server"]
            game["Your game server<br/>(your image, unchanged)"]
            agent["FluxArena agent"]
        end
    end
    studio -- "I need a server for this match" --> alloc
    alloc -- "the match" --> agent
    agent -- "Arena Contract" --> game
    alloc -- "address and join tokens" --> studio
    players -- "connect directly, UDP or WebSocket" --> game
    fleet -- "registers, renews, moves" --> slot
    agent -- "dials out, never listens" --> arena
```

1. FluxArena keeps servers running and ready in each region, for all games. How many is our job, not yours.
2. When a match is ready, the allocator picks a server that runs your build, or your game is given one, and hands the
   match to its agent.
3. The agent passes it to your game through the Arena Contract and checks each player's join token.
4. Players connect straight to the server. When the match ends, the server is ready for your next one. When nobody plays,
   it is cleaned and goes back for other games.
5. A new build of your game is checked on a server first. Then new matches play on it, and those under way finish on
   the build before.

## The Arena Contract

How your game server and the agent talk: a small, versioned HTTP API published as OpenAPI 3.1 in
[`contract/openapi/`](contract/openapi). Every level is optional; each one you implement turns on more.

| Level | Your game | You get |
| --- | --- | --- |
| 0 Compatible | Listens on its ports. Nothing else | Hosting, one match per server, logs, crash dumps |
| 1 Integrated | Reports ready, heartbeats, players joining and leaving, the match's end | Accurate fill and backfill, join-token checks, a watchdog, fast resets between matches |
| 2 Controllable | Also serves health, drain and restart, rooms, kick, broadcast, config reload, metrics | Live rooms in the console, graceful rollouts, config pushes, game metrics |
| 3 Framework | Also capacity, snapshots, replays, spectating, profiling | Many rooms per process, room migration, replays and spectators |

`arena contract test` runs the conformance suite against your image on your own machine, with a mock agent, and
tells you which level it passes. With `--matches <n>` it also checks that several matches in one server stay apart.

## What's in this repository

| Part | Where | Status |
| --- | --- | --- |
| Arena Contract 1.7: spec, JSON Schemas, Go, TypeScript and C# clients | [`contract/`](contract) | Available |
| Conformance suite and `arena contract test` | [`contract/conformance/`](contract/conformance), [`cli/`](cli) | Available |
| The agent that runs beside every game server | [`agent/`](agent) | Available |
| Echo game: a level 1 example in one readable file | [`examples/echo-game/`](examples/echo-game) | Available |
| The same game in C#, on the contract's C# client, sent as native code | [`examples/dotnet-server/`](examples/dotnet-server) | Available |
| Web game: a browser game over WebTransport and WebSocket, with its page | [`examples/web-game/`](examples/web-game) | Available |
| A new game from a template: `arena init web-game <folder>` | [`templates/`](templates), [`cli/`](cli) | Available |
| `arena dev`: your game on your own computer, with players in browser tabs, no account and no Docker | [`dev/`](dev), [guide](docs/arena-dev.md) | Available, not yet run on Windows or macOS |
| Guides for game developers: [your game server](docs/game-server.md), [matches on your own servers](docs/own-servers.md), [webhooks](docs/webhooks.md), [transports](docs/transports.md), [the player flow](docs/player-flow.md), [deploying](docs/deploy.md), [balance and payments](docs/billing.md), [every error code](docs/errors.md); for AI agents, [from an empty folder to a live match](docs/ai-agents.md), and all of them as [`llms.txt`](llms.txt) and [`llms-full.txt`](llms-full.txt) | [`docs/`](docs) | Available |
| Dockerfiles of our images (agent, mock agent, sample game, web game) | [`images/`](images) | Available |
| Arena Server, an open-source Go game-server framework | [`framework/`](framework), [guide](docs/framework.md) | Available |
| Web SDK: sign-in, matchmaking, lobbies, connecting, netcode, saves, keys, live config, leaderboards, chat, voice | [`sdk/web/`](sdk/web), [guide](docs/web-sdk.md) | Available, not on npm yet |
| Unity SDK: sign-in, matchmaking, lobbies, connecting, saves, leaderboards, chat | [`sdk/unity/`](sdk/unity), [guide](docs/unity.md) | Preview: it has not been tried inside Unity |
| Go SDK of a player: sign-in, matchmaking, connecting, for bots and tests | [`sdk/go/`](sdk/go) | Available |
| Webhooks: the check of our requests to your backend, in Go and in JavaScript or TypeScript | [`sdk/go/webhooks/`](sdk/go/webhooks), [`sdk/web/src/webhooks.ts`](sdk/web/src/webhooks.ts), [guide](docs/webhooks.md) | Available |
| TypeScript server SDK | [`sdk/`](sdk) | Coming |
| Code bundles and `arena build` for Go servers: one static linux/amd64 binary in a bundle named by its SHA-256 | [`launcher/bundle/`](launcher/bundle), [`cli/`](cli) | Available, with `arena deploy --upload`, or `--image` for your own image, and `arena release` (a member's or AI agent's token in `ARENA_TOKEN`; the settings in `arena.toml`, [guide](docs/deploy.md#keep-the-settings-in-arenatoml)). `--runtime native` checks and packs a Linux server that other tools built |
| Launcher for running your code on our runtime images: the sandbox and the process's life | [`launcher/`](launcher) | In development: `runtime-go` 0.3.0; `runtime` 0.2.0, one image for Go and native Linux servers (C, C++, .NET, Godot) |
| Schema compiler | [`schema/`](schema) | Coming |
| MCP server, through which an AI agent creates, releases and runs a game | FluxArena hosts it, at `/mcp` on the API's address ([guide](docs/ai-agents.md#1-connect)) | Available |

## Try it

You need Go (the version is in [`tools/versions.env`](tools/versions.env)) and Docker, or open the repository in its
dev container.

```sh
make build                                                   # the CLI, the agent and the example games into bin/
go test ./examples/echo-game -run TestPassesConformance -v   # the echo game through the conformance suite
```

Start a game of your own, a small browser game with its server, page and bot ([guide](docs/ai-agents.md#2-make-the-server)):

```sh
bin/arena init web-game ../my-game --sdk .        # a release of the CLI needs no --sdk
```

Play a small game in browser tabs, on your own computer ([guide](docs/arena-dev.md)):

```sh
bin/arena dev ./examples/coins --page ./examples/coins/page
```

Or an air battle where the second player takes over an AI plane:

```sh
bin/arena dev ./examples/planes --page ./examples/planes/page --players 1 --late-join --max-players 6
```

Then point the suite at your own image:

```sh
bin/arena contract test --image <your game image> --agent-image <mock agent image> --ports 7001/udp
```

`make image-mockagent` builds the mock agent image locally. `make help` lists every target.

A server sent as code (a Go package folder, or `arena build`'s `.arenabundle`) is checked with one command, on this release's
runtime and agent images ([deploying](docs/deploy.md#check-it-first)):

```sh
bin/arena check ./my-server
```

It is the same suite on the runtime image, with the agent's own image (images/agent), which serves the bundle to the
image's launcher as on a server. To choose the images yourself:

```sh
bin/arena contract test --image <runtime image> --bundle game.arenabundle \
  --agent-image <agent image> --agent-binary /agent --ports 7001/udp
```

The guides as a site, with search and a reference of the contract and the CLI, on your own computer:

```sh
make docs-serve                                              # http://127.0.0.1:8790; make docs only writes it, into bin/docs
```

## On the roadmap

Code hooks in matchmaking, builds from a connected Git repository, servers in TypeScript, the Web SDK on
npm, and more engines.

## Contributing

Issues and pull requests are welcome. Run `make check` before you push: it runs generation, lint, tests and the
build. Changes to the contract come first and are reviewed by its owners (see [`CODEOWNERS`](CODEOWNERS)).

## License

Apache-2.0: see [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE). FluxArena is built by Run On Flux.
