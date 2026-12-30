# From an empty folder to a live match, for an AI agent

Every step an AI agent takes to put a new multiplayer game on FluxArena, with what each command prints. About ten commands,
no Docker needed. A step that fails gives a code: look it up in [errors.md](errors.md).

- **You are the agent.** Replace what is in `<angle brackets>`. Never print a token or paste one into the conversation.
- **Versions.** `arena check`, `arena deploy --upload-only` and bundles built on Windows need a CLI newer than v0.9.1,
  `arena dev` and the coins game's page and bot one newer than v0.10.0, `examples/planes` and `framework/match` one newer than
  v0.11.0.
- **What was run.** Steps marked *run* were run on Linux and show their real output. Those marked *not run* are written
  from the code. On Windows, building a game and `arena dev` with bots were run; the other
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

**A person does this once.** In the console, **Developers › AI agents**, they connect an agent with the role *developer*. The
token, `ak_…`, is shown once. They also give you the API's address, `<api>`, such as `https://<domain>`.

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

*Run on Linux.* You need Go, in the version [`go.mod`](../go.mod) names or newer. Start from
[`examples/coins`](../examples/coins), a small whole game: players race for coins, and the first to five wins.

Linux and macOS:

```sh
mkdir my-game && cd my-game
go mod init example.com/my-game
go get github.com/runonflux/arena-oss@latest
cp -r "$(go list -m -f '{{.Dir}}' github.com/runonflux/arena-oss)"/examples/coins/. .
chmod -R u+w .
go mod tidy
go test .
```

Windows, PowerShell:

```powershell
mkdir my-game; cd my-game
go mod init example.com/my-game
go get github.com/runonflux/arena-oss@latest
Copy-Item -Recurse "$(go list -m -f '{{.Dir}}' github.com/runonflux/arena-oss)\examples\coins\*" .
Get-ChildItem -Recurse -File | ForEach-Object { $_.IsReadOnly = $false }
go mod tidy
go test .
```

The test plays whole matches on your machine, over real connections, and takes about half a minute:

```text
ok  	example.com/my-game	25.540s
```

The folder also has the game's page, `page/`, and a player that needs no browser, `bot/`.

### Play it here first

`arena dev` plays the game on your own machine, with a stand-in for FluxArena: no account, no token, no upload, no Docker.
Install the CLI into the project:

```sh
GOBIN="$PWD/bin" go install github.com/runonflux/arena-oss/cli@latest && mv bin/cli bin/arena
```

```powershell
$env:GOBIN = "$PWD\bin"; go install github.com/runonflux/arena-oss/cli@latest; Move-Item -Force bin\cli.exe bin\arena.exe
```

On Windows, write `bin\arena.exe` where this page says `bin/arena`. *The match of two bots below was run
on Windows too.*

**You, without a browser:** one match of two bots, and an exit code (*run on Linux, on a build of this repository*):

```sh
bin/arena dev . --bots 2 --bot-cmd "go run ./bot" --exit-after 1 --timeout 2m
```

```text
arena | open http://localhost:8787
arena | building
arena | built in 1.3 s
arena | starting the server
game  | 2026/12/25 11:05:58 INFO slot certificate loaded sha256=4d0073ecad8d63204b67b209baf2041f48753a777be4da55df4444346244f964 expires=2027-01-07T17:05:58.000Z
arena | running: 5 matches at once. Players connect by webtransport:/play, ws:/play (our framework's default)
game  | 2026/12/25 11:05:58 INFO ready for matches level=1
arena | match m_…G855N1 formed: p_…YAAVD0, p_…XQC8VS
game  | 2026/12/25 11:05:59 INFO match started match=m_01MAQ2N8VS48TNJ2QCH5G855N1 players=2
game  | 2026/12/25 11:06:00 INFO serving the slot certificate sha256=4d0073ecad8d63204b67b209baf2041f48753a777be4da55df4444346244f964
arena | match m_…G855N1: p_…YAAVD0 joined
arena | match m_…G855N1: p_…XQC8VS joined
bot 1 | the winner is p_68135SPN2DK1D37JBYHPYAAVD0
bot 2 | the winner is p_68135SPN2DK1D37JBYHPYAAVD0
arena | match m_…G855N1 ended after 9 s: won {"coins":{"p_0J0PY3H4SQ2KCEM8XT5VXQC8VS":2,"p_68135SPN2DK1D37JBYHPYAAVD0":5},"winner":"p_68135SPN2DK1D37JBYHPYAAVD0"}
game  | 2026/12/25 11:06:08 INFO match ended match=m_01MAQ2N8VS48TNJ2QCH5G855N1 reason=won next=reset
```

Exit code 0: the match ended by itself. Add `--json` for one event a line.

**A person, in a browser:** `bin/arena dev . --page page`, then open `http://localhost:8787` and press *Add a player* twice.
Leave it running: each file you save is built, and the next match plays it. [arena-dev.md](arena-dev.md) has every flag, and
what only staging plays.

**A game with AI players, late joiners, a start countdown or a vote?** Do not write those parts: the framework has them
([parts for a match](framework.md#parts-for-a-match)). [`examples/planes`](../examples/planes), a small air battle, uses them
all, with a page and a bot. Read it, or start from it instead of coins: put `planes` for `coins` in step 2.

Now change `main.go` into your game, and `main_test.go`, `page/` and `bot/` with it. [framework.md](framework.md) explains each part. Three rules
break games most often:

- Keep a match's state in its own value. One server plays five matches at once.
- Admit a player only after `Slot.Join` says yes.
- Tell the players how it ended in `Ended`: `Send` the result, then `Close`. Players who still send get it too.

And one for a game people compete in: **let the server move the players**, as coins does. If clients must say where they are,
[check it](framework.md#checks-against-cheats).

**A game whose server is not in Go** skips the framework. Copy [`examples/dotnet-server`](../examples/dotnet-server) for C#, or make the
[contract's calls](game-server.md#the-arena-contract) from C++ or your engine; build it with your own tools for linux/amd64, then pack it
with `bin/arena build <folder> --runtime native --entry <program>` in the next step. The rules it must keep, and how to deploy it, are in
[deploy.md](deploy.md#a-native-linux-server).

## 3. Build and check it

With the CLI of [step 2](#play-it-here-first), build (*run*):

```sh
bin/arena build .
```

```text
my-game.arenabundle
  runtime  go (runtimeApi 1)
  size     9101843 bytes (16559712 unpacked)
  sha256   b5c8c894c76206f8a9550a3046cf3ca55cd1eeff9a481f44bccf33d6d8d8a687
  on FluxArena's framework, go/0.9.0: deploy this file with --framework go/0.9.0
```

Check it, if this machine has Docker:

```sh
bin/arena check .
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

First the game, once. With MCP (*not run*):

1. `create_game` with `{"name": "<name>", "kind": "web_multiplayer", "dry_run": true}`, then without `dry_run`. Keep the
   `prj_…` ID: it is the `game_id` of every other tool, and the CLI's `--project`.

Then upload and add the build in one command (*not run against FluxArena; its output is from the CLI's tests*):

```sh
bin/arena deploy --upload . --project <prj_...>
```

```text
uploading …/server.arenabundle (9101843 bytes, sha256 b5c8…)
on FluxArena's framework, go/0.9.0
bld_...
  code     cv_... (sha256 b5c8…)
  matches  5 per server, on 5 ports
  players  connect by webtransport:/play, ws:/play (our framework's default)
```

Keep the `bld_…` ID. Leave out `--wait`: it follows the build's check, which starts only with the first release.

- **To choose the settings with `add_build` instead**, stop after the upload, and give the tool the `cv_…` ID as
  `code_version_id`, and the `framework` it names:

  ```sh
  bin/arena deploy --upload . --upload-only --project <prj_...>
  ```

  ```text
  cv_...
    sha256   b5c8…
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

`check_failed`? `get_build` shows each item with its reason. Fix the code, add a **new** build and release that.

## 6. Play a match

*The program was run against the game of step 2 with a stand-in for the API, not against FluxArena.*

First without players: `start_test_match` puts bots' tickets in staging's queue. No bot connects, but `list_matches` with
`env: staging` must show the match on a server. The first one may wait a little for it.

Then with players. `create_client_key` with `{"env": "staging", "name": "test"}` answers a key, `ck_…`. It is public: it
ships inside your game. Save this as `players/main.go`. It signs in two guests, queues them, and plays the race:

```go compile
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var both sync.WaitGroup
	for _, name := range []string{"ann", "bob"} {
		both.Go(func() {
			winner, err := race(ctx, name)
			if err != nil {
				log.Fatalf("%s: %v", name, err)
			}
			fmt.Printf("%s: the winner is %s\n", name, winner)
		})
	}
	both.Wait()
}

// race plays one match as a guest, and answers who won.
func race(ctx context.Context, name string) (string, error) {
	c := api.New(api.Options{URL: os.Getenv("ARENA_API"), ClientKey: os.Getenv("ARENA_CLIENT_KEY"),
		DeviceID: fmt.Sprint(name, time.Now().UnixNano())})
	me, err := c.SignIn(ctx)
	if err != nil {
		return "", err
	}
	ticket, err := c.CreateTicket(ctx, "default")
	if err != nil {
		return "", err
	}
	ticket, err = c.Wait(ctx, ticket.TicketID, func(t *api.Ticket) { fmt.Println(name, t.State) })
	if err != nil {
		return "", err
	}
	conn, _, err := play.Join(ctx, ticket.Assignment, me.PlayerID, play.Options{})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	for {
		got, err := conn.Receive(ctx)
		if err != nil {
			return "", err
		}
		var m struct {
			Type, Winner string
			Coin         struct{ X, Y float64 }
		}
		if err := json.Unmarshal(got.Data, &m); err != nil {
			return "", err
		}
		switch m.Type {
		case "state": // run to the coin
			move, _ := json.Marshal(map[string]any{"type": "move", "x": m.Coin.X, "y": m.Coin.Y})
			_ = conn.Send(move) // a refused one shows in Receive
		case "ended":
			return m.Winner, nil
		}
	}
}
```

Linux and macOS:

```sh
go mod tidy
ARENA_CLIENT_KEY='<ck_...>' go run ./players
```

Windows, PowerShell:

```powershell
go mod tidy
$env:ARENA_CLIENT_KEY = '<ck_...>'; go run ./players
```

Both print the same winner:

```text
ann TICKET_STATE_SEARCHING
bob TICKET_STATE_SEARCHING
ann TICKET_STATE_HOST_ASSIGNED
bob TICKET_STATE_HOST_ASSIGNED
bob: the winner is p_...
ann: the winner is p_...
```

`list_matches` shows the match ended, and `get_logs` what your server printed. For a page in a browser, use the
[Web SDK](web-sdk.md) with the same calls.

## 7. Go live

*Not run.* The same as steps 5 and 6 with `env: production`: a region on, `release` of the **same** build, and a client key for
production in your game. The build passed its check already, so it is not checked again.

- `confirmation_required` means that a member must confirm it. Give the user the ID, `cnf_…`. Once they confirmed, make the
  same call with `confirmation_id`.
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
| Voice and text in a match | `voice`, `chat` | `comms` under `arena` in the queue's config, with `save_queue`; then [Voice](web-sdk.md#voice) |
| Progress on every device | `playerdata` | [Saves](web-sdk.md#saves) |
| Settings, counters and unlocks of a player | `playerdata` | [Keys](web-sdk.md#keys) |
| Values to change while the game runs | `playerdata` | `publish_live_config`, then [Live config](web-sdk.md#live-config). A studio may keep publishing to its members |
| Best players, weekly seasons | `playerdata` | `create_leaderboard`, then [Leaderboards](web-sdk.md#leaderboards) and the [form of results](game-server.md#results) |
| A link that opens the game | none | [Your browser game](deploy.md#your-browser-game) |

The SDK is for browsers. **A Unity game** has [an SDK of its own](unity.md), a preview: it has not been tried inside Unity, and
connecting needs Unity 6.7 LTS or newer. A client in another language makes the same calls, which each guide names or
[player-flow.md](player-flow.md) shows.
