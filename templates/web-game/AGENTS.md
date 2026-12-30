# For an AI agent that works on this game

A multiplayer web game on FluxArena. `README.md` has each command and what each file is.

## After each change

```sh
gofmt -l .
go vet ./...
go test ./...
arena dev . --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1 --timeout 2m
```

The last one plays a whole match of two bots, with no browser, no account and no Docker. Exit code 0: the match ended by itself.
`--json` prints one event a line. Then let the person look at it in browser tabs: `arena dev . --page web --late-join`.

## Rules that break games when they are not kept

- **One server plays five matches at once.** Everything a match has is in `room`; nothing of a match in a package variable.
- **A player is let in only after `slot.Join` said yes** to their seat.
- **The server decides.** A client says what it wants to do (`input`), never where it is or what it scored.
- **Tell the players how it ended in `Ended`**: `Send`, then `Close`.
- **A message changes in two places**: `wire/wire.go` and `web/game.js`, and in `bot/` if the bot uses it.
- **`web/sdk/` is FluxArena's.** Do not edit it. Its calls are in the
  [guide](https://github.com/RunOnFlux/arena-oss/blob/main/docs/web-sdk.md); `web/sdk/index.js` has all but lobbies, chat and voice.
- **The page asks `arena.json`** for the API's address, the client key and the queue. Never write them into the page.
- **Secrets:** a token (`ak_...`) stays in the environment variable `ARENA_TOKEN`; never print one. A server key (`sk_...`) never goes
  into `web/`: every player can read it.
- `go.mod` pins FluxArena's version, and `web/sdk/` is of that version. To raise them, take `web/sdk/` from a new folder that
  `arena init` of the newer version makes, and the version from its `go.mod`.

## Before you write a part yourself

The framework has places shared by people and AI players, a countdown, a vote and checks against cheats
([`framework/match`](https://github.com/RunOnFlux/arena-oss/blob/main/docs/framework.md#parts-for-a-match)); the platform has saves,
leaderboards, live config, lobbies, chat and voice
([what else a game may want](https://github.com/RunOnFlux/arena-oss/blob/main/docs/ai-agents.md#8-what-else-a-game-may-want)).

## Putting it online

[The guide for agents](https://github.com/RunOnFlux/arena-oss/blob/main/docs/ai-agents.md) has every step from here on: the game,
the upload, the release to staging, a match. An error code you do not know is in
[errors.md](https://github.com/RunOnFlux/arena-oss/blob/main/docs/errors.md).
