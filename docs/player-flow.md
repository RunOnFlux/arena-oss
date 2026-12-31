# The player flow: from your page to your game server

How a player gets from your game client to a match on your server: sign in, queue a ticket, wait for its assignment,
connect, and show the seat. The Web SDK does all of it ([web-sdk.md](web-sdk.md)), and the Go SDK for native
clients and bots ([`sdk/go`](../sdk/go)). For Unity there is a preview ([unity.md](unity.md)). The sample's page uses the Web SDK
([`examples/web-game/web/game.js`](../examples/web-game/web/game.js), steps 2 to 6); a native client makes the same
calls.

Related: [arena-dev.md](arena-dev.md) (these calls on your own computer), [transports.md](transports.md) (connecting), [game-server.md](game-server.md) (the seat check on the server).

Below, `<api>` is the FluxArena API's base URL you were given, `<client key>` your game's client key and
`<access token>` a player's token. Every call sends its credential as `Authorization: Bearer <value>` and JSON bodies
with lowerCamel field names; enums are their names (`TICKET_STATE_SEARCHING`) and times RFC 3339.

## Credentials

| Credential | Form | Where it lives | What it may do |
| --- | --- | --- | --- |
| Client key | `ck_...` | Shipped inside your client or page: it is not a secret | Sign players in and read the [live config](web-sdk.md#live-config), for one game and environment |
| Player access token | a JWT | The client, for one player, until it expires (`accessTokenExpiresAt`) | Act as that player: queue, read and cancel its own tickets, read and write its own saves and keys, read leaderboards, set its own name |
| Server key | `sk_...` | Your own backend only, never a client | Act for any player of the game, their `server-` saves too, and scores for leaderboards your backend fills |

Credentials go only in the `Authorization` header, never in cookies.

## 1. Sign in

```http
POST <api>/v1/auth/players/anonymous
Authorization: Bearer <client key>
Content-Type: application/json

{"deviceId": "<your client's own ID for this device>"}
```

```json
{"tokens": {"playerId": "p_...", "accessToken": "<access token>", "accessTokenExpiresAt": "...",
            "refreshToken": "...", "refreshTokenExpiresAt": "...", "newPlayer": true}}
```

The same `deviceId` signs the same player in again. The sample makes a random one per browser tab
(`sessionStorage`), so two tabs are two players; a real game keeps it (`localStorage`, a file). When the access token
expires, `POST <api>/v1/auth/players/refresh` with the client key trades the refresh token for new tokens; a refresh
token works once.

A **banned** player gets HTTP 403 with the code `player_banned` from every call, also with a token they already had, and `until`,
the time the ban ends (absent when it has no end). Show both to the player, and don't sign them in again. The reason is the
studio's and not in the answer. In a match they are [kicked](game-server.md#kicked-players), with the reason `banned`.

## 2. Queue a ticket, and wait

```http
POST <api>/v1/matchmaking/tickets
Authorization: Bearer <access token>

{"queue": "default", "players": [{"playerId": "p_...", "latenciesMs": {"<region>": 40}}]}
```

The answer is `{"ticket": {...}}` with its `ticketId` (`tkt_...`) and `state`. A player queues itself: it must be the
ticket's first player. Read the ticket until it has a server:

```http
GET <api>/v1/matchmaking/tickets/<ticketId>
Authorization: Bearer <access token>
```

| `state` | Meaning | Next |
| --- | --- | --- |
| `TICKET_STATE_SEARCHING` | Waiting for players | Read again (the sample reads every second) |
| `TICKET_STATE_VOTING` | Only for a queue with a voted option: the match formed and its players vote; `vote` holds the tally | Show the vote; `POST .../votes` |
| `TICKET_STATE_MATCH_FOUND` | In a match, waiting for its server; `matchId` is set; `options` holds the match's decided options | Read again |
| `TICKET_STATE_HOST_ASSIGNED` | The match has a server: `assignment` is set | Connect (step 4) |
| `TICKET_STATE_CANCELLED` | Cancelled | Queue again if the player wants |
| `TICKET_STATE_FAILED` | Expired, or its match could not be placed; `reason` says why | Queue again |

`DELETE <api>/v1/matchmaking/tickets/<ticketId>` cancels a ticket that has no server yet.

Every game has a queue named **`default`**: first in, first out, a match forms when enough players wait, or with fewer
once the oldest has waited a while (the numbers are settings of your game). Queues with rules of your own, such as teams or
ratings, you make in the console or your AI agent makes with `save_queue`. A name that is no queue of the game answers `404`. A
player may hold one open ticket at a time; another answers `429`.

**Late join and rejoin.** A match of `default` that started with free seats takes later players for a while (a
setting of your game), before a new match opens: their ticket reaches `HOST_ASSIGNED` in the running match with
`"joined": "late_join"`, and your server hears of each new seat (contract 1.2, [game-server.md](game-server.md)). A
player whose match still runs and who queues again (a reloaded page, a dropped connection) gets their own seat back,
with a fresh join token, and `"joined": "rejoin"`. A ticket of a new match has no `joined`. The sample says which.

**Options and votes** (queues with a config). A studio may let players choose some of a queue's options (a mode, a
map) and let the match's players vote on others. FluxArena shows players nothing: your client draws the picker and the
vote from these calls, as the sample does with the Web SDK ([`sdk/web`](../sdk/web)):

| Call | What |
| --- | --- |
| `GET <api>/v1/matchmaking/queues/<queue>/options` (client key or player token) | `{"options": [{"name", "chosenBy": "player" or "vote", "values", "default"}]}`; empty when the studio lets players choose nothing |
| `POST <api>/v1/matchmaking/tickets` | Each player may carry `"options": {"<name>": {"values": ["<value>"]}}` for options chosen by the player; `400 option_not_allowed` for another value |
| `GET <api>/v1/matchmaking/tickets/<ticketId>` | While `VOTING`: `vote` `{closesAt, options: [{name, counts: [{value, votes}]}], voters, voted}`; from `MATCH_FOUND`: `options` `{name: value}` and `team` |
| `POST <api>/v1/matchmaking/tickets/<ticketId>/votes` `{"option", "value"}` | Votes while `VOTING`; a second vote replaces the first; `vote_closed`, `vote_not_allowed`. The vote closes early once everyone voted |

**Regions.** `latenciesMs` is the player's round trip to each region, in milliseconds, by region code; the match goes
to a region with a free server, the lowest latencies first. Without it, the match goes to your game's regions in their
order. The sample lets the player pick a region and sends it as its only latency (`{"<region>": 1}`).

## 3. The assignment

The ticket's `assignment` once it is `HOST_ASSIGNED`:

```json
{
  "matchId": "m_...",
  "region": "<region>",
  "slotId": "slot_...",
  "transports": [
    {"type": "webtransport", "url": "https://<node ip>:<public port>/play",
     "certSha256": "<64 hex digits>", "nextCertSha256": "<64 hex digits, around a rotation only>"},
    {"type": "ws", "url": "ws://<node ip>:<public port>/play"}
  ],
  "ports": [{"name": "game", "host": "<node ip>", "port": <public port>, "containerPort": 7001, "transports": [...]}],
  "seats": [{"playerId": "p_...", "joinToken": "<join token>"}],
  "expiresAt": "..."
}
```

- `transports` are the ways to reach the match, best first ([transports.md](transports.md)): which types appear, and
  their paths, are your game's setting. Skip a type you do not know.
- `ports` are all the match's ports by name, each with its own `transports`; `transports` above are the first one's. To
  reach another, such as `query`: `Assignment.For("query")` in Go, `onPort(assignment, "query")` in the Web SDK.
- `seats` holds **only this ticket's players** and each one's `joinToken`: the seat the player shows your game.
- `expiresAt` is when the match must have ended; the join token expires with it.

The Web SDK's `join` reads the assignment for the sample.

## 4. Connect and join

Connect with the first transport the client can use ([transports.md](transports.md)): in a browser, WebTransport with
the hashes when the page is a secure context, otherwise `ws`. Then send your game's own join message with the match,
the player and its join token. The sample's, one JSON message:

```json
{"type": "join", "matchId": "m_...", "playerId": "p_...", "seat": "<join token>"}
```

Your server passes the three to the agent (`POST /v1/players/joined`) and admits the player only on `ok`
([game-server.md](game-server.md#the-arena-contract)). A player may connect before the match has reached the server:
the sample's game then refuses with `no_match`, and the page tries again every second, up to ten times. Other
refusals come from the agent: `bad_signature`, `expired`, `wrong_match`, `wrong_player`, `unknown_key`, and `kicked` for a
player who was removed from the match: don't try again.

A player who reconnects (a reloaded page) joins again with the same seat. The sample keeps its dot and drops the old
connection.

## 5. The end

Your server ends the match (`POST /v1/match/ended`) when it is over, and at the latest at its maximum duration; it
tells its players however it likes (the sample sends `ended` and hangs up). To play again, the client queues a new
ticket.

## Browsers

A page calling the API from its own origin needs CORS, which the API answers for every call that takes a client key
or a player token (any origin by default, or a list of origins FluxArena sets for your game). Browsers add two rules
of their own:

| Your page is served from | It may call | It may connect by |
| --- | --- | --- |
| `http://<address>` | An `http://` or `https://` API | `ws://` only: no WebTransport outside a secure context |
| `http://localhost` | An `http://` or `https://` API | WebTransport and `ws://` |
| `https://<domain>` | An `https://` API only | WebTransport only: an `https://` page cannot open `ws://` (mixed content) |

So while the API you call is on `http://`, serve your page over `http://` too: an `https://` page can reach neither an
`http://` API nor `ws://`.
