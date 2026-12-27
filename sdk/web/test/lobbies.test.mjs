// The Web SDK's lobbies against a small stand-in of the API (arena plan P2.3 T16). That the platform and `arena dev` answer so
// is arena's own test.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Lobbies } from "../dist/src/lobbies.js";

function standIn(answer) {
  const calls = [];
  const fetch = async (url, init) => {
    const u = new URL(url);
    const c = { method: init.method, path: u.pathname, query: u.searchParams, body: init.body && JSON.parse(init.body) };
    calls.push(c);
    const a = answer(c, calls);
    if (a instanceof Error) throw a;
    return new Response(JSON.stringify(a[1]), { status: a[0] });
  };
  return { calls, lobbies: new Lobbies({ api: "http://api.test/", playerId: "p_1", token: async () => "tok", pollMs: 1, fetch }) };
}
const seat = (playerId, confirmed = true) => ({ playerId, confirmed });
const wire = (more = {}) => ({ lobbyId: "lby_1", name: "Ann's", ownerPlayerId: "p_1", access: "ACCESS_PUBLIC", state: "LOBBY_STATE_OPEN", maxPlayers: 4, members: [seat("p_1")], ...more });
const code = (want) => (e) => e.code === want;

test("a lobby opens with the platform's words for access and comms, and is listed with a filter", async () => {
  const { calls, lobbies } = standIn((c) => [200, c.method === "POST" ? { lobby: wire() } : { lobbies: [wire()], nextPageToken: "n" }]);
  const l = await lobbies.create({ name: "Ann's", maxPlayers: 4, access: "password", password: "x", comms: { voice: "team" } });
  assert.deepEqual(calls[0].body, { name: "Ann's", maxPlayers: 4, password: "x", access: "ACCESS_PASSWORD", comms: { voice: "MATCH_REACH_TEAM", text: "MATCH_REACH_OFF" } });
  assert.equal(l.access, "public");
  assert.equal(l.state, "open");
  assert.deepEqual(l.metadata, {});
  const p = await lobbies.list({ mode: "duel", filter: { map: "docks", ranked: true } });
  assert.equal(p.next, "n");
  assert.deepEqual(calls[1].query.getAll("filter"), ["map=docks", "ranked=true"]);
  assert.equal(calls[1].query.get("mode"), "duel");
});

test("joining confirms the seat, unless it is only reserved or the match already runs", async () => {
  let state = "LOBBY_STATE_OPEN";
  const { calls, lobbies } = standIn(() => [200, { lobby: wire({ state }) }]);
  await lobbies.join("lby_1", { team: 1 });
  assert.deepEqual(calls.map((c) => c.path), ["/v1/lobbies/lby_1/join", "/v1/lobbies/lby_1/confirm"]);
  assert.deepEqual(calls[0].body, { team: 1 });
  await lobbies.join("lby_1", { reserve: true });
  state = "LOBBY_STATE_STARTED";
  await lobbies.join("lby_1");
  assert.equal(calls.length, 4);
});

test("waiting keeps the owner's lobby open, tells each change once, outlasts a lost network and ends with the assignment", async () => {
  let reads = 0;
  const { calls, lobbies } = standIn((c) => {
    if (c.method === "POST") return [200, {}];
    switch (++reads) {
      case 1: case 2: return [200, { lobby: wire() }];
      case 3: return new TypeError("fetch failed");
      case 4: return [503, { code: "unavailable" }];
      case 5: return [200, { lobby: wire({ startError: "no_ready_server" }) }];
      default: return [200, { lobby: wire({ state: "LOBBY_STATE_STARTED", assignment: { matchId: "mat_1" } }) }];
    }
  });
  const seen = [];
  const l = await lobbies.wait("lby_1", { onchange: (x) => seen.push(x.startError ?? x.state) });
  assert.equal(l.assignment.matchId, "mat_1");
  assert.deepEqual(seen, ["open", "no_ready_server", "started"]);
  assert.equal(calls.filter((c) => c.path.endsWith("/heartbeat")).length, 1);
});

test("who does not own the lobby sends no heartbeat; a closed lobby, a lost seat, the game's own error and an abort end the wait", async () => {
  let l = wire({ ownerPlayerId: "p_2", members: [seat("p_1"), seat("p_2")], state: "LOBBY_STATE_CLOSED" });
  const { calls, lobbies } = standIn(() => [200, { lobby: l }]);
  await assert.rejects(lobbies.wait("lby_1"), code("lobby_closed"));
  l = { ...l, state: "LOBBY_STATE_OPEN", members: [seat("p_2")] };
  await assert.rejects(lobbies.wait("lby_1"), code("lobby_no_seat"));
  l = { ...l, members: [seat("p_1")] };
  await assert.rejects(lobbies.wait("lby_1", { onchange: () => { throw new TypeError("the game's"); } }), /the game's/);
  const stop = new AbortController();
  await assert.rejects(lobbies.wait("lby_1", { signal: stop.signal, onchange: () => setTimeout(() => stop.abort(new Error("left")), 5) }), /left/);
  assert.ok(calls.every((c) => c.method === "GET"));
});
