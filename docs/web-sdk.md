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
