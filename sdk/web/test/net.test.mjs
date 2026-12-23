// The Web SDK's connecting and joining, with stand-ins of the browser's transports (arena plan P2.5 T05, E18, E19, E22).
// Real browsers are TestWebSDKBrowser's.
import { test } from "node:test";
import assert from "node:assert/strict";
import { connect, join, onPort, ConnectError } from "../dist/src/index.js";

// socket is a WebSocket stand-in whose server answers each message with what serve returns.
const socket = (serve, opens = true) => class {
  constructor(url) {
    this.url = url;
    setTimeout(() => (opens ? this.onopen?.() : this.onerror?.()), 1);
  }
  send(m) {
    const answer = serve(JSON.parse(m), this);
    if (answer) setTimeout(() => this.onmessage?.({ data: JSON.stringify(answer) }), 1);
  }
  close() {}
};
// transport is a WebTransport stand-in that echoes lines, cut in two so a message spans reads.
const transport = (seen, ready = Promise.resolve()) => class {
  constructor(url, o) {
    seen.push({ url, hashes: o.serverCertificateHashes.map((h) => h.value.length) });
    this.ready = ready;
    this.closed = new Promise(() => {});
  }
  close() {}
  async createBidirectionalStream() {
    const t = new TransformStream({ transform(b, c) { c.enqueue(b.slice(0, 3)); c.enqueue(b.slice(3)); } });
    return { readable: t.readable, writable: t.writable };
  }
};

const both = { matchId: "m1", seats: [{ playerId: "p1", joinToken: "seat1" }], transports: [
  { type: "future", url: "x:" },
  { type: "webtransport", url: "https://1.2.3.4:7/play", certSha256: "ab".repeat(32), nextCertSha256: "cd".repeat(32) },
  { type: "ws", url: "ws://1.2.3.4:7/play" }] };
const code = (c) => (e) => e instanceof ConnectError && e.code === c;
const none = { WebTransport: undefined, WebSocket: undefined };

test("WebTransport first, both hashes pinned, messages whole", async () => {
  const seen = [];
  const c = await connect(both, { WebTransport: transport(seen), WebSocket: socket(() => {}) });
  assert.equal(c.transport, "webtransport");
  assert.deepEqual(seen, [{ url: "https://1.2.3.4:7/play", hashes: [32, 32] }]);
  c.send('{"héllo":1}');
  c.send("two");
  await new Promise((r) => setTimeout(r, 10)); // they wait for a handler
  const got = [];
  c.onmessage = (m) => got.push(m);
  assert.deepEqual(got, ['{"héllo":1}', "two"]);
});

test("WebSocket when WebTransport fails or never answers", async () => {
  for (const ready of [Promise.reject(new Error("no UDP")), new Promise(() => {})]) {
    ready.catch(() => {});
    const c = await connect(both, { WebTransport: transport([], ready), WebSocket: socket(() => {}), timeoutMs: 20 });
    assert.equal(c.transport, "ws");
  }
});

test("a match's other port is reached by its name, and never by itself", async () => {
  const seen = [];
  const WebSocket = class extends socket(() => {}, false) { constructor(u) { super(u); seen.push(u); } };
  const two = { ...both, transports: [both.transports[2]], ports: [{ name: "game", port: 7, transports: [both.transports[2]] },
    { name: "query", port: 8, protocol: "ws", transports: [{ type: "ws", url: "ws://1.2.3.4:8/play" }] }] };
  await assert.rejects(connect(two, { ...none, WebSocket }), code("connect_failed"));
  assert.deepEqual(seen, ["ws://1.2.3.4:7/play"]);
  const c = await connect(onPort(two, "query"), { ...none, WebSocket: class extends socket(() => {}) { constructor(u) { super(u); seen.push(u); } } });
  assert.equal(c.transport, "ws");
  assert.equal(seen[1], "ws://1.2.3.4:8/play");
  assert.throws(() => onPort(two, "voice"), code("no_port"));
});

test("typed errors: nothing usable, nothing connects, already over", async () => {
  await assert.rejects(connect({ matchId: "m", transports: [{ type: "tcp-tls", url: "x" }] }, { WebSocket: socket(() => {}) }), code("no_usable_transport"));
  await assert.rejects(connect(both, { ...none, WebSocket: socket(() => {}, false) }), code("connect_failed"));
  await assert.rejects(connect({ ...both, expiresAt: "2020-01-01T00:00:00Z" }), code("expired"));
});

test("join shows the seat, and tries again until the server has the match", async () => {
  let n = 0;
  const asked = [];
  const WebSocket = socket((m) => {
    asked.push(m);
    return ++n < 3 ? { type: "refused", reason: "no_match" } : { type: "joined", matchId: m.matchId, width: 800 };
  });
  const { connection, joined } = await join(both, "p1", { WebSocket, only: "ws", retryMs: 1 });
  assert.equal(joined.width, 800);
  assert.equal(connection.transport, "ws");
  assert.equal(asked.length, 3);
  assert.deepEqual(asked[0], { type: "join", matchId: "m1", playerId: "p1", seat: "seat1" });
});

test("a refused seat is not tried again; a match that never comes ends the tries", async () => {
  let n = 0;
  const refuse = (reason) => socket(() => (n++, { type: "refused", reason }));
  await assert.rejects(join(both, "p1", { WebSocket: refuse("bad_signature"), only: "ws", retryMs: 1 }), code("bad_signature"));
  assert.equal(n, 1);
  await assert.rejects(join(both, "p1", { WebSocket: refuse("no_match"), only: "ws", retryMs: 1, tries: 3 }), code("no_match"));
  assert.equal(n, 4);
  await assert.rejects(join(both, "p2", { only: "ws" }), code("no_seat"));
});

test("onclose is called once when the server hangs up, and not after close()", async () => {
  let ws;
  const S = class extends socket(() => {}) { constructor(u) { super(u); ws = this; } };
  for (const [closeFirst, want] of [[false, 1], [true, 0]]) {
    const c = await connect(both, { WebSocket: S, only: "ws" });
    let closed = 0;
    c.onclose = () => closed++;
    if (closeFirst) c.close();
    ws.onclose();
    ws.onclose();
    assert.equal(closed, want);
  }
});
