# FluxArena sample web game

A small multiplayer game in the browser: players open a page, are matched, and move their dots in a field they share. The
server is written in Go on FluxArena's framework, the page in plain JavaScript on its Web SDK. It is yours: change all of it.

You need [Go](https://go.dev/dl/) and the `arena` command, which made this folder. Run everything below in this folder.

## Play it on your computer

```sh
arena dev . --page web --late-join
```

Open the address it prints and press *Add a player* twice: each player is a browser tab. Press *Play* in both, and
move with the arrow keys. Leave it running. Each file you save is built, and the next match plays it. No account and no Docker.

Without a browser, two bots play one match, and the exit code is 0 when it ended by itself:

```sh
arena dev . --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1 --timeout 2m
```

## Test and check it

```sh
go test ./...
arena build .
arena check .
```

`arena build` packs the server as FluxArena runs it. `arena check` runs it as on a server and needs Docker; without Docker,
leave it out, since FluxArena checks each build too.

## Put it online

Create the game in the console, or let your AI agent do it with `create_game` (its kind `web_multiplayer` has what this game needs), and
turn on a region. Then, with a token in `ARENA_TOKEN` and the API's address in `ARENA_API`:

```sh
arena deploy --upload . --project <prj_...>
arena deploy --web web --project <prj_...> --client-key <ck_...> --queue default
```

The first adds a build of the server, which you release to staging with `arena release <bld_...> --env staging`, in the console or
through your agent. The second publishes the page on your staging link and prints it. The client key is public and made for that; a
server key (`sk_...`) never goes into `web/`.

## What is here

| File | What |
| --- | --- |
| `game/game.go` | The server's rules: who comes in, what moves, when a match ends |
| `wire/wire.go` | What the page and the server say to each other |
| `web/` | The page. `web/sdk/` is FluxArena's Web SDK, not to be changed |
| `bot/` | A player without a browser |
| `main.go` | Starts the server |
| `queue.json` | A queue for it: 2 to 8 players, 5 seconds to gather, late join. The built-in queue `default` works without it |
| `AGENTS.md` | What an AI agent needs to know |

**`queue.json`** is the config of a matchmaking queue. Paste it into a new queue in the console (*Matchmaking › Queues*), or let your agent send it with
`save_queue`. The same on your computer:

```sh
arena dev . --page web --players 8 --min-players 2 --start-after 5s --late-join
```

## Guides

[From an empty folder to a live match](https://github.com/RunOnFlux/arena-oss/blob/main/docs/ai-agents.md),
[`arena dev`](https://github.com/RunOnFlux/arena-oss/blob/main/docs/arena-dev.md),
[the framework](https://github.com/RunOnFlux/arena-oss/blob/main/docs/framework.md),
[the Web SDK](https://github.com/RunOnFlux/arena-oss/blob/main/docs/web-sdk.md),
[deploying](https://github.com/RunOnFlux/arena-oss/blob/main/docs/deploy.md),
[every error code](https://github.com/RunOnFlux/arena-oss/blob/main/docs/errors.md).
