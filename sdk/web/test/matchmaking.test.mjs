// The Web SDK's matchmaking calls against a stand-in of the public API (arena plan P2.3 T06; the API's options and
// votes are lane A's P2.3 D35, whose server side may not run yet): what each call sends, what it answers, the wait
// through VOTING to HOST_ASSIGNED, errors, and late join and rejoin.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Matchmaking, ArenaError, joined, tally, byChooser } from "../dist/src/index.js";

// standIn answers each call by its "METHOD path" from routes (a function of the request, or a value), recording it.
function standIn(routes) {
  const calls = [];
  const fetch = async (url, init) => {
    const path = new URL(url).pathname;
    const call = { method: init.method, path, auth: init.headers.Authorization, body: init.body ? JSON.parse(init.body) : undefined };
    calls.push(call);
    const route = routes[`${init.method} ${path}`];
    if (!route) return new Response(JSON.stringify({ code: "not_found", message: "no route" }), { status: 404 });
    const [status, body] = typeof route === "function" ? route(call, calls) : route;
    return new Response(body === undefined ? "" : JSON.stringify(body), { status });
  };
  return { fetch, calls };
}

const mm = (routes, more = {}) => {
  const s = standIn(routes);
  return { s, mm: new Matchmaking({ api: "http://api.test/", token: "pt_1", fetch: s.fetch, pollMs: 1, ...more }) };
};

test("queueOptions lists the options, empty when the studio allows none", async () => {
  const options = [
    { name: "mode", chosenBy: "player", values: ["coop", "pvp"], default: "coop" },
    { name: "map", chosenBy: "vote", values: ["dunes", "harbor"], default: "dunes" },
  ];
  const { s, mm: a } = mm({ "GET /v1/matchmaking/queues/default/options": [200, { options }] });
  assert.deepEqual(await a.queueOptions("default"), options);
  assert.equal(s.calls[0].auth, "Bearer pt_1");
  const { mm: b } = mm({ "GET /v1/matchmaking/queues/default/options": [200, {}] });
  assert.deepEqual(await b.queueOptions("default"), []);
  assert.deepEqual(byChooser(options), { player: [options[0]], vote: [options[1]] });
});

test("createTicket sends the players' choices; option_not_allowed is an ArenaError", async () => {
  const { s, mm: a } = mm({
    "POST /v1/matchmaking/tickets": (call) =>
      call.body.players[0].options?.mode?.values?.[0] === "secret"
        ? [400, { code: "option_not_allowed", message: "mode secret is not allowed" }]
        : [200, { ticket: { ticketId: "tkt_1", state: "TICKET_STATE_SEARCHING" } }],
  });
  const t = await a.createTicket("default", [{ playerId: "p1", options: { mode: { values: ["pvp"] } } }]);
  assert.equal(t.ticketId, "tkt_1");
  assert.deepEqual(s.calls[0].body, { queue: "default", players: [{ playerId: "p1", options: { mode: { values: ["pvp"] } } }] });
  await assert.rejects(a.createTicket("default", [{ playerId: "p1", options: { mode: { values: ["secret"] } } }]), (e) => {
    assert.ok(e instanceof ArenaError);
    assert.equal(e.status, 400);
    assert.equal(e.code, "option_not_allowed");
    return true;
  });
});

test("wait goes through VOTING, shows the tally, and resolves at HOST_ASSIGNED with the decided options", async () => {
  const states = [
    { ticketId: "tkt_1", state: "TICKET_STATE_SEARCHING" },
    { ticketId: "tkt_1", state: "TICKET_STATE_VOTING", vote: { closesAt: "2026-12-20T12:00:10Z", voters: 2, voted: 0, options: [{ name: "map", counts: [{ value: "dunes", votes: 0 }, { value: "harbor", votes: 0 }] }] } },
    { ticketId: "tkt_1", state: "TICKET_STATE_VOTING", vote: { closesAt: "2026-12-20T12:00:10Z", voters: 2, voted: 2, options: [{ name: "map", counts: [{ value: "dunes", votes: 1 }, { value: "harbor", votes: 1 }] }] } },
    { ticketId: "tkt_1", state: "TICKET_STATE_MATCH_FOUND", options: { map: "harbor" } },
    { ticketId: "tkt_1", state: "TICKET_STATE_HOST_ASSIGNED", options: { map: "harbor" }, assignment: { matchId: "m_1", seats: [{ playerId: "p1", joinToken: "jt" }] } },
  ];
  let n = 0;
  const { s, mm: a } = mm({
    "GET /v1/matchmaking/tickets/tkt_1": () => [200, { ticket: states[Math.min(n++, states.length - 1)] }],
    "POST /v1/matchmaking/tickets/tkt_1/votes": (call) => [200, { ticket: { ...states[1], vote: { ...states[1].vote, voted: 1 } } }],
  });
  const seen = [], tallies = [];
  const t = await a.wait("tkt_1", {
    onState: (x) => seen.push(x.state),
    onVote: async (v) => {
      tallies.push(v.voted);
      if (v.voted === 0) await a.vote("tkt_1", "map", "harbor");
    },
  });
  assert.deepEqual(seen, ["TICKET_STATE_SEARCHING", "TICKET_STATE_VOTING", "TICKET_STATE_MATCH_FOUND", "TICKET_STATE_HOST_ASSIGNED"]);
  assert.deepEqual(tallies, [0, 2]);
  assert.equal(t.assignment.matchId, "m_1");
  assert.deepEqual(t.options, { map: "harbor" });
  assert.equal(joined(t), "new");
  const vote = s.calls.find((c) => c.method === "POST");
  assert.deepEqual(vote.body, { option: "map", value: "harbor" });
  assert.deepEqual(tally(states[2].vote, "map"), [{ value: "dunes", votes: 1 }, { value: "harbor", votes: 1 }]);
  assert.deepEqual(tally({ ...states[2].vote, options: [{ name: "map", counts: [{ value: "a", votes: 1 }, { value: "b", votes: 3 }] }] }, "map")[0], { value: "b", votes: 3 });
  assert.deepEqual(tally(states[2].vote, "mode"), []);
});

test("vote_closed is an ArenaError", async () => {
  const { mm: a } = mm({ "POST /v1/matchmaking/tickets/tkt_1/votes": [409, { code: "vote_closed", message: "the vote has closed" }] });
  await assert.rejects(a.vote("tkt_1", "map", "dunes"), (e) => e instanceof ArenaError && e.code === "vote_closed" && e.status === 409);
});

test("a late join and a rejoin say so; a failed ticket rejects with its reason", async () => {
  for (const [how, want] of [["late_join", "late_join"], ["rejoin", "rejoin"], ["", "new"], [undefined, "new"]]) {
    const { mm: a } = mm({ "GET /v1/matchmaking/tickets/tkt_1": [200, { ticket: { ticketId: "tkt_1", state: "TICKET_STATE_HOST_ASSIGNED", joined: how, assignment: { matchId: "m_1" } } }] });
    assert.equal(joined(await a.wait("tkt_1")), want);
  }
  const { mm: f } = mm({ "GET /v1/matchmaking/tickets/tkt_1": [200, { ticket: { ticketId: "tkt_1", state: "TICKET_STATE_FAILED", reason: "expired" } }] });
  await assert.rejects(f.wait("tkt_1"), (e) => e instanceof ArenaError && e.code === "expired");
});

test("a token function is asked at each call; a wait stops on its signal; cancelTicket deletes", async () => {
  let k = 0;
  const { s, mm: a } = mm(
    { "GET /v1/matchmaking/tickets/tkt_1": [200, { ticket: { ticketId: "tkt_1", state: "TICKET_STATE_SEARCHING" } }], "DELETE /v1/matchmaking/tickets/tkt_1": [200, {}] },
    { token: () => `pt_${++k}`, pollMs: 5 },
  );
  const stop = new AbortController();
  const waiting = a.wait("tkt_1", { signal: stop.signal });
  setTimeout(() => stop.abort(new Error("stopped")), 30);
  await assert.rejects(waiting, /stopped/);
  await a.cancelTicket("tkt_1");
  assert.ok(s.calls.length >= 3);
  assert.notEqual(s.calls[0].auth, s.calls[1].auth);
  assert.equal(s.calls.at(-1).method, "DELETE");
});
