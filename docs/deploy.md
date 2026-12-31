# Deploying your game server

How to put your game server on FluxArena: as Go code or as an image, how to check it first, its settings, and how to
release it. You do all of it yourself, in the console, with the `arena` CLI, or through an AI agent.

An AI agent starts at [ai-agents.md](ai-agents.md): every step from an empty folder, with its commands. `arena init web-game <folder>`
makes a small game that deploys as code, page included, to start from. A code you don't know
is in [errors.md](errors.md).

Related: [game-server.md](game-server.md), [transports.md](transports.md), [player-flow.md](player-flow.md).

## Code or image

| Your server | Send | You need |
| --- | --- | --- |
| Go, without cgo | **Code**: `arena build` compiles it and packs it into one `.arenabundle` file | Go and the [`arena` CLI](ai-agents.md#2-make-the-server) |
| A Linux server in C, C++, .NET, Godot or another engine | **Code** too: `arena build --runtime native` checks the folder you built and packs it ([below](#a-native-linux-server)) | Your own build tools and the CLI |
| Anything else: a script, a server that needs programs or libraries of a whole system | **An image** you push to a registry | Docker |

With [our framework](framework.md) or without it, a Go server can go as code. Code needs no Docker and no registry: we
run it on our own runtime image.

```sh
arena build ./my-server        # writes my-server.arenabundle, to upload in the console
```

Or build, upload and add it in one command, with a token in `ARENA_TOKEN` and the API's address in `ARENA_API`:

```sh
arena deploy --upload ./my-server --project <prj_...>
```

`--upload-only` uploads the code, prints its code version's ID (`cv_...`) and adds no build, for one you or your agent add
with settings of their own. Then [release it](#release-it).

## A native Linux server

A server that your own tools compile for Linux goes as code as well: no Docker, no registry, and the same servers as every
other game. Put everything it needs in one folder, then:

```sh
arena build ./out --runtime native --entry server          # writes server.arenabundle
arena check server.arenabundle                             # needs Docker
arena deploy --upload server.arenabundle --project <prj_...> --framework none --port udp:play --transport udp
```

`--entry` is the server's program inside the folder. Give it arguments with `--arg`, once for each: `--arg=--headless`.
If adding the build answers `unknown_runtime`, native servers are not switched on yet: send an image.

| Your server must | Because |
| --- | --- |
| Be a **linux/amd64 program**, not a script | The runtime has no shell. Make what the script did part of the program, or `--arg`s |
| Need **glibc 2.41 or older**, and libstdc++ of GCC 14 or older | That is what the runtime has. Build on Debian 13, Ubuntu 24.04 or older. `arena build` names the file and the version when it is newer |
| **Bring its other libraries**, beside the program | The runtime has the C and C++ libraries, zlib, zstd and OpenSSL 3, and nothing else. Libraries in the program's own folder are found by themselves; `arena build` names one that is missing |
| Listen on the ports in **`ARENA_PORTS`**, on every interface | The first is 7001 |
| Write only in `/data/home` (its working folder), `/data/tmp`, `/data/logs` and `/data/crash` | Everything else is read-only |
| Speak the [Arena Contract](game-server.md#the-arena-contract) at level 1 | It runs beside our agent, at `AGENT_URL` |

By toolchain:

- **C and C++:** `gcc` or `clang` on one of the systems above. Copy a library that is not in the list next to the program.
- **.NET:** publish self-contained, for `linux-x64`, with `InvariantGlobalization` on, as
  [`examples/dotnet-server`](../examples/dotnet-server) does. The runtime has no ICU: without that setting .NET does not start.
  A copy of ICU in the folder works too.
- **Godot 4:** export with the *Linux* preset as a dedicated server, x86_64, and run it with `--arg=--headless`. Keep the
  `.pck` beside the program, or embed it. Turn on *Project Settings › Application › Run › Flush stdout on print*, or an exported
  server's `print` stays in its buffer and never reaches your logs.

What the server finds when it runs is in
[the process contract](../launcher/README.md#what-your-server-finds-on-a-runtime-the-process-contract).

## Your browser game

A game that players open in a browser needs no web host of your own. Give the folder it is built into, the one with
`index.html`, or a ZIP of it:

```sh
arena deploy --web ./dist --project <prj_...> --client-key <ck_...> --queue <name>
```

Your game needs **Web game hosting** switched on, once: in the console under **Web game**, or by your agent with
`enable_module`. The command uploads the game, publishes it on your staging link and prints the link. The page finds the API's address, the client key
and the queue in `/arena.json` on its own link, as [with `arena dev`](arena-dev.md), so the same files work on both.

- **`--web-env production`** publishes on the production link. `none` only uploads.
- **The links never change.** A new version shows the next time a player loads the page.
- **Each game has an address of its own**, so no other game's page can read what yours stores in the browser.
- **Left out:** files and folders whose name starts with a dot, such as `.env` and `.git`. A link to another file is refused.
- **`--client-key` and `--queue`** are kept from the last time when you leave them out. Never put a server key (`sk_...`) in
  the game's files: every player can read them.

## The image

For a server you send as an image.

| Rule | Why |
| --- | --- |
| **`linux/amd64`**, alone or in a multi-platform image that includes it | Flux nodes are amd64; a build without it is refused |
| **A fixed tag, new for every version**: `<namespace>/<repository>:<tag>`, never `latest`, never a tag pushed twice | A build is the image's digest when it is added; Flux redeploys a server whose image digest changes, so a moved tag would restart servers mid-match. `latest` is refused |
| **Public**: anyone can pull it without logging in | Servers pull your image with no credentials |
| **A non-root user**: `USER 65532:65532`, or a named user listed in the image's `/etc/passwd` | The agent gives `/data/.arena` to your image's user; a named user it cannot find refuses the build |
| **Starts with no arguments** | Servers run your `ENTRYPOINT` and `CMD` as they are; put flags in `CMD` |
| **Listens on its declared ports on every interface**, both sides of a port your transports need ([transports.md](transports.md)) | Players and the agent come from outside the container |
| **Reads its volume at `/data`**, and the slot certificate from `/data/.arena/tls` when it uses one | No variable names the folder ([game-server.md](game-server.md#where-it-runs)) |

The sample builds one this way, `FROM scratch` with a static Go binary
([`images/webgame/Dockerfile`](../images/webgame/Dockerfile)):

```dockerfile
FROM scratch AS game
COPY --from=build /out/web-game /web-game
USER 65532:65532
EXPOSE 7001/tcp 7001/udp
ENTRYPOINT ["/web-game"]
```

Build and push it for amd64 even from another machine:

```sh
docker buildx build --platform linux/amd64 -t <namespace>/<repository>:<version> --push .
```

Then add it as a build, with a token in `ARENA_TOKEN` and the API's address in `ARENA_API`:

```sh
bin/arena deploy --image <namespace>/<repository>:<version> --project <prj_...> --port 7001/udp:game --size s
```

- **`--port`** is `<number>/<udp|tcp|both|ws>:<name>`, once for each port. The name may be left out, and the protocol too:
  `--port 7001` gets the one your [transports](#how-players-connect) need.
- **An image runs only on servers reserved for your game**, which cost extra. Without them its release is refused with
  `needs_reserved_servers`. Code needs none.
- The same image with the same settings is the same build, however often you add it.
- **`--test-client <image>`** keeps your test client with the build. FluxArena's check does not run it yet, so run the suite with it
  yourself, [below](#check-it-first).

## Check it first

Every build is checked with a test match before it can be released. To find a problem sooner, run the conformance suite
against your image, with your test client
([game-server.md](game-server.md#test-it-on-your-machine)):

```sh
arena contract test --image <namespace>/<repository>:<version> --agent-image arena:mockagent-<version> \
  --ports 7001/both --client-image <namespace>/<repository>-client:<version>
```

A server that holds several matches is checked with all its ports and `--matches <n>`, one port for each match:
`--ports 7001/both,7002/both,7003/both --matches 3`. If each match needs more ports than one, add
`--ports-per-match`: `--ports 7001/both:game,7002/udp:query,7003/both:game,7004/udp:query --ports-per-match 2 --matches 2`.

It must end with `passes level 1` (or the level you aim for) and every check `pass`.

A server sent as code is checked on our runtime image, with one command and nothing to name:

```sh
arena check ./my-server        # or my-server.arenabundle
```

- It needs Docker. The first time, a release of the CLI builds FluxArena's two images from this repository, which takes some
  minutes; in a checkout, run `make image-agent image-runtime-go` first, or `image-runtime` for a native server. `--images <repository>` or `ARENA_IMAGES` takes them
  from a registry instead.
- A folder on our framework is checked as its build would run: five matches at once on five ports. For a bundle say
  `--framework go/x.y.z`, as `arena build` prints it. `--ports`, `--matches` and `--ports-per-match` are as above.
- Without `--client-image` no player joins, so the check that a player with a bad seat is kept out does not run. It says so,
  and that alone does not fail the command.

## Add the build

- **In the console:** your game's **Servers › Builds › Add build**, then **Your code** or **Your image**.
- **With the CLI:** `arena deploy --upload` for code or `arena deploy --image` for an image, as above.
- **With an AI agent:** connect one under **Developers › AI agents**. Its MCP tools upload code, add builds and release them.

A setting you leave out keeps what the environment's current build uses, or our default. The CLI copies a current build's
only when you name its environment, with `--settings-from production`. `arena deploy` with `-h` lists every setting's flag.

| Setting | Example | Notes |
| --- | --- | --- |
| Container ports | `7001` | 1 to 5; each is opened for TCP and UDP |
| How players connect | `webtransport:/play` | See [below](#how-players-connect) |
| Matches per server | `5` | How many matches one server runs at once, each on a port of its own. 5 for a game on [our framework](framework.md), 1 for any other, unless you say otherwise |
| Ports per match | `1` | How many of the ports each match gets, in their order. 2 with ports 7001 to 7004 is two matches, on 7001 and 7002, and on 7003 and 7004. The ports must divide evenly. Changing it on a running game redeploys its servers |
| Game containers per server | `2` | Only if your plan allows more than one. Each runs your game by itself, with the size, ports and matches you set here, so two play twice the matches. If one crashes, the matches of the other go on. Your code does nothing for it ([game-server.md](game-server.md)). Changing it on a running game redeploys its servers, each at a price the release page shows first |
| Between matches | `reset` or `exit` | Whether your game takes the next match in memory or exits to be restarted |
| The longest match | 30 minutes | No match runs longer (the match context's `maxDurationS`, in seconds). The console takes minutes, the CLI a duration such as `30m`, an agent's tool seconds |
| Level 0 readiness | ports or file | Only for a level 0 game: ready when its ports answer, or when it writes `/data/.arena/ready` |
| Server size | S, M or L | S: 1 vCPU, 2 GB RAM, 10 GB disk; M: 2, 4, 20; L: 4, 8, 40. M if you say nothing |

A build is never changed once added: a fix is a new build, and for an image a new tag.

### Keep the settings in `arena.toml`

Write what you give `arena deploy` every time into a file `arena.toml`, in the folder you run it in, and commit it. Then
`bin/arena deploy` alone is enough:

```toml
project = "prj_..."

[build]
image = "acme/duel:1.4.2"            # or: upload = "./server"
port = ["7001/udp:game"]
size = "s"
players-per-match = 4
max-match = "10m"

[build.env]
MODE = "duel"
```

- **The keys under `[build]` are the names of the flags:** `image`, `upload`, `port`, `transport`, `size`, `players-per-match`,
  `matches-per-server`, `ports-per-match`, `containers`, `max-match`, `between-matches`, `readiness`, `data-path`, `env`, `test-client`,
  `framework` and `settings-from`. `port` and `transport` are lists, `env` is a table.
- **A flag wins over the file.** With `--port`, none of the file's ports count. `--env` adds a variable to the file's, or changes one.
  `ARENA_PROJECT` wins over `project` too. So a script gives only what is new: `bin/arena deploy --image acme/duel:1.4.3`.
- **A wrong key stops the command**, which names it and its line.
- **`arena release` and `arena deploy --web`** take `project` from it.
- **Keep secrets out of it.** The token comes from `ARENA_TOKEN` and the API's address from `ARENA_API` or `--api`, never from the file.
- On Windows, write paths with `/`, and save the file as UTF-8.

### How players connect

Say what your server listens for, in the order clients should try it ([transports.md](transports.md#what-an-assignment-lists)):

| Your game | In the console | CLI, or an agent's `transports` |
| --- | --- | --- |
| In a browser | **Browser**, and the path | `--transport webtransport:/play --transport ws:/play` |
| A native app with your own UDP protocol | **Native app, UDP** | `--transport udp` |
| A native app over TLS | **Native app, TLS** | `--transport tcp-tls` |
| Anything else, or several of these | **Custom**, as a list | One `--transport` for each |

- **On our framework, leave it out:** you get `webtransport:/play` and `ws:/play`, what `framework/transport` serves. If your
  players connect over your own UDP, or at another path, say so.
- **Leave a port's protocol out** as well: the first port of each match gets the one these need. If you give a protocol that
  can't carry any of them, the build is refused and the message says what to change.
- **If the check finds a port that doesn't answer**, its reason names the transports that need it.
- **To change it,** add a build of the same code with the new list and release it. Code servers don't redeploy for that.

## Release it

Release a build from **Servers › Builds**, with the CLI, or let your agent do it; the console and an agent show what will happen
first. FluxArena checks the build on one server. Once it passes, new matches play on it, and those under way finish on the
build they started with, so no match is cut short. You don't start or count servers: a match gets one when it begins, and the
first match after a quiet time may wait a little for it. To go back, use **Roll back**, or release the earlier build.

```sh
bin/arena release <bld_...> --env staging --wait
```

`<bld_...>` is the ID `arena deploy` printed. `--wait` follows the release, says each step, and ends once the environment runs the
build or the release failed. Without it the command only starts the release.

| Flag | What it does |
| --- | --- |
| `--env staging`, `--env production` | Where to |
| `--mode as-matches-end` | Matches under way finish first. So it is when you leave `--mode` out |
| `--mode now` | Matches under way are ended. Not every plan has it |
| `--mode at-renewal` | Each server changes when it is next renewed; until then matches play on both builds. Needs `--compatible`. `--wait` then ends once the build passed its check |
| `--compatible` | You say that players on the build that runs now can play on this one too |
| `--wait-timeout 30m` | How long `--wait` follows it: 15 minutes when left out |
| `--json` | Prints the release as JSON |

- **Stop it with Ctrl-C, or let the wait run out:** the release goes on. Run the same command again to follow it; it starts no
  second one.
- **An agent's token and production:** your studio may want a member to confirm each release. The command then releases nothing,
  names the confirmation (`cnf_...`) and prints the command to run once a member confirmed it, with `--confirmation`.
- **In a script,** both commands exit 0 when all went well, 1 when it failed, the wait ran out or it was stopped, and 2 when
  the command itself was wrong. `arena deploy --wait` waits for the build's check, which starts with its first release, so without
  another program that releases the build, use `arena release --wait` instead.

## Your page and client

Your client needs the API's address and your game's client key, which you create under **Developers › API keys**; the
queue is `default`. The sample's page takes them as flags of the same image:

```sh
docker run -p 8080:8080 <image> -page :8080 -api <api> -client-key <client key>
```

While the API is on `http://`, serve your page over `http://` as well, and test WebTransport from
`http://localhost` ([player-flow.md](player-flow.md#browsers)).
