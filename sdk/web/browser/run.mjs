// TestWebSDKBrowser (arena plan P2.5 T05, E18, E22, E23): the compiled SDK in real Chromium against a server on
// framework/transport (server.go). `make ui` runs it.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const at = (p) => fileURLToPath(new URL(p, import.meta.url));
const server = spawn(process.env.SERVER, [at("../dist/src")], { stdio: ["pipe", "pipe", "inherit"] });
const { value: line } = await createInterface({ input: server.stdout })[Symbol.asyncIterator]().next();
const s = JSON.parse(line);
// A name for 127.0.0.1 that, unlike it, is no secure context: a page there has no WebTransport.
const insecure = "insecure.test";
const browser = await chromium.launch({ headless: true, args: [`--host-resolver-rules=MAP ${insecure} 127.0.0.1`] });

const wrong = "00".repeat(32);
const assignment = (o = {}) => ({
  matchId: "m1",
  seats: [{ playerId: "p1", joinToken: o.seat ?? "good" }],
  transports: [
    { type: "webtransport", url: `https://127.0.0.1:${o.udp ?? s.game}/play`, certSha256: o.hash ?? wrong, nextCertSha256: o.next ?? s.hash },
    { type: "ws", url: `ws://127.0.0.1:${s.game}/play` },
  ],
});
// join joins in the page and echoes a message; it answers the transport and the echo, or the error's code.
const join = (page, a, options = {}) =>
  page.evaluate(async ([a, options]) => {
    try {
      const { connection: c, joined } = await window.sdk.join(a, "p1", options);
      const echo = await new Promise((resolve) => { c.onmessage = resolve; c.send("héllo"); });
      c.close();
      return [c.transport, joined.playerId, echo];
    } catch (e) {
      return [e.name, e.code];
    }
  }, [a, options]);

const tests = {
  "webtransport, either hash": async (open) => {
    const page = await open();
    assert.deepEqual(await join(page, assignment()), ["webtransport", "p1", "héllo"]);
    assert.deepEqual(await join(page, assignment({ hash: s.hash, next: wrong })), ["webtransport", "p1", "héllo"]);
  },
  "a wrong hash refused": async (open) => {
    const page = await open();
    assert.deepEqual(await join(page, assignment({ next: wrong }), { only: "webtransport", tries: 1 }), ["ConnectError", "connect_failed"]);
  },
  "ws outside a secure context": async (open) => {
    const page = await open(insecure);
    assert.equal(await page.evaluate(() => isSecureContext), false);
    assert.deepEqual(await join(page, assignment()), ["ws", "p1", "héllo"]);
  },
  "ws where UDP does not reach": async (open) => {
    const page = await open(); // nothing answers on the discard port
    assert.deepEqual(await join(page, assignment({ udp: 9 }), { timeoutMs: 500 }), ["ws", "p1", "héllo"]);
  },
  "the same seat after a reload": async (open) => {
    const page = await open();
    assert.equal((await join(page, assignment()))[1], "p1");
    await page.reload();
    await page.waitForFunction(() => window.sdk);
    assert.equal((await join(page, assignment()))[1], "p1");
    assert.deepEqual(await join(page, assignment({ seat: "forged" })), ["ConnectError", "bad_signature"]);
  },
  "two tabs refresh once": async (open) => {
    const context = await browser.newContext();
    const [a, b] = [await open("127.0.0.1", context), await open("127.0.0.1", context)];
    const token = (page) => page.evaluate(() => (window.auth ??= new window.sdk.Auth({ api: location.origin, clientKey: "ck_1" })).token());
    await token(a); // signs in; its access token is about to end
    assert.deepEqual(await Promise.all([token(a), token(b), token(b)]), ["at2", "at2", "at2"]);
    assert.deepEqual(await (await fetch(`http://127.0.0.1:${s.web}/calls`)).json(), ["anonymous", "refresh"]);
    await context.close();
  },
};

let failed = 0;
for (const [name, run] of Object.entries(tests)) {
  const pages = [];
  const open = async (host = "127.0.0.1", context = browser) => {
    const page = await context.newPage();
    pages.push(page);
    page.on("pageerror", (e) => console.log(`    page: ${e.message}`));
    await page.goto(`http://${host}:${s.web}/`);
    await page.waitForFunction(() => window.sdk);
    return page;
  };
  const start = Date.now();
  let error;
  try {
    await run(open);
  } catch (e) {
    error = e;
    failed++;
  }
  console.log(`--- ${error ? "FAIL" : "PASS"}: TestWebSDKBrowser/${name.replaceAll(" ", "_")} (${((Date.now() - start) / 1000).toFixed(2)}s)`);
  if (error) console.log(`    ${error.message}`);
  await Promise.all(pages.map((p) => p.close()));
}
await browser.close();
server.stdin.end();
process.exitCode = failed ? 1 : 0;
