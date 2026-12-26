// The Web SDK's saves against a small stand-in of the API (arena plan P2.4 T35): what each call sends, and what the game
// gets back. That the platform and `arena dev` answer so is arena's own test (TestFirstGame/arena-dev).
import { test } from "node:test";
import assert from "node:assert/strict";
import { Saves, ArenaError } from "../dist/src/index.js";

function standIn(answers) {
  const calls = [];
  const fetch = async (url, init) => {
    const u = new URL(url);
    calls.push({ method: init.method, path: u.pathname + u.search, auth: init.headers.Authorization, body: init.body && JSON.parse(init.body) });
    const [status, body] = answers.shift();
    return new Response(status === 204 ? null : JSON.stringify(body), { status });
  };
  return { calls, saves: new Saves({ api: "http://api.test/", playerId: "p_1", token: async () => "tok", fetch }) };
}
const at = "2026-12-26T12:00:00Z";

test("a save goes out as base64 and comes back as the same bytes", async () => {
  const bytes = Uint8Array.from({ length: 100_000 }, (_, i) => i % 256);
  const { calls, saves } = standIn([
    [200, { save: { playerId: "p_1", slot: "main", version: 1, size: bytes.length, updatedAt: at } }],
    [200, { save: { playerId: "p_1", slot: "main", version: 1, size: 7, updatedAt: at, blob: btoa("level 1") } }],
  ]);
  const wrote = await saves.put("main", bytes, { expectedVersion: 0 });
  assert.deepEqual(wrote, { slot: "main", version: 1, size: 100_000, updatedAt: at });
  assert.equal(calls[0].method, "PUT");
  assert.equal(calls[0].path, "/v1/players/p_1/saves/main");
  assert.equal(calls[0].auth, "Bearer tok");
  assert.equal(calls[0].body.expectedVersion, 0);
  assert.deepEqual(Uint8Array.from(Buffer.from(calls[0].body.blob, "base64")), bytes);
  const read = await saves.get("main");
  assert.equal(read.text(), "level 1");
  assert.equal(read.version, 1);
});

test("a slot with no save is undefined; a list is empty; an empty save has no bytes", async () => {
  const { saves } = standIn([
    [404, { code: "not_found", message: "the slot holds no save" }],
    [200, {}],
    [200, { save: { playerId: "p_1", slot: "main", version: 3, updatedAt: at } }],
  ]);
  assert.equal(await saves.get("main"), undefined);
  assert.deepEqual(await saves.list(), []);
  const empty = await saves.get("main");
  assert.equal(empty.size, 0);
  assert.equal(empty.text(), "");
});

test("a conflict and a limit are ArenaErrors with the platform's code", async () => {
  const { saves } = standIn([
    [409, { code: "version_conflict", message: "the save is at version 2" }],
    [429, { code: "saves_max_bytes", message: "at most 262144 bytes" }],
  ]);
  const code = (want) => (e) => e instanceof ArenaError && e.code === want;
  await assert.rejects(saves.put("main", "{}", { expectedVersion: 1 }), code("version_conflict"));
  await assert.rejects(saves.put("main", "{}", { overwrite: true }), code("saves_max_bytes"));
});

test("a deletion says what it deletes", async () => {
  const { calls, saves } = standIn([[204], [204]]);
  await saves.delete("main", { expectedVersion: 2 });
  await saves.delete("main", { overwrite: true });
  assert.deepEqual(calls.map((c) => `${c.method} ${c.path}`), [
    "DELETE /v1/players/p_1/saves/main?expectedVersion=2",
    "DELETE /v1/players/p_1/saves/main?overwrite=true",
  ]);
});
