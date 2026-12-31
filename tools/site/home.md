# Build multiplayer games on FluxArena

FluxArena runs your game's servers and gives each match one. Around them it has matchmaking, lobbies, saves, leaderboards, chat
and voice. You write the game.

FluxArena is in development. Each guide says what was tried, and what is a preview.

## Start with what you have

- **[An AI agent](../../docs/ai-agents.md)** It makes the game, releases it and plays a match, through the CLI and MCP.
- **[A server in Go](../../docs/framework.md)** You write the rules. Our framework does the connections, the seats and the match's end.
- **[A server image, or another language](../../docs/game-server.md)** Any Docker image or Linux program, with a few HTTP calls.
- **[A web client](../../docs/web-sdk.md)** Sign in, find a match, connect. TypeScript, without dependencies.
- **[A Unity client](../../docs/unity.md)** A preview: tested with .NET, not tried inside Unity yet.
- **[A backend of your own](../../docs/webhooks.md)** Hear when a match starts and ends, and who won, by signed requests.

## From nothing to a live match

### 1. Make a game

You need Go. This writes a small browser game that works: a server, a page and a bot, to change into yours.

Linux and macOS:

<!-- the sample 1 of ../../docs/ai-agents.md#2-make-the-server -->

Windows, PowerShell:

<!-- the sample 2 of ../../docs/ai-agents.md#2-make-the-server -->

### 2. Play it on your computer

```sh
arena dev . --page web --late-join
```

Open `http://localhost:8787`, press *Add a player* twice, and *Play* in both tabs. No account, no Docker: save a file, and the next
match plays the change.

### 3. Send your server

From here on you need a studio. The console gives you the game's ID, a token for `ARENA_TOKEN` and the API's address for
`ARENA_API` ([how](../../docs/ai-agents.md#1-connect)).

<!-- the sample 1 of ../../docs/ai-agents.md#4-send-it -->

### 4. Release it to staging

Turn a region on, then release the build under **Servers › Builds** in the console, or tell your AI agent to. FluxArena checks it on a
server first ([what happens](../../docs/deploy.md#release-it)).

### 5. Give people the link

<!-- the sample 4 of ../../docs/ai-agents.md#6-play-a-match -->

It puts the page online and prints its link. Two people who open it and press *Play* are in a match on your server.
[Going live](../../docs/ai-agents.md#7-go-live) is the same release, to production.

## How a match happens

1. **Players ask for a match.** Your client signs each one in and puts them in a queue. [The calls](../../docs/player-flow.md)
2. **FluxArena forms it** and gives it a server in a region near the players. You start and count no servers.
3. **They connect straight to your server,** which checks each one's seat and lets them play. [Transports](../../docs/transports.md)
4. **Your server ends it** and says who won, for leaderboards and for your backend. [Results](../../docs/game-server.md#results)

## Add to your game

- **[Lobbies](../../docs/web-sdk.md#lobbies)** Rooms that players open, find and start.
- **[Chat](../../docs/web-sdk.md#chat)** Parties, direct messages and channels.
- **[Voice](../../docs/web-sdk.md#voice)** Talk in a match, with the team or with everyone.
- **[Saves](../../docs/web-sdk.md#saves)** A player's progress, on every device.
- **[Leaderboards](../../docs/web-sdk.md#leaderboards)** All time, weekly or monthly, from your matches' results.
- **[Live config](../../docs/web-sdk.md#live-config)** Values you change while the game runs.
- **[AI players, countdowns, votes](../../docs/framework.md#parts-for-a-match)** Parts of a match, ready to use.
- **[Checks against cheats](../../docs/framework.md#checks-against-cheats)** Believe your clients, within limits.
