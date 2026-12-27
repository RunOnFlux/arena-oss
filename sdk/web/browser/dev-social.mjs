// TestArenaDevSocial (arena plans P2.3 T16, P2.4 T20-T24): the Web SDK's chat and lobbies against `arena dev`: two friends meet
// in a party, one opens a lobby, the other joins it, and both play the match it starts. In Node, whose WebSocket is as a
// browser's; `make ui` runs it.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import { Auth, join } from "../dist/src/index.js";
import { Chat } from "../dist/src/chat.js";
import { Lobbies } from "../dist/src/lobbies.js";

const start = Date.now();
const dir = fileURLToPath(new URL("../../../examples/coins", import.meta.url));
const dev = spawn(process.env.ARENA, ["dev", dir, "--port", "0", "--json", "--timeout", "3m"], { stdio: ["ignore", "pipe", "inherit"] });
const ended = new Promise((resolve) => dev.on("exit", resolve));
const events = {};
const event = (kind) => (events[kind] ??= Promise.withResolvers());
createInterface({ input: dev.stdout }).on("line", (line) => {
  const e = JSON.parse(line);
  event(e.event).resolve(e);
});

/** What a page of one player holds. */
async function player({ api, clientKey }, name) {
  const kept = new Map([["fluxarena.device", name]]);
  const auth = new Auth({ api, clientKey, storage: { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => void kept.set(k, v), removeItem: (k) => void kept.delete(k) } });
  const { playerId } = await auth.signIn();
  const me = { api, playerId, token: () => auth.token() };
  const heard = [];
  let wake = () => {};
  const tell = (x) => { heard.push(x); wake(); };
  const chat = new Chat({ ...me, onmessage: (m) => tell(m), onjoined: (c) => tell(c), onleft: (id) => tell(id) });
  await chat.start();
  const next = async () => {
    while (!heard.length) await new Promise((r) => (wake = r));
    return heard.shift();
  };
  return { playerId, chat, lobbies: new Lobbies({ ...me, pollMs: 100 }), next };
}

let error;
const late = setTimeout(() => { console.log("--- FAIL: TestArenaDevSocial: not within 2 minutes"); dev.kill("SIGINT"); process.exit(1); }, 120_000);
try {
  const page = await event("page").promise;
  await event("running").promise;
  const [ann, bob] = [await player(page, "ann"), await player(page, "bob")];

  const party = await ann.chat.createParty([bob.playerId]);
  assert.equal((await bob.next()).channelId, party.channelId);
  assert.equal((await ann.next()).kind, "party");
  await ann.chat.send(party.channelId, "come to my lobby");
  const m = await bob.next();
  assert.deepEqual([m.seq, m.senderId, m.text], [1, ann.playerId, "come to my lobby"]);
  assert.deepEqual((await bob.chat.history(party.channelId)).messages.map((x) => x.text), ["come to my lobby"]);

  const mine = await ann.lobbies.create({ name: "Ann's", maxPlayers: 2, access: "private", metadata: { map: "docks" } });
  await ann.lobbies.invite(mine.lobbyId, [bob.playerId]);
  assert.deepEqual((await bob.lobbies.list()).lobbies, []); // a private one is not listed
  const joined = await bob.lobbies.join(mine.lobbyId);
  assert.ok(joined.members.every((x) => x.confirmed));
  const both = Promise.all([ann, bob].map((p) => p.lobbies.wait(mine.lobbyId)));
  await ann.lobbies.start(mine.lobbyId);
  const started = await both;
  assert.equal(started[0].assignment.matchId, started[1].assignment.matchId);
  const playing = await Promise.all([ann, bob].map((p, i) => join(started[i].assignment, p.playerId, { only: "ws" })));
  for (const { connection } of playing) connection.close();

  await bob.chat.leave(party.channelId);
  assert.equal(await bob.next(), party.channelId);
  ann.chat.close();
  bob.chat.close();
} catch (e) {
  error = e;
}
clearTimeout(late);
dev.kill("SIGINT");
await ended;
console.log(`--- ${error ? "FAIL" : "PASS"}: TestArenaDevSocial (${((Date.now() - start) / 1000).toFixed(2)}s)`);
if (error) console.log(`    ${error.stack}`);
process.exit(error ? 1 : 0);
