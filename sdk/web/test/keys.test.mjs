// The Web SDK's keys and live config against a small stand-in of the API (arena plan P2.4 T06, T13).
import { test } from "node:test";
import assert from "node:assert/strict";
import { Keys, LiveConfig, ArenaError } from "../dist/src/index.js";

function standIn(answers) {
  const calls = [];
  const fetch = async (url, init) => {
    const u = new URL(url);
    calls.push({ call: `${init.method ?? "GET"} ${u.pathname}${u.search}`, auth: init.headers.Authorization, body: init.body && JSON.parse(init.body) });
    const [status, body] = answers.shift();
    return new Response(status === 204 ? null : JSON.stringify(body), { status });
  };
  return { calls, fetch };
}

test("a key's value goes out as JSON text and comes back as the value", async () => {
  const { calls, fetch } = standIn([
    [200, { entry: { key: "bag:1", size: 10 } }],
    [200, { entry: { key: "bag:1", json: '{"gold":5}', size: 10 } }],
    [404, { code: "not_found", message: "the player has no such key" }],
    [404, { code: "not_found", message: "the player has no such key" }],
    [429, { code: "resource_exhausted", message: "kv.maxKeys: at most 100 keys" }],
  ]);
  const keys = new Keys({ api: "http://api.test/", playerId: "p_1", token: async () => "tok", fetch });
  await keys.set("bag:1", { gold: 5 });
  assert.deepEqual(await keys.get("bag:1"), { gold: 5 });
  assert.equal(await keys.get("none"), undefined);
  await keys.delete("none");
  await assert.rejects(keys.set("new", null), (e) => e instanceof ArenaError && e.code === "resource_exhausted");
  assert.equal(calls[0].call, "PUT /v1/players/p_1/kv/bag%3A1");
  assert.equal(calls[0].auth, "Bearer tok");
  assert.deepEqual(calls.map((c) => c.body?.json), ['{"gold":5}', undefined, undefined, undefined, "null"]);
});

test("a list reads every page", async () => {
  const { calls, fetch } = standIn([
    [200, { entries: [{ key: "a_1", json: "1" }], nextPageToken: "t" }],
    [200, { entries: [{ key: "a_2", json: "null" }] }],
  ]);
  const keys = new Keys({ api: "http://api.test", playerId: "p_1", token: "tok", fetch });
  assert.deepEqual([...(await keys.list("a_"))], [["a_1", 1], ["a_2", null]]);
  assert.deepEqual(calls.map((c) => c.call), ["GET /v1/players/p_1/kv?prefix=a_", "GET /v1/players/p_1/kv?prefix=a_&pageToken=t"]);
});

test("the live config is read with the client key, names the version it holds, and takes a rollback's lower one", async () => {
  const { calls, fetch } = standIn([
    [200, { values: {}, pollSeconds: 60 }],
    [200, { version: 3, values: { speed: 5 }, pollSeconds: 60 }],
    [200, { version: 3, unchanged: true, pollSeconds: 60 }],
    [200, { version: 2, values: { speed: 4 }, pollSeconds: 60 }],
  ]);
  const config = new LiveConfig({ api: "http://api.test", clientKey: "ck_1", fetch });
  assert.deepEqual(await config.read(), {});
  for (const speed of [5, 5, 4]) assert.deepEqual(await config.read(), { speed });
  assert.equal(config.version, 2);
  assert.deepEqual(calls.map((c) => c.call), ["GET /v1/config", "GET /v1/config", "GET /v1/config?version=3", "GET /v1/config?version=3"]);
  assert.equal(calls[0].auth, "Bearer ck_1");
});

test("watch tells of each change once, and keeps the values while the platform is away", async () => {
  const poll = (rest) => [200, { pollSeconds: 0.01, ...rest }];
  const { fetch } = standIn([poll({ version: 1, values: { a: 1 } }), [503, { code: "unavailable" }], poll({ version: 1, unchanged: true }), poll({ version: 2, values: { a: 2 } }), [401, { code: "unauthenticated" }]]);
  const config = new LiveConfig({ api: "http://api.test", clientKey: "ck_1", fetch });
  const seen = [];
  await assert.rejects(config.watch((values, version) => seen.push([version, values.a])), (e) => e.code === "unauthenticated");
  assert.deepEqual(seen, [[1, 1], [2, 2]]);
  const stop = new AbortController();
  const again = new LiveConfig({ api: "http://api.test", clientKey: "ck_1", fetch: standIn([[200, { version: 1, values: {}, pollSeconds: 60 }]]).fetch });
  await again.watch(() => stop.abort(), stop.signal);
});
