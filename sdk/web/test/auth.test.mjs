// The Web SDK's sign-in against a stand-in of the public API (arena plan P2.5 T05, E22-E24).
import { test } from "node:test";
import assert from "node:assert/strict";
import { Auth, ArenaError } from "../dist/src/index.js";

const memory = () => {
  const m = new Map();
  return { m, getItem: (k) => m.get(k) ?? null, setItem: (k, v) => void m.set(k, v), removeItem: (k) => void m.delete(k) };
};

// api answers sign-ins and refreshes; a refresh token works once, as identity's does.
function api({ lifeMs = 3_600_000, refresh } = {}) {
  let n = 0;
  const calls = [], used = new Set();
  const tokens = () => ({ playerId: "p_1", accessToken: "at_" + ++n, accessTokenExpiresAt: new Date(Date.now() + lifeMs).toISOString(), refreshToken: "rt_" + n, refreshTokenExpiresAt: new Date(Date.now() + 1e9).toISOString() });
  const fetch = async (url, init) => {
    const path = new URL(url).pathname, body = JSON.parse(init.body);
    calls.push({ path, body, auth: init.headers.Authorization });
    await new Promise((r) => setTimeout(r, 5));
    if (path.endsWith("/refresh")) {
      if (refresh) return refresh();
      if (used.has(body.refreshToken)) return new Response(JSON.stringify({ code: "refresh_reused" }), { status: 401 });
      used.add(body.refreshToken);
    }
    return new Response(JSON.stringify({ tokens: tokens() }), { status: 200 });
  };
  return { fetch, calls };
}

const make = (a, more = {}) => new Auth({ api: "http://api.test/", clientKey: "ck_1", fetch: a.fetch, storage: memory(), ...more });

test("a guest signs in once, and the same device ID comes back after sign-out", async () => {
  const a = api(), storage = memory();
  const auth = make(a, { storage });
  assert.equal((await auth.signIn()).accessToken, "at_1");
  assert.equal(await auth.token(), "at_1");
  assert.equal(a.calls.length, 1);
  assert.equal(a.calls[0].auth, "Bearer ck_1");
  assert.match(a.calls[0].body.deviceId, /^[0-9a-f]{32}$/);
  await auth.signOut();
  await auth.signIn();
  assert.equal(a.calls[1].body.deviceId, a.calls[0].body.deviceId);
  await auth.signOut(true);
  await auth.signIn();
  assert.notEqual(a.calls[2].body.deviceId, a.calls[0].body.deviceId);
  // Another page of the site finds the session.
  assert.equal(await make(a, { storage }).token(), "at_3");
});

test("one refresh runs at a time", async () => {
  const a = api({ lifeMs: 1000 }); // always about to end
  const auth = make(a);
  await auth.signIn();
  const got = await Promise.all([auth.token(), auth.token(), auth.token()]);
  assert.deepEqual(got, ["at_2", "at_2", "at_2"]);
  assert.deepEqual(a.calls.map((c) => c.path.split("/").pop()), ["anonymous", "refresh"]);
});

test("a refused refresh signs the guest in again and says so; a server error keeps the session", async () => {
  let again = 0, status = 503;
  const a = api({ lifeMs: 1000, refresh: () => new Response(JSON.stringify({ code: "nope" }), { status }) });
  const auth = make(a, { onSignedInAgain: () => again++ });
  await auth.signIn();
  await assert.rejects(auth.token(), (e) => e instanceof ArenaError && e.status === 503);
  assert.equal(again, 0);
  status = 401;
  assert.equal(await auth.token(), "at_2");
  assert.equal(again, 1);
  assert.equal(a.calls.at(-1).body.deviceId, a.calls[0].body.deviceId);
});

test("a banned player is told until when, and is not signed in again", async () => {
  const until = "2027-01-31T00:00:00Z";
  const a = api({ lifeMs: 1000, refresh: () => new Response(JSON.stringify({ code: "player_banned", message: "banned", until }), { status: 403 }) });
  const auth = make(a);
  await auth.signIn();
  await assert.rejects(auth.token(), (e) => e instanceof ArenaError && e.code === "player_banned" && e.until === until);
  assert.deepEqual(a.calls.map((c) => c.path.split("/").pop()), ["anonymous", "refresh"]);
});

test("a storage that holds nonsense is a new sign-in", async () => {
  const a = api(), storage = memory();
  storage.setItem("fluxarena.tokens", "{cut of");
  assert.equal(await make(a, { storage }).token(), "at_1");
});
