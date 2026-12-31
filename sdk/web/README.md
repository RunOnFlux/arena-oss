# FluxArena Web SDK

TypeScript for browser game clients, compiled to ES modules with no runtime dependency (arena plan P2.5 D10): sign a
player in (`Auth`), find a match (`Matchmaking`), connect and join (`connect`, `join`), keep their progress (`Saves`) and small values (`Keys`), read the live config (`LiveConfig`), show who is best (`Leaderboards`), and netcode helpers. `@fluxarena/sdk/lobbies`,
`@fluxarena/sdk/chat` and `@fluxarena/sdk/voice` load on their own, and so does `@fluxarena/sdk/webhooks`, for your backend: it checks the [events we send it](../../docs/webhooks.md). The guide is
[docs/web-sdk.md](https://github.com/RunOnFlux/arena-oss/blob/main/docs/web-sdk.md). FluxArena shows players nothing: these calls give your client what to draw.

Matchmaking, with a picker and a vote:

```ts
import { Matchmaking, byChooser, joined, tally } from "@fluxarena/sdk";

const mm = new Matchmaking({ api: "https://api.example.com", token: accessToken });

// 1. The picker: the options the player chooses, with their values and defaults ([] when the studio allows none).
const { player, vote } = byChooser(await mm.queueOptions("default"));

// 2. A ticket with the player's picks.
const ticket = await mm.createTicket("default", [{ playerId, options: { mode: { values: ["versus"] } } }]);

// 3. Wait for the match; while it is VOTING, draw the tally and send the player's vote (again, to change it).
const done = await mm.wait(ticket.ticketId, {
  onState: (t) => showState(t.state),
  onVote: (v) => drawVote(tally(v, "map"), v.closesAt, v.voted, v.voters),
});
// on a click: await mm.vote(ticket.ticketId, "map", "harbor");

// 4. How the player joined: a new match, one in progress ("late_join") or their own seat again ("rejoin").
console.log(joined(done), done.options, done.assignment);
```

| Call | API |
| --- | --- |
| `queueOptions(queue)` | `GET /v1/matchmaking/queues/{queue}/options` (client key or player token) |
| `createTicket(queue, players)` | `POST /v1/matchmaking/tickets`; `ArenaError` `option_not_allowed`, `missing_attribute` |
| `getTicket(id)`, `cancelTicket(id)` | `GET`, `DELETE /v1/matchmaking/tickets/{id}` |
| `vote(id, option, value)` | `POST /v1/matchmaking/tickets/{id}/votes`; `ArenaError` `vote_closed`, `vote_not_allowed` |
| `wait(id, {onState, onVote, signal})` | Reads the ticket every `pollMs` (1 s) until `HOST_ASSIGNED`; rejects with the reason on `CANCELLED` or `FAILED` |
| `joined(ticket)` | `"new"`, `"late_join"` or `"rejoin"` |
| `tally(vote, option)` | An option's counts, most votes first |
| `Saves`: `list()`, `get(slot)`, `put(slot, data, replaces)`, `delete(slot, replaces)` | `/v1/players/{playerId}/saves[/{slot}]`; `ArenaError` `version_conflict` and the limits' codes ([guide](../../docs/web-sdk.md#saves)) |
| `Keys`: `get(key)`, `set(key, value)`, `delete(key)`, `list(prefix)` | `/v1/players/{playerId}/kv[/{key}]` ([guide](../../docs/web-sdk.md#keys)) |
| `LiveConfig`: `read()`, `watch(changed, signal)`, `values`, `version` | `GET /v1/config`, with the client key ([guide](../../docs/web-sdk.md#live-config)) |
| `byChooser(options)` | The options of the picker (`player`) and of the vote (`vote`) |

`token` may be a function, asked at each call, for a token that refreshes. The game server learns of late joiners and
rejoins from the agent (Arena Contract 1.2, [game-server.md](../../docs/game-server.md)); how it tells its players is
its own protocol (the sample's `seat` message).

The sample web game ([`examples/web-game`](../../examples/web-game)) uses it as a studio would: `make gen` copies the
compiled modules to its page's `sdk/`.

`make test MOD=sdk/web` compiles it and runs its tests (Node's test runner, against a stand-in of the API). `make ui` runs it in
real Chromium against a server on `framework/transport`.
