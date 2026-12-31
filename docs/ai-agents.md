# From an empty folder to a live match, for an AI agent

Every step an AI agent takes to put a new multiplayer game on FluxArena, with what each command prints. About ten commands,
no Docker needed. A step that fails gives a code: look it up in [errors.md](errors.md).

- **You are the agent.** Replace what is in `<angle brackets>`. Never print a token or paste one into the conversation.
- **Versions.** `arena init` needs a CLI newer than v0.17.2; an older one prints its usage instead. Install it again as in step 2.
- **What was run.** Steps marked *run* were run on Linux and show their real output. Those marked *not run* are written
  from the code. On Windows, `arena build` and `arena dev` with bots were run, on another game; the other
  Windows commands were not.

| Step | Where | Costs money |
| --- | --- | --- |
| [1. Connect](#1-connect) | A person, then you | No |
| [2. Make the server](#2-make-the-server), and [play it](#play-it-here-first) | Your machine | No |
| [3. Build and check it](#3-build-and-check-it) | Your machine | No |
| [4. Send it](#4-send-it) | CLI or MCP | No |
| [5. Release it to staging](#5-release-it-to-staging) | MCP | No |
| [6. Play a match](#6-play-a-match) | Your machine, and a server in staging | Yes: the match |
| [7. Go live](#7-go-live) | MCP | Yes: the matches played |

## 1. Connect

**A person does this once.** In the console, **Developers › AI agents**, they connect an agent with the role *developer*. A
*developer* cannot create a game, so for a new one they also create it there and give you its ID, `prj_…`; an agent with the role *admin*
creates it itself. The token, `ak_…`, is shown once. They also give you the API's address, `<api>`, such as `https://<domain>`.

Put the token in an environment variable, where both the MCP client and the CLI find it.

Linux and macOS:

```sh
export ARENA_TOKEN='<ak_...>' ARENA_API='<api>'
```

Windows, PowerShell:

```powershell
$env:ARENA_TOKEN = '<ak_...>'; $env:ARENA_API = '<api>'
```

Add the MCP server. For Claude Code, a file `.mcp.json` in the project's folder keeps the token out of the file (*not
run*):

```json
{
  "mcpServers": {
    "fluxarena": {
      "type": "http",
      "url": "<api>/mcp",
      "headers": { "Authorization": "Bearer ${ARENA_TOKEN}" }
    }
  }
}
```

**Then restart the client**, from a shell that has the variable. A client reads its MCP servers when it starts, so a server
added while it runs has no tools. Check before you go on:

1. `/mcp` in Claude Code lists `fluxarena` as connected.
2. You have tools such as `whoami`, `create_game` and `add_build`. If not, the client was not restarted, or the token was not
   in its shell.
3. Call `whoami`. It names you, your role, and the games you may see.

No MCP? The CLI sends code with the same token (step 4). Releases then happen in the console.

## 2. Make the server

*Run on Linux.* You need Go, in the version [`go.mod`](../go.mod) names or newer. Install the CLI, then let it make the game: a
small one that works, with a server, a page, a bot and tests, to change into yours.

Linux and macOS:

```sh
go install github.com/runonflux/arena-oss/cli@latest
mv "$(go env GOPATH)/bin/cli" "$(go env GOPATH)/bin/arena"
export PATH="$PATH:$(go env GOPATH)/bin"
arena init web-game my-game
cd my-game
```

Windows, PowerShell (*not run*):

```powershell
go install github.com/runonflux/arena-oss/cli@latest
Move-Item -Force "$(go env GOPATH)\bin\cli.exe" "$(go env GOPATH)\bin\arena.exe"
$env:PATH += ";$(go env GOPATH)\bin"
arena init web-game my-game
cd my-game
```

`arena init` writes the files, pins FluxArena's version to the CLI's own in `go.mod`, and prints the next commands. It never writes into
a folder that holds anything. `--module <path>` names the Go module; without it, it is `example.com/my-game`. The MCP tool
`scaffold` answers these commands too, since the server cannot write to your machine.

| File | What |
| --- | --- |
| `game/`, `wire/`, `main.go` | The server, on FluxArena's framework: players move dots in a field they share |
| `web/` | The page, on the [Web SDK](web-sdk.md), whose files are in `web/sdk/` |
| `bot/` | A player that needs no browser |
| `queue.json` | A queue's config, for `save_queue` or the console |
| `README.md`, `AGENTS.md` | Each command, and what an AI agent needs to know |

The rest of this page runs `arena` in the game's folder. In a checkout of this repository, `make build` makes the same command as
`bin/arena`.

### Play it here first

`arena dev` plays the game on your own machine, with a stand-in for FluxArena: no account, no token, no upload, no Docker.

**You, without a browser:** one match of two bots, and an exit code (*run on Linux; on Windows with another game*):

```sh
arena dev . --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1 --timeout 2m
```

```text
arena | open http://localhost:8787
arena | building
arena | built in 3.1 s
arena | starting the server
arena | running: 5 matches at once. Players connect by webtransport:/play, ws:/play (our framework's default)
arena | match m_…VBRM8B formed: p_…MDKVQN, p_…YGWGQ0
arena | match m_…VBRM8B: p_…MDKVQN joined
arena | match m_…VBRM8B: p_…YGWGQ0 joined
bot 2 | played 5s, with at most 2 in the field
bot 1 | played 5s, with at most 2 in the field
arena | match m_…VBRM8B: p_…YGWGQ0 left (disconnected)
arena | match m_…VBRM8B: p_…MDKVQN left (disconnected)
arena | match m_…VBRM8B ended after 6 s: completed {"data":{"playersAtEnd":0},"players":[]}
```

The server's own lines, `game  | …`, are left out here. Exit code 0: the match ended by itself. Add `--json` for one event a line.

**A person, in a browser:** `arena dev . --page web --late-join`, then open `http://localhost:8787`, press *Add a player* twice, and
*Play* in both tabs. Leave it running: each file you save is built, and the next match plays it. [arena-dev.md](arena-dev.md) has
every flag, and what only staging plays.

### Change it into your game

Change `game/game.go`, and with it `wire/`, `web/game.js`, `bot/` and the tests. [framework.md](framework.md) explains each part.
Three rules break games most often:

- Keep a match's state in its own value. One server plays five matches at once.
- Admit a player only after `Slot.Join` says yes.
- Tell the players how it ended in `Ended`: `Send` the result, then `Close`. Players who still send get it too.

And one for a game people compete in: **let the server move the players**, as this one does. If clients must say where they are,
[check it](framework.md#checks-against-cheats).

**A game with AI players, late joiners, a start countdown or a vote?** Do not write those parts: the framework has them
([parts for a match](framework.md#parts-for-a-match)). Two other games of this repository show more, each with a page (`page/`) and a
bot: [`examples/coins`](../examples/coins), a race for coins in one file, has a winner, results, saves and leaderboards, and
[`examples/planes`](../examples/planes), a small air battle, has AI players that people take over. To start from one, copy it
instead of `arena init`:

```sh
mkdir my-game && cd my-game
go mod init example.com/my-game
go get github.com/runonflux/arena-oss@latest
cp -r "$(go list -m -f '{{.Dir}}' github.com/runonflux/arena-oss)"/examples/coins/. .
chmod -R u+w .
go mod tidy
```

**A game whose server is not in Go** skips the framework. Copy [`examples/dotnet-server`](../examples/dotnet-server) for C#, or make the
[contract's calls](game-server.md#the-arena-contract) from C++ or your engine; build it with your own tools for linux/amd64, then pack it
with `arena build <folder> --runtime native --entry <program>` in the next step. The rules it must keep, and how to deploy it, are in
[deploy.md](deploy.md#a-native-linux-server).

## 3. Build and check it

Build (*run*):

```sh
arena build .
```

```text
my-game.arenabundle
  runtime  go (runtimeApi 1)
  size     9133300 bytes (16623512 unpacked)
  sha256   12a087bd42f436c87a4dc84dba60b2e5bd992abaeb10e6b2d35191c9be28d7aa
  on FluxArena's framework, go/0.9.0: deploy this file with --framework go/0.9.0
```

Check it, if this machine has Docker:

```sh
arena check .
```

*Run on Linux, on `examples/coins`, with the images named by `--images`.* It takes three to four minutes; the first time, a
release of the CLI also builds two images, some minutes more. Shortened:

```text
  pass    item 1 ports          the game's ports listen on 0.0.0.0 within 1m0s: …
  pass    item 2 hello          hello is valid against the contract's schema: …
  not run item 4 seat           a player whose seat the agent refuses is not admitted: …
  pass    item 8 reset          after match/ended says reset, the game takes the next match without a restart: …
  pass    item 12 several matches the game plays its build's matches at once and keeps them apart: …
does not pass: 1 check(s) failed or could not run
arena check: everything that could run passed. The seat check needs a player: …
```

**Read the last line and the exit code, 0.** Item 4 needs a player, and there is none here, so *does not pass* above it is
expected. Any `fail`, and exit code 1, is yours to fix: [what each item wants](errors.md#a-builds-check).

**Without Docker, skip this step.** FluxArena runs the same checks on a server when you first release the build.

## 4. Send it

First the game, once, unless a person made it in the console. With MCP and the role *admin* (*run on FluxArena's simulated
platform*; with *developer* the answer is `permission_denied`):

1. `create_game` with `{"name": "<name>", "kind": "web_multiplayer", "dry_run": true}`, then without `dry_run`. Keep the
   `prj_…` ID: it is the `game_id` of every other tool, and the CLI's `--project`.

Then upload and add the build in one command (*not run against FluxArena; its output is from the CLI's tests*):

```sh
arena deploy --upload . --project <prj_...>
```

```text
uploading …/server.arenabundle (9133300 bytes, sha256 12a0…)
on FluxArena's framework, go/0.9.0
bld_...
  code     cv_... (sha256 12a0…)
  matches  5 per server, on 5 ports
  players  connect by webtransport:/play, ws:/play (our framework's default)
```

Keep the `bld_…` ID. Leave out `--wait`: it follows the build's check, which starts only with the first release.

- **To choose the settings with `add_build` instead**, stop after the upload, and give the tool the `cv_…` ID as
  `code_version_id`, and the `framework` it names:

  ```sh
  arena deploy --upload . --upload-only --project <prj_...>
  ```

  ```text
  cv_...
    sha256   12a0…
    on FluxArena's framework, go/0.9.0: say so when you add the build
  ```

- **Without the CLI**, use `upload_code`, `curl` for each part, `complete_code_upload`, then `add_build`. The tools say how.
- **In Git Bash on Windows**, set `MSYS_NO_PATHCONV=1` before a command with `--transport ws:/play`, or the shell may rewrite
  the path.

Look at the longest match before you go on: a build without `--max-match` takes the current build's, or the default.

## 5. Release it to staging

*Not run.* All with MCP:

1. `get_game`: is a region on in `staging`? If not, `set_region` with `{"env": "staging", "region": "<region>", "enabled": true,
   "dry_run": true}`, then the same with the `plan` it answered and no `dry_run`. Matches are played only in regions that are
   on. No server starts for it: a match gets one when it begins.
2. `release` with `{"env": "staging", "build_id": "<bld_...>", "dry_run": true}`. Show the user the preview.
3. `release` again with the `plan`, without `dry_run`. Keep the `rel_…` ID.
4. `get_release` with `wait_seconds`, again and again until it has ended. `now` says in a line which step it is at. The first
   release checks the build on a server, so it takes some minutes, and it may wait for a free server first.
5. `status`: `current_build` of `staging` is your build. `list_servers` is often empty, and that is no fault: it lists only
   the servers that run your game now.

With the CLI, `arena release <bld_...> --env staging --wait` does steps 2 to 4, without the preview, and exits 0 once staging runs the
build ([deploy.md](deploy.md#release-it)).

`check_failed`? `get_build` shows each item with its reason. Fix the code, add a **new** build and release that.

## 6. Play a match

*The bots were run against `arena dev`, with the same variables, not against FluxArena.*

First without players: `start_test_match` puts bots' tickets in staging's queue. No bot connects, but `list_matches` with
`env: staging` must show the match on a server. The first one may wait a little for it. It lists the matches played now; `ended: true`
lists those that are over.

Then with players. `create_client_key` with `{"env": "staging", "name": "test"}` answers a key, `ck_…`. It is public: it
ships inside your game. The game's own bot signs in as a guest and queues with it. Two of them make a match.

Linux and macOS:

```sh
export ARENA_CLIENT_KEY='<ck_...>'
go run ./bot -for 20s & go run ./bot -for 20s; wait
```

Windows, PowerShell, in two windows (*not run*):

```powershell
$env:ARENA_CLIENT_KEY = '<ck_...>'; go run ./bot -for 20s
```

```text
played 20s, with at most 2 in the field
played 20s, with at most 2 in the field
```

`ARENA_API` is still set from step 1. A line about a *receive buffer size* before these is no fault.

For people, publish the page on the game's staging link, and give them the link it prints (*not run against FluxArena*). A game
created as `web_multiplayer` has **Web game hosting** on; another one needs `enable_module` with `webgames` first.

```sh
arena deploy --web web --project <prj_...> --client-key <ck_...> --queue default
```

`list_matches` with `env: staging` and `ended: true` shows the match, and `get_logs` what your server printed. [Your browser game](deploy.md#your-browser-game) has the rest
about pages.

## 7. Go live

*Run on FluxArena's simulated platform.* The same as steps 5 and 6 with `env: production`: a region on, `release` of the **same** build, and a client key for
production in your game. The build passed its check already, so it is not checked again.

- `confirmation_required` means that a member must confirm it. Give the user the ID, `cnf_…`: they confirm it in the console,
  **Developers › AI agents**. `get_confirmation` with `wait_seconds` waits for them. Once they confirmed, make the same call with
  `confirmation_id`. It works once: when an answer is lost, look at `list_releases` before you ask again.
- To go back: `rollback`, with `dry_run` first.

A new version is steps 3, 4, 5 and 7 again. Test it in staging first: a new build that keeps the server's size and ports changes
the servers' code in place.

### What it costs

*Not run.* A game's servers cost for the time somebody plays on them, once however many matches a server runs. Checks, waiting
servers and matches with nobody in them cost nothing; a server the studio reserved costs all the time. What the game's modules
use is counted for each.

- `get_usage` shows what was used and what it costs by day, the prices, and the game's caps. Where it says `no price is set yet`,
  nothing was decided: do not call it free.
- `set_spending_cap` sets the most a game may spend in a day or a month (UTC), or lowers a cap. Ask the user for the amount first.
  Only a member raises or removes a cap, in *Billing › Usage*.
- At a cap no new match starts: tickets fail with `spend_cap_reached`, which cost nothing, and running matches play on. Do not
  ask again in a loop; tell the user.

## 8. What else a game may want

Each is a module of the game: turn it on with `enable_module` when it is needed, then follow its guide. `arena dev` plays them all
without an account.

| The game wants | Module | How |
| --- | --- | --- |
| Rooms that players open, find and start | `matchmaking` | [Lobbies](web-sdk.md#lobbies) |
| Friends to play and write together | `chat` | [Chat](web-sdk.md#chat) |
| Voice and text in a match | `voice`, `chat` | `comms` under `arena` in the queue's config, with `save_queue`, whose `warning` says when a module is off; then [Voice](web-sdk.md#voice) |
| Progress on every device | `playerdata` | [Saves](web-sdk.md#saves) |
| Settings, counters and unlocks of a player | `playerdata` | [Keys](web-sdk.md#keys) |
| Values to change while the game runs | `playerdata` | `publish_live_config`, then [Live config](web-sdk.md#live-config). A studio may keep publishing to its members |
| Best players, weekly seasons | `playerdata` | `create_leaderboard`, then [Leaderboards](web-sdk.md#leaderboards) and the [form of results](game-server.md#results) |
| A link that opens the game | none | [Your browser game](deploy.md#your-browser-game) |

The SDK is for browsers. **A Unity game** has [an SDK of its own](unity.md), a preview: it has not been tried inside Unity, and
connecting needs Unity 6.7 LTS or newer. A client in another language makes the same calls, which each guide names or
[player-flow.md](player-flow.md) shows.
