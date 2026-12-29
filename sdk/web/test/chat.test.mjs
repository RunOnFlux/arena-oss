// The Web SDK's chat against a small stand-in of the API and of the live connection (arena plan P2.4, P2.1 D56-D60).
import { test, mock } from "node:test";
import assert from "node:assert/strict";
import { Chat } from "../dist/src/chat.js";
import { Live } from "../dist/src/live.js";
import { ArenaError } from "../dist/src/matchmaking.js";

const settle = async () => { for (let i = 0; i < 30; i++) await new Promise((r) => setImmediate(r)); };

/** A platform of channels with messages, and the sockets opened to it. */
function platform() {
  const p = { channels: new Map(), sockets: [], calls: [], fail: 0, tokens: 0 };
  p.say = (ch, text, event = true) => {
    const c = p.channels.get(ch);
    const m = { channelId: ch, seq: c.length + 1, messageId: `msg_${c.length + 1}`, senderId: "p_2", text, sentAt: "2026-12-27T01:00:00Z" };
    c.push(m);
    if (event) p.event("chat.message", m);
    return m;
  };
  p.event = (event, data) => p.sockets.at(-1).tell({ type: "event", event, data });
  p.WebSocket = class {
    readyState = 0;
    sent = [];
    constructor(url) { this.url = url; p.sockets.push(this); }
    send(m) { this.sent.push(JSON.parse(m)); }
    close() { this.readyState = 3; }
    tell(f) { this.onmessage?.({ data: JSON.stringify(f) }); }
    open(more = {}) { this.readyState = 1; this.onopen(); this.tell({ type: "ready", pingSeconds: 20, ...more }); }
    end(code) { this.readyState = 3; this.onclose({ code }); }
  };
  const wire = ([id, c]) => ({ channelId: id, kind: "CHANNEL_KIND_PARTY", lastSeq: c.length || undefined });
  p.fetch = async (url, init) => {
    const u = new URL(url), body = init.body && JSON.parse(init.body);
    p.calls.push({ method: init.method, path: u.pathname, body });
    if (p.fail > 0) { p.fail--; throw new TypeError("fetch failed"); }
    const answer = (b, status = 200) => new Response(JSON.stringify(b), { status });
    const [, id, rest] = u.pathname.match(/channels\/([^/]+)\/?(.*)$/) ?? [];
    if (!id) return answer({ channels: [...p.channels].map(wire) });
    const c = p.channels.get(id);
    if (!c) return answer({ code: "not_found" }, 404);
    if (!rest) return answer({ channel: wire([id, c]) });
    if (init.method === "POST") return answer({ message: p.say(id, body.text) });
    const after = Number(u.searchParams.get("afterSeq"));
    const page = c.filter((m) => m && m.seq > after).slice(0, 2);
    return answer({ messages: page, more: page.length > 0 && page.at(-1).seq < c.length });
  };
  const got = [];
  p.got = got;
  p.chat = new Chat({
    api: "http://api.test", playerId: "p_1", token: async () => `tok${++p.tokens}`, fetch: p.fetch, WebSocket: p.WebSocket,
    onmessage: (m) => got.push(`${m.channelId}:${m.seq}`), onjoined: (c) => got.push(`+${c.channelId}`), onleft: (c) => got.push(`-${c}`), onclose: (e) => got.push(e.code),
  });
  return p;
}

test("messages come once and in order, whatever the connection loses or repeats", async () => {
  const p = platform();
  p.channels.set("ch_a", []);
  p.say("ch_a", "before", false);
  assert.equal((await p.chat.start())[0].lastSeq, 1);
  await settle();
  const s = p.sockets[0];
  assert.equal(s.url, "ws://api.test/v1/realtime");
  s.open();
  assert.match(s.sent[0].token, /^tok/);
  await settle();
  assert.deepEqual(p.got, []); // what was there before is history's
  const two = p.say("ch_a", "2");
  p.event("chat.message", two);
  for (const t of ["3", "4", "5"]) p.say("ch_a", t, false);
  p.say("ch_a", "6");
  p.event("module.unknown", {});
  await settle();
  assert.deepEqual(p.got, ["ch_a:2", "ch_a:3", "ch_a:4", "ch_a:5", "ch_a:6"]);
  p.say("ch_a", "7", false);
  s.tell({ type: "resync" });
  await settle();
  assert.equal(p.got.at(-1), "ch_a:7");
  p.chat.close();
});

test("a message past the retention leaves a gap and stops nothing", async () => {
  const p = platform();
  p.channels.set("ch_a", []);
  await p.chat.start();
  await settle();
  p.sockets[0].open();
  await settle();
  p.say("ch_a", "1", false);
  p.say("ch_a", "2", false);
  p.channels.get("ch_a")[0] = undefined;
  p.say("ch_a", "3");
  await settle();
  assert.deepEqual(p.got, ["ch_a:2", "ch_a:3"]);
  p.chat.close();
});

test("channels are joined and left by events, by a message, and by catching up", async () => {
  const p = platform();
  await p.chat.start();
  await settle();
  p.sockets[0].open();
  await settle();
  p.channels.set("ch_b", []);
  p.event("chat.channel.joined", { channelId: "ch_b" });
  p.event("chat.channel.joined", { channelId: "ch_b" });
  await settle();
  p.say("ch_b", "hello");
  p.channels.set("ch_c", []);
  p.say("ch_c", "sooner than its event");
  await settle();
  assert.deepEqual(p.got.splice(0), ["+ch_b", "ch_b:1", "+ch_c", "ch_c:1"]);
  p.event("chat.channel.left", { channelId: "ch_b" });
  p.channels.clear();
  p.sockets[0].tell({ type: "resync" });
  await settle();
  assert.deepEqual(p.got, ["-ch_b", "-ch_c"]);
  p.chat.close();
});

test("a send whose answer was lost goes again with the same ID; a refusal does not", async () => {
  const p = platform();
  p.channels.set("ch_a", []);
  p.sockets.push({ tell() {} });
  p.fail = 1;
  assert.equal((await p.chat.send("ch_a", "hi")).seq, 1);
  const [a, b] = p.calls;
  assert.equal(a.body.clientMessageId, b.body.clientMessageId);
  p.fetch = undefined;
  const refused = new Chat({ api: "http://api.test", playerId: "p_1", token: "t", fetch: async () => { p.n = (p.n ?? 0) + 1; return new Response('{"code":"rate_limited"}', { status: 429 }); } });
  await assert.rejects(refused.send("ch_a", "hi"), (e) => e.code === "rate_limited");
  assert.equal(p.n, 1);
});

test("a banned player's connection ends for good, whichever way it learns of the ban", async () => {
  mock.timers.enable({ apis: ["setTimeout", "Date"] });
  try {
    const p = platform();
    await p.chat.start();
    await settle();
    p.sockets[0].open();
    p.sockets[0].end(4405);
    mock.timers.tick(100_000);
    await settle();
    assert.equal(p.sockets.length, 1);
    assert.equal(p.got.at(-1), "player_banned");
    // The next token is refused before any connection.
    const ends = [];
    const live = new Live({ api: "http://api.test", playerId: "p_1", WebSocket: class { constructor() { ends.push("opened"); } },
      token: async () => { throw new ArenaError(403, "player_banned", "banned", "2027-01-31T00:00:00Z"); } },
      { onevent() {}, oncatchup() {}, onend: (e) => ends.push(e.until) });
    await settle();
    mock.timers.tick(100_000);
    await settle();
    assert.deepEqual(ends, ["2027-01-31T00:00:00Z"]);
    live.close();
  } finally {
    mock.timers.reset();
  }
});

test("the connection comes back by its close code, renews its token, and polling stands in for it", async () => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: Date.parse("2026-12-27T01:00:00Z") });
  mock.method(Math, "random", () => 0.5);
  try {
    const p = platform();
    p.channels.set("ch_a", []);
    await p.chat.start();
    await settle();
    // No socket yet: a message still arrives, by polling.
    p.say("ch_a", "1", false);
    mock.timers.tick(3000);
    await settle();
    assert.deepEqual(p.got.splice(0), ["ch_a:1"]);
    p.sockets[0].open({ expiresAt: "2026-12-27T01:02:00Z" });
    await settle();
    mock.timers.tick(15_000);
    p.sockets[0].tell({ type: "ping" });
    assert.equal(p.sockets[0].sent.length, 1);
    for (let i = 0; i < 5; i++) { mock.timers.tick(15_000); p.sockets[0].tell({ type: "ping" }); await settle(); }
    assert.equal(p.sockets[0].sent.length, 2); // 30 s before its end
    assert.notEqual(p.sockets[0].sent[1].token, p.sockets[0].sent[0].token);
    // 4408: at once. Silence for three pings: another too.
    p.sockets[0].end(4408);
    mock.timers.tick(0);
    await settle();
    assert.equal(p.sockets.length, 2);
    p.sockets[1].open();
    mock.timers.tick(60_000);
    mock.timers.tick(1000);
    await settle();
    assert.equal(p.sockets.length, 3);
    // Any other close: each wait twice as long.
    p.sockets[2].end(1006);
    mock.timers.tick(1999);
    await settle();
    assert.equal(p.sockets.length, 3);
    mock.timers.tick(1);
    await settle();
    assert.equal(p.sockets.length, 4);
    // Another tab took over: for good.
    p.sockets[3].end(4409);
    mock.timers.tick(100_000);
    await settle();
    assert.equal(p.sockets.length, 4);
    assert.equal(p.got.at(-1), "replaced");
  } finally {
    mock.timers.reset();
    mock.restoreAll();
  }
});
