# Deploying your game server

How to put your game server on FluxArena: as Go code or as an image, how to check it first, its settings, and how to
release it. You do all of it yourself, in the console, with the `arena` CLI, or through an AI agent.

An AI agent starts at [ai-agents.md](ai-agents.md): every step from an empty folder, with its commands. A code you don't know
is in [errors.md](errors.md).

Related: [game-server.md](game-server.md), [transports.md](transports.md), [player-flow.md](player-flow.md).

## Code or image

| Your server | Send | You need |
| --- | --- | --- |
| Go, without cgo | **Code**: `arena build` compiles it and packs it into one `.arenabundle` file | Go and the `arena` CLI (`make build` in this repository writes `bin/arena`) |
| Anything else, or Go with cgo | **An image** you push to a registry | Docker |

With [our framework](framework.md) or without it, a Go server can go as code. Code needs no Docker and no registry: we
run it on our own runtime image.

```sh
bin/arena build ./my-server        # writes my-server.arenabundle, to upload in the console
```

Or build, upload and add it in one command, with a token in `ARENA_TOKEN` and the API's address in `ARENA_API`:

```sh
bin/arena deploy --upload ./my-server --project <prj_...>
```

`--upload-only` uploads the code, prints its code version's ID (`cv_...`) and adds no build, for one you or your agent add
with settings of their own. `--wait` follows the build's check, which starts with its first release.

## Your browser game

A game that players open in a browser needs no web host of your own. Give the folder it is built into, the one with
`index.html`, or a ZIP of it:

```sh
bin/arena deploy --web ./dist --project <prj_...> --client-key <ck_...> --queue <name>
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

## Check it first

Every build is checked with a test match before it can be released. To find a problem sooner, run the conformance suite
against your image, with your test client
([game-server.md](game-server.md#test-it-on-your-machine)):

```sh
bin/arena contract test --image <namespace>/<repository>:<version> --agent-image arena:mockagent-<version> \
  --ports 7001/both --client-image <namespace>/<repository>-client:<version>
```

A server that holds several matches is checked with all its ports and `--matches <n>`, one port for each match:
`--ports 7001/both,7002/both,7003/both --matches 3`. If each match needs more ports than one, add
`--ports-per-match`: `--ports 7001/both:game,7002/udp:query,7003/both:game,7004/udp:query --ports-per-match 2 --matches 2`.

It must end with `passes level 1` (or the level you aim for) and every check `pass`.

A server sent as code is checked on our runtime image, with one command and nothing to name:

```sh
bin/arena check ./my-server        # or my-server.arenabundle
```

- It needs Docker. The first time, a release of the CLI builds FluxArena's two images from this repository, which takes some
  minutes; in a checkout, run `make image-agent image-runtime-go` first. `--images <repository>` or `ARENA_IMAGES` takes them
  from a registry instead.
- A folder on our framework is checked as its build would run: five matches at once on five ports. For a bundle say
  `--framework go/x.y.z`, as `arena build` prints it. `--ports`, `--matches` and `--ports-per-match` are as above.
- Without `--client-image` no player joins, so the check that a player with a bad seat is kept out does not run. It says so,
  and that alone does not fail the command.

## Add the build

- **In the console:** your game's **Servers › Builds › Add build**, then **Your code** or **Your image**.
- **With the CLI:** `arena deploy --upload`, as above, for code.
- **With an AI agent:** connect one under **Developers › AI agents**. Its MCP tools upload code, add builds and release them.

A setting you leave out keeps what the environment's current build uses, or our default. The CLI copies a current build's
only when you name its environment, with `--settings-from production`.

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

Release a build that passed its check from **Servers › Builds**, or let your agent do it; both show what will happen
first. The release goes region by region: the first server takes the new build and must stay ready for a while before the
others follow, each as its current matches end, so no match is cut short. To go back, use **Roll back**, or release the
earlier build.

## Your page and client

Your client needs the API's address and your game's client key, which you create under **Developers › API keys**; the
queue is `default`. The sample's page takes them as flags of the same image:

```sh
docker run -p 8080:8080 <image> -page :8080 -api <api> -client-key <client key>
```

While the API is on `http://`, serve your page over `http://` as well, and test WebTransport from
`http://localhost` ([player-flow.md](player-flow.md#browsers)).
