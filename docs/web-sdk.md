# The Web SDK

[`sdk/web`](../sdk/web) takes a player from your page to a running match: sign in, find a match, connect, join. It is
TypeScript compiled to ES modules, with no dependency, and shows players nothing: your page draws. It follows
[player-flow.md](player-flow.md), which explains each step.

It is not on npm yet. **Copy its files into your page's folder**: [`examples/coins/page/sdk`](../examples/coins/page/sdk) has
them compiled, and [`coins.js`](../examples/coins/page/coins.js) beside it is a small page that imports them. To build them
yourself, run `npm ci && npm run build` in `sdk/web` and take `dist/src`.

**Try your page on your own computer** with [`arena dev`](arena-dev.md#your-page): it serves the page, and answers
`/arena.json` with the API's address, the client key and the queue.

## From page to match

```ts compile
import { Auth, Matchmaking, join } from "@fluxarena/sdk";

const api = "https://api.example.com";
const auth = new Auth({ api, clientKey: "ck_..." });
const { playerId } = await auth.signIn();

const matchmaking = new Matchmaking({ api, token: () => auth.token() });
const ticket = await matchmaking.createTicket("default", [{ playerId }]);
const { assignment } = await matchmaking.wait(ticket.ticketId, { onState: (t) => console.log(t.state) });

const { connection, joined } = await join(assignment!, playerId);
console.log("playing over", connection.transport, joined);
connection.onmessage = (text) => console.log(JSON.parse(text));
connection.onclose = () => console.log("disconnected");
setInterval(() => connection.send(JSON.stringify({ type: "ping", t: performance.now() })), 1000);
```

## Signing in

`Auth` signs a guest in by an ID it makes for this device and keeps in `localStorage`, with the session. `token()`
answers a token that works now, refreshed when it is about to end; browser tabs take turns, because a refresh token works
once.

The device ID is all that proves who a guest is: a player who clears their browser's storage is a new player.
`signOut()` keeps it, `signOut(true)` drops it.

## Connecting

`join` needs a server that answers the join message below, as the sample does. A game with its own protocol calls
`connect` and says what it likes.

```json
{"type":"join","matchId":"...","playerId":"...","seat":"..."}
```

The server answers `{"type":"joined", ...}` or `{"type":"refused","reason":"..."}`. `join` tries again, ten times a
second apart, while the server does not have the match yet. **To come back after a lost connection, call `join` again with
the same assignment.** Send something at least every few seconds: a server drops a silent player.

If the match has more ports than one, `connect` and `join` use the first. For another, name it:
`connect(onPort(assignment, "query"))`.

A `ConnectError` has a `code`:

| `code` | What to do |
| --- | --- |
| `expired` | The match is over: queue again |
| `no_usable_transport` | This page can use none of the server's transports. An `https://` page can't open `ws://`: queue again |
| `connect_failed`, `connection_lost` | Try again, then queue again |
| `no_port` | The match has no port of that name: check the build's ports |
| `no_seat` | The assignment is another player's |
| Anything else | The server's reason for refusing, such as `bad_signature` |

WebTransport needs a page on `https://` or `http://localhost`; elsewhere the SDK uses WebSocket.

## Saves

A player's progress, kept by FluxArena: up to 8 named slots of 256 KiB each, unless your game has other limits. The game needs
**Player data** on, in the console. A save is any text or bytes.

```ts compile
import { ArenaError, Auth, Saves } from "@fluxarena/sdk";

const api = "https://api.example.com";
const auth = new Auth({ api, clientKey: "ck_..." });
const { playerId } = await auth.signIn();
const saves = new Saves({ api, playerId, token: () => auth.token() });

const kept = await saves.get("progress"); // undefined: no save yet
let progress = kept ? JSON.parse(kept.text()) : { level: 1 };
let version = kept?.version ?? 0; // 0 writes only where there is no save

export async function save() {
  try {
    ({ version } = await saves.put("progress", JSON.stringify(progress), { expectedVersion: version }));
  } catch (e) {
    if (!(e instanceof ArenaError) || e.code !== "version_conflict") throw e;
    const other = await saves.get("progress"); // what another device saved meanwhile
    const theirs = other ? JSON.parse(other.text()) : progress;
    if (theirs.level > progress.level) progress = theirs; // your game's rule, or ask the player
    version = other?.version ?? 0;
    // Save again, now over that version.
  }
}
```

`saves.list()` has every slot without its content, and `saves.delete("progress", { expectedVersion: version })` deletes one.

**Two devices.** Every write raises the save's `version`, and says which version it replaces. Of two devices that both read
version 4, the first writes version 5 and the second gets `version_conflict`, with nothing lost: only your game knows how to put
two states together. The same happens when a write arrived and its answer was lost; the save you read then is your own.
`{ overwrite: true }` in place of `expectedVersion` writes over whatever is there. A deleted save's version goes on, so a device
that was offline since cannot bring old progress back by mistake.

**What a save can be trusted for.** The player's own device writes it, so a player can give themselves any level or any coins.
Keep nothing there that is worth cheating for. A slot whose name starts with `server-`, such as `server-coins`, is written by
your backend only, with a server key, and the player reads it. A game server cannot write saves, and must
not be given the key: it runs on a machine you don't control. To keep what a match decided, have it tell your backend.

**A guest's saves are as safe as their browser.** A guest is known by an ID this browser keeps. Who clears it, or plays on
another device, is a new player with no saves, and the old ones cannot be reached again. Say so before a guest puts hours in.

**How often.** Save at a checkpoint, or every half minute: at most 60 writes a minute are taken for a player
(`writes_per_player`). Every limit has a code of its own, in [errors.md](errors.md#players-saves). Keep the progress on the
device too, so nothing is lost while a write fails.

The calls themselves, for a client in another language, are JSON with the content in base64:

```http
PUT <api>/v1/players/<playerId>/saves/progress
Authorization: Bearer <access token>

{"blob": "eyJsZXZlbCI6Mn0=", "expectedVersion": 1}
```

`GET` and `DELETE` have the same address, a deletion with `?expectedVersion=1` or `?overwrite=true`, and
`GET <api>/v1/players/<playerId>/saves` lists them. Your backend makes the same calls with its server key, for any player.

## Leaderboards

Who is best, over all time, this week or this month. Like saves they need **Player data** on. You make each leaderboard once, in
the console or through your AI agent, and choose what never changes after: its name, its order (highest, lowest, or the sum of all
a player's scores), its reset, and **where its scores come from**:

| Source | Scores come from | Can a player cheat? |
| --- | --- | --- |
| `match_score`, `match_wins` | Your matches' [results](game-server.md#results): each player's `score`, or 1 for each `place` of 1 | Not from their own device. Use one of these if your game has a server |
| `server` | Your backend, with a server key | Not from their own device |
| `player` | The player's device, with `submit` | **Yes**: anyone can send any number. Limits on the score keep only the absurd ones out |

```ts compile
import { Auth, Leaderboards } from "@fluxarena/sdk";

const api = "https://api.example.com";
const auth = new Auth({ api, clientKey: "ck_..." });
const { playerId } = await auth.signIn();
const boards = new Leaderboards({ api, playerId, token: () => auth.token() });

await boards.setName("Ann"); // what others see; without one it is "Player 7K2F"
const { scores, next } = await boards.top("wins"); // the first 50; boards.top("wins", { next }) has the next
for (const s of scores) console.log(`${s.rank}. ${s.playerName}: ${s.score}`);
const me = await boards.mine("wins"); // their rank with five above and below; undefined without a score
const best = await boards.submit("laps", 61.5); // only for a board of source player
const { matches } = await boards.matches(); // the matches they finished, newest first
```

**Names are written by players.** Show them as text, never as HTML. A name has up to 32 characters and need not be unique. You can clear a
bad one in the console, where you can also remove a score.

**Seasons.** A weekly leaderboard starts again on Monday, a monthly one on the first, at 00:00 UTC. `top(board, { season })` reads
an earlier season, whose first 100 are kept.

**After a match** its scores are there within a few seconds, not at once: wait two before you show them. Equal scores share a
rank. On a board of order `sum` each `submit` adds, a repeated one too: after an answer that was lost, read `mine` before
you send again. Every limit has a code of its own, in [errors.md](errors.md#leaderboards).

The calls, for a client in another language: `GET <api>/v1/leaderboards`, `GET` of `/v1/leaderboards/<board>/scores` and
`/v1/leaderboards/<board>/scores/<playerId>`, `POST` to the last with `{"score": 61.5}`, `PATCH <api>/v1/players/<playerId>` with
`{"displayName": "Ann"}`, and `GET <api>/v1/players/<playerId>/matches`. A field that is 0 or empty is left out of an answer.

## Voice

Players of a match talk and write to each other through the match's own server, whatever your game is written in. Enable **Voice**
(and **Chat**, for text) in the console, and say in the queue's config whom a player reaches: `"comms": {"voice": "team",
"text": "team"}` under `arena`; each is `off`, `team` or `all`. A lobby says it when it is opened. A game server can change it
while the match is played ([framework](framework.md#voice-and-text)).

```ts compile
import type { Assignment } from "@fluxarena/sdk";
import { joinVoice } from "@fluxarena/sdk/voice";

declare const assignment: Assignment; // of the match, as Matchmaking answers it
declare const playerId: string;

const voice = await joinVoice({
  api: "https://api.example.com",
  assignment,
  playerId,
  onmessage: (m) => console.log(m.from, m.team ? "(team)" : "", m.text),
  onspeaking: (ids) => console.log("talking:", ids.join(", ")),
  onclose: (e) => console.log("voice ended:", e.code),
});

// Hold V to talk. The browser asks for the microphone the first time.
addEventListener("keydown", (e) => { if (e.code === "KeyV" && !e.repeat) void voice.talk(true); });
addEventListener("keyup", (e) => { if (e.code === "KeyV") void voice.talk(false); });

await voice.say("left flank");
voice.mute("p_loud"); // for this player only
voice.volume("p_ben", 0.5);
```

**Push to talk** is the default: nothing is sent until `talk(true)`. `open: true` keeps the microphone open instead. The page must
be served over `https` (or from `localhost`), or browsers give no microphone.

**Encryption.** Voices are encrypted from player to player. The server passes them on and never has the key, and nobody records
them. Text is not: the server applies your game's word filter to it. Show it as text, never as HTML.

**What can go wrong.** `joinVoice` throws `comms_off` when the match has neither voice nor text, and `comms_unavailable` where
the server cannot carry it, and `connect_failed` on a network that blocks UDP. Play on without it. A connection that drops comes back by itself, and
`onclose` tells when it ended for good. Every code is in [errors.md](errors.md#voice-and-text-in-a-match).

## Netcode

The browser's half of [`framework/netcode`](framework.md#netcode): draw a little in the past so late states don't show,
and apply the player's own inputs at once.

```ts compile
import { ClockSync, Inputs, Snapshots } from "@fluxarena/sdk";

type World = { x: number };
const mix = (a: World, b: World, at: number): World => ({ x: a.x + (b.x - a.x) * at });
const clock = new ClockSync();
const states = new Snapshots<World>();
const inputs = new Inputs<number>();

export function onPong(sentMs: number, serverMs: number) {
  clock.add(sentMs, performance.now(), serverMs);
}
export function onState(serverMs: number, world: World, applied: number) {
  states.add(serverMs, world);
  inputs.ack(applied); // the inputs still pending are to be applied again on top
}
/** What to draw now: 100 ms behind the server. */
export function view(): World | undefined {
  const best = clock.best();
  return best && states.at(performance.now() + best.offsetMs - 100, mix);
}
```
