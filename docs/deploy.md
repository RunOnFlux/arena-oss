# Deploying your game server

What your image must be, how to check it before you send it, and what to send us. Until the console lets you add
builds yourself, FluxArena staff add each build of your game and roll it out.

Related: [game-server.md](game-server.md), [transports.md](transports.md), [player-flow.md](player-flow.md).

## The image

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

Run the conformance suite against the image you are about to send, with your test client
([game-server.md](game-server.md#test-it-on-your-machine)):

```sh
bin/arena contract test --image <namespace>/<repository>:<version> --agent-image arena:mockagent-<version> \
  --ports 7001/both --client-image <namespace>/<repository>-client:<version>
```

A server that holds several matches is checked with all its ports and `--matches <n>`, one port for each match:
`--ports 7001/both,7002/both,7003/both --matches 3`. If each match needs more ports than one, add
`--ports-per-match`: `--ports 7001/both:game,7002/udp:query,7003/both:game,7004/udp:query --ports-per-match 2 --matches 2`.

It must end with `passes level 1` (or the level you aim for) and every check `pass`.

## What to send us

| What | Example | Notes |
| --- | --- | --- |
| The image | `<namespace>/<repository>:<version>` | Pushed, public, amd64 |
| Its container ports | `7001` | 1 to 5; each is opened for TCP and UDP |
| Matches per server | `5` | How many matches one server runs at once, each on a port of its own. 5 for a game on [our framework](framework.md), 1 for any other, unless you say otherwise |
| Its transports | `webtransport:/play,ws:/play` | In the order clients should try them, each `type` or `type:path` ([transports.md](transports.md#what-an-assignment-lists)) |
| Ports per match | `1` | How many of the ports each match gets, in their order. 2 with ports 7001 to 7004 is two matches, on 7001 and 7002, and on 7003 and 7004. The ports must divide evenly. Changing it on a running game redeploys its servers |
| Between matches | `reset` or `exit` | Whether your game takes the next match in memory or exits to be restarted |
| The longest match | `1800` s | In seconds: no match runs longer (the match context's `maxDurationS`) |
| Level 0 readiness | ports or file | Only for a level 0 game: ready when its ports answer, or when it writes `/data/.arena/ready` |
| Server size | S, M or L | S: 1 vCPU, 2 GB RAM, 10 GB disk; M: 2, 4, 20; L: 4, 8, 40. M if you say nothing |
| The test client | `<namespace>/<repository>-client:<version>` | Optional, and the conformance report |

We add the build and roll it out region by region: the first server takes the new build and must stay ready for a
while before the others follow, each as its current match ends, so no match is cut short. A build is never changed
once added: a fix is a new tag and a new build.

## Your page and client

Your client needs the API's address and your game's client key, which we give you with your game; the queue is
`default`. The sample's page takes them as flags of the same image:

```sh
docker run -p 8080:8080 <image> -page :8080 -api <api> -client-key <client key>
```

While the API is on `http://`, serve your page over `http://` as well, and test WebTransport from
`http://localhost` ([player-flow.md](player-flow.md#browsers)).
