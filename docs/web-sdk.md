# The Web SDK

[`sdk/web`](../sdk/web) takes a player from your page to a running match: sign in, find a match, connect, join. It is
TypeScript compiled to ES modules, with no dependency, and shows players nothing: your page draws. It follows
[player-flow.md](player-flow.md), which explains each step.

**With a bundler** (Vite, webpack, esbuild) or Node, install the package a release carries; it is not in the npm registry yet. The last one that carries it is v0.14.0, which has no
[keys](#keys) and no [live config](#live-config): for those, copy the files as below.

```sh
npm install https://github.com/RunOnFlux/arena-oss/releases/download/v0.14.0/fluxarena-sdk-0.14.0.tgz
```

**A new game** has its files in `web/sdk/` already when [`arena init`](ai-agents.md#2-make-the-server) made it.

**Without npm, copy its files into your page's folder**: [`examples/coins/page/sdk`](../examples/coins/page/sdk) has them compiled,
and [`coins.js`](../examples/coins/page/coins.js) beside it is a small page that imports them. There `@fluxarena/sdk` is
`./sdk/index.js`, and `@fluxarena/sdk/chat` is `./sdk/chat.js`.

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

## Keys

Small JSON values by name, for each player: their settings, a counter, what they have unlocked. The game needs **Player data** on.

```ts compile
import { Auth, Keys } from "@fluxarena/sdk";

const api = "https://api.example.com";
const auth = new Auth({ api, clientKey: "ck_..." });
const { playerId } = await auth.signIn();
const keys = new Keys({ api, playerId, token: () => auth.token() });

await keys.set("settings", { music: false, sens: 0.4 });
const settings = await keys.get<{ music: boolean }>("settings"); // undefined: no such key
const hats = await keys.list("hat:"); // a Map of every key that starts with hat:
```

A player has at most 100 keys of 16 KiB each, unless your game has other limits. A key has 1 to 128 of the characters
`A-Z a-z 0-9 _ - . :`. Writes count with [saves](#saves): 60 a minute for a player. Past a limit the call throws
`resource_exhausted`, whose message names the limit.

**Keys or saves?** The last write to a key wins, whichever device it came from. For progress that must not be lost that way, use
a save. **Trust** is the same: the player's device writes keys, except those that start with `server-`, which only your
backend writes, with a server key.

The calls, for a client in another language: `PUT <api>/v1/players/<playerId>/kv/<key>` with `{"json": "{\"music\":false}"}`, the
value as text, which comes back exactly as it was sent; `GET` and `DELETE` at the same address; and
`GET <api>/v1/players/<playerId>/kv?prefix=hat:` for a list, in pages by `pageToken`.

## Live config

JSON you change while your game runs, without a release: a speed, an event, a switch. The game needs **Player data** on. Publish it
in the console, at **Players › Live config**, or with your AI agent.

**Every player can read it.** Put no password, key or secret in it, and nothing you want to keep as a surprise.

```ts compile
import { LiveConfig } from "@fluxarena/sdk";

const config = new LiveConfig<{ speed: number }>({ api: "https://api.example.com", clientKey: "ck_..." });
const stop = new AbortController();
void config.watch(({ speed = 5 }) => console.log("speed", speed), stop.signal); // 5 until you publish one
```

`watch` reads it at once and then about once a minute, and calls you only when it changed. Nobody has to be signed in. Give each
value a default in your code: before the first version there are none, and the platform may be out of reach. `read()` reads it
once.

Each publish makes a version, and you can go back to an earlier one. When two people publish at once, the second is told and
decides again. A config has at most 64 KiB. A player's own device reads it, so let your game server decide what matters.

For a client in another language: `GET <api>/v1/config?version=<the one you have>` with the client key. The answer has `version`,
`values` and `pollSeconds`, how long to wait before you ask again; when nothing changed, `unchanged` in place of `values`. Take any
version that differs from yours, also a lower one: that is a rollback.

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

## Lobbies

A lobby is a room a player opens for others to find or be invited to, and starts when they like: a server browser, or a match with
friends. Queues need none of it. Enable **Matchmaking** in the console.

```ts compile
import { join } from "@fluxarena/sdk";
import { Lobbies } from "@fluxarena/sdk/lobbies";

declare const playerId: string; // of Auth.signIn()
declare const token: () => Promise<string>; // () => auth.token()

const lobbies = new Lobbies({ api: "https://api.example.com", playerId, token });

// One player opens a lobby, or anyone finds one and joins it.
const { lobbies: open } = await lobbies.list({ mode: "duel", filter: { map: "docks" } });
const lobby = open[0]
  ? await lobbies.join(open[0].lobbyId)
  : await lobbies.create({ name: "Ann's game", maxPlayers: 4, mode: "duel", metadata: { map: "docks" } });

// The owner's button: gets a server for everyone in it. What it throws, startError shows to the others.
const startButton = () => lobbies.start(lobby.lobbyId, { rounds: 3 });

// Everyone waits here, the owner too: it draws the room, keeps the lobby open, and ends when the match runs.
const started = await lobbies.wait(lobby.lobbyId, {
  onchange: (l) => console.log(l.members.map((m) => m.playerId), l.startError ?? ""),
});
const { connection } = await join(started.assignment!, playerId);
```

- **Who may join:** `access` is `public`, `password` (with a `password`; `join` takes it too) or `private`: not listed, joined by
  who the owner invited with `invite(lobbyId, playerIds)`.
- **The owner's page must stay open** and in `wait`: a lobby whose owner is not heard of for a minute closes, and so does one whose
  owner leaves. A browser slows a page the player does not look at, which can be enough to close it.
- **`join` takes the seat at once.** `join(id, { reserve: true })` only holds it for 30 s, until `confirm(id)`: a start takes
  confirmed players only.
- **A match that runs already** takes more players while the lobby has room: `join` then answers `started` with the assignment.
- **`start` throws `no_ready_server`** (or shows it as `startError`) when no server was free yet: the lobby stays open,
  start again after a few seconds.
- **Names and metadata** are what players wrote: show them as text, never as HTML.

What a start sends as `config`, your server reads as the match's config; a lobby's `mode` is the match's. Every code is in
[errors.md](errors.md#lobbies).

## Chat

Text between players outside a match: parties, direct messages, and the channels your backend puts players in (guilds, a world
channel). Enable **Chat** in the console. Text inside a match is [Voice](#voice)'s.

```ts compile
import { Chat } from "@fluxarena/sdk/chat";

declare const playerId: string; // of Auth.signIn()
declare const token: () => Promise<string>; // () => auth.token()

const chat = new Chat({
  api: "https://api.example.com",
  playerId,
  token,
  onmessage: (m) => console.log(m.channelId, m.senderId, m.text),
  onjoined: (c) => console.log("now in", c.kind, c.channelId),
  onleft: (channelId) => console.log("out of", channelId),
  onclose: (e) => console.log("no more messages:", e.code), // `replaced`: another tab took over; `player_banned`
});
const channels = await chat.start();
for (const c of channels) console.log((await chat.history(c.channelId)).messages);

const party = await chat.createParty(["p_ben"]);
await chat.send(party.channelId, "ready?");
const ben = await chat.direct("p_ben");
await chat.send(ben.channelId, "just us");
```

- **`onmessage` gets each new message once and in order**, the player's own too, through a dropped connection as well. What was
  written before `start`, or before the player joined, is `history`'s; so is the older part of a long absence.
- **`send` throws** `rate_limited` when the player writes too fast (5 messages in 10 s by default) and `chat_message_refused` when
  your game's word filter refuses the message. The answered `text` is as the filter left it.
- **A party's owner** adds and removes players with `add` and `remove`; everyone may `leave`. When the owner leaves, the next one
  owns it.
- **`report(channelId, seq, reason)`** keeps the message for you to look at.
- Show text as text, never as HTML.

The live connection behind it, for a client in another language: a WebSocket on `GET <api>/v1/realtime`, whose first message is
`{"type":"auth","token":"<access token>"}`. It answers `ready`, then sends `{"type":"event","event":"chat.message","data":{…}}`.
After each `ready` and `resync`, read what you missed with the API.

## Voice

Players of a match talk and write to each other through the match's own server, whatever that server is written in. Enable **Voice**
in the console (and **Text chat**, for text), then choose on its Voice page whom the players of each queue hear. In the queue's
config it is `"comms": {"voice": "team", "text": "team"}` under `arena`; each is `off`, `team` or `all`. A lobby says it when it is
opened, and your backend when it asks for a match. A game server can change it while the match is played
([framework](framework.md#voice-and-text)).

| The queue makes | `team` reaches | `all` reaches |
| --- | --- | --- |
| Teams of two or more | The player's own team | Everyone in the match |
| One team, or none: co-op, free-for-all | Everyone in the match | Everyone in the match |
| Teams of one, such as a duel | Nobody: use `all` | Everyone in the match |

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

**Push to talk** is the default: nothing is sent until `talk(true)`. `open: true` keeps the microphone open instead.

**What players need.** A page served over `https` (or from `localhost`), or browsers give no microphone; a player who refuses it
still hears the others. A current browser: voice is tested in Chrome, and not yet in Firefox or Safari. A network that lets UDP
through. The Unity SDK has no voice yet.

**Encryption.** Voices are encrypted from player to player. The server passes them on and never has the key, which
the players get from FluxArena's API. Voices are not recorded. Text is not encrypted like that: the server applies your game's word
filter to it. Show it as text, never as HTML.

**What can go wrong.** `joinVoice` throws `comms_off` when the match has neither voice nor text, `comms_unavailable` where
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
