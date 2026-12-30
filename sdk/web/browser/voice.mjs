// TestVoiceBrowser (arena plan P2.4 voice T05, T07): the SDK's voice module in real browsers with a made-up microphone,
// joined to the agent's own (agent/comms). BROWSER=firefox runs it there. `make ui` runs it in Chromium.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import * as playwright from "playwright-core";

const kind = process.env.BROWSER ?? "chromium";
const at = (p) => fileURLToPath(new URL(p, import.meta.url));
const server = spawn(process.env.SERVER, [at("../dist/src")], { stdio: ["pipe", "pipe", "inherit"] });
const { value: line } = await createInterface({ input: server.stdout })[Symbol.asyncIterator]().next();
const { web } = JSON.parse(line);
const browser = await playwright[kind].launch(
  kind === "firefox"
    ? { firefoxUserPrefs: { "media.navigator.streams.fake": true, "media.navigator.permission.disabled": true, "media.autoplay.default": 0, "media.peerconnection.ice.loopback": true, "media.peerconnection.ice.obfuscate_host_addresses": false } }
    : { args: ["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream", "--autoplay-policy=no-user-gesture-required"] },
);
const tell = (what) => fetch(`http://127.0.0.1:${web}/voice/${what}`, { method: "POST" });
const until = async (what, ok, ms = 10_000) => {
  for (const end = Date.now() + ms; ; await new Promise((r) => setTimeout(r, 50))) {
    if (await ok()) return;
    if (Date.now() > end) assert.fail(`not in ${ms / 1000} s: ${what}`);
  }
};

const pages = [];
/** A page of one player in the match's voice. */
async function player(id, { fallback = false, open = false } = {}) {
  const page = await browser.newPage();
  pages.push(page);
  page.on("pageerror", (e) => console.log(`    ${id}: ${e.message}`));
  await page.goto(`http://127.0.0.1:${web}/`);
  await page.waitForFunction(() => window.sdk);
  await page.evaluate(async ([id, fallback, open]) => {
    if (fallback) delete globalThis.RTCRtpScriptTransform;
    window.got = { messages: [], speaking: [], closed: "" };
    window.v = await window.voice.joinVoice({
      api: location.origin, playerId: id, open,
      assignment: { matchId: "m1", seats: [{ playerId: id, joinToken: id }] },
      onmessage: (m) => got.messages.push(`${m.from}: ${m.text}`),
      onspeaking: (s) => (got.speaking = s),
      onclose: (e) => (got.closed = e.code),
    });
  }, [id, fallback, open]);
  const of = (fn, a) => page.evaluate(fn, a);
  return {
    page,
    talk: (on) => of((on) => v.talk(on), on),
    say: (t) => of((t) => v.say(t).then(() => "sent", (e) => e.code), t),
    got: (k) => of((k) => got[k], k),
    // The energy of what was played so far: noise that could not be decoded has none.
    energy: () => of(async () => [...(await v.pc.getStats()).values()].filter((s) => s.type === "inbound-rtp").reduce((n, s) => n + (s.totalAudioEnergy ?? 0), 0)),
    packets: () => of(async () => [...(await v.pc.getStats()).values()].filter((s) => s.type === "inbound-rtp").reduce((n, s) => n + s.packetsReceived, 0)),
    sent: () => of(async () => [...(await v.pc.getStats()).values()].filter((s) => s.type === "outbound-rtp").reduce((n, s) => n + s.packetsSent, 0)),
  };
}
const hears = async (p, what) => {
  const before = await p.energy();
  await until(what, async () => (await p.energy()) > before + 1e-5);
};
const deaf = async (p, what) => {
  await new Promise((r) => setTimeout(r, 400)); // what is on its way
  const before = await p.energy();
  await new Promise((r) => setTimeout(r, 1000));
  assert.ok((await p.energy()) <= before + 1e-6, what);
};

const tests = {
  "a team hears its own": async () => {
    const [a1, a2, b1] = await Promise.all([player("a1"), player("a2"), player("b1")]);
    await a1.talk(true);
    await hears(a2, "a2 hears a1");
    await until("a2 sees who speaks", async () => (await a2.got("speaking")).join() === "a1");
    await deaf(b1, "b1 hears the other team");
    assert.equal(await b1.packets(), 0);
    const [n, t] = [await a1.sent(), Date.now()];
    await new Promise((r) => setTimeout(r, 2000));
    const perSecond = ((await a1.sent()) - n) / ((Date.now() - t) / 1000);
    console.log(`    ${perSecond.toFixed(1)} packets a second`);
    if (kind === "chromium") assert.ok(perSecond < 25, "packets of 60 ms");
    await a1.talk(false);
    await until("the sign goes out by itself", async () => (await a2.got("speaking")).length === 0);
    await a1.talk(true);
    await until("and comes back", async () => (await a2.got("speaking")).join() === "a1");
    await a2.page.evaluate(() => v.mute("a1"));
    assert.equal(await a2.page.evaluate(() => [...v.audio.values()].some((a) => a.muted)), true);
    await a1.talk(false);
    await until("the sign goes out", async () => (await a2.got("speaking")).length === 0);
    // Counted in packets: a browser fills the gap with a fading noise of its own.
    const closed = [await a1.sent(), await a2.packets()];
    await new Promise((r) => setTimeout(r, 1000));
    assert.deepEqual([await a1.sent(), await a2.packets()], closed, "a closed microphone sends");
    await tell("all");
    await a1.talk(true);
    await hears(b1, "everyone hears a1");
  },
  "text": async () => {
    const [a1, b1] = await Promise.all([player("a1"), player("b1")]);
    assert.equal(await a1.say("darn, hello"), "sent");
    await until("b1 reads it", async () => (await b1.got("messages")).join() === "a1: ****, hello");
    assert.equal((await a1.got("messages")).length, 1);
    assert.equal(await a1.say("x".repeat(200)), "too_long");
    await b1.page.evaluate(() => v.mute("a1"));
    assert.equal(await a1.say("still there?"), "sent");
    assert.equal((await b1.got("messages")).length, 1);
  },
  "no key, no voice": async () => {
    const [a1, a2, ax] = await Promise.all([player("a1", { open: true }), player("a2"), player("ax")]);
    await hears(a2, "a2 hears a1");
    await until("the packets reach ax", async () => (await ax.packets()) > 10);
    assert.ok((await ax.energy()) < 1e-6, "heard without the key");
    void a1;
  },
  "keys change, passes are renewed": async () => {
    await tell("short");
    const [a1, a2] = await Promise.all([player("a1", { open: true }), player("a2")]);
    await hears(a2, "a2 hears a1");
    await tell("rekey");
    await new Promise((r) => setTimeout(r, 3000)); // past the pass, and past the old key
    await hears(a2, "a2 hears a1 with the next key");
    assert.equal(await a1.page.evaluate(() => v.crypt.local.use.at), 3); // epoch 1, the team's
  },
  "cut off, taken out, over": async () => {
    const [a1, a2, b1] = await Promise.all([player("a1", { open: true }), player("a2"), player("b1")]);
    await hears(a2, "a2 hears a1");
    await tell("drop?player=a1");
    await hears(a2, "a1 is back by itself");
    await tell("out?player=b1");
    await until("b1 is out", async () => (await b1.got("closed")) === "permission_denied");
    await tell("end");
    await until("the match is over", async () => (await a1.got("closed")) === "match_ended" && (await a2.got("closed")) === "match_ended");
  },
  "a match without voice opens nothing": async () => {
    await tell("off");
    const page = await browser.newPage();
    pages.push(page);
    await page.addInitScript(() => {
      window.opened = { connections: [], microphone: 0 };
      const Real = RTCPeerConnection;
      window.RTCPeerConnection = function (...a) { const pc = new Real(...a); opened.connections.push(pc); return pc; };
      const ask = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
      navigator.mediaDevices.getUserMedia = (...a) => (opened.microphone++, ask(...a));
    });
    await page.goto(`http://127.0.0.1:${web}/`);
    await page.waitForFunction(() => window.sdk);
    const code = await page.evaluate(() => window.voice.joinVoice({ api: location.origin, playerId: "a1", open: true,
      assignment: { matchId: "m1", seats: [{ playerId: "a1", joinToken: "a1" }] } }).then(() => "joined", (e) => e.code));
    assert.equal(code, "comms_off");
    assert.deepEqual(await page.evaluate(() => [opened.connections.map((c) => c.connectionState), opened.microphone]), [["closed"], 0]);
    await until("the worker that decrypts voices is gone", async () => page.workers().length === 0);
  },
  "encoded streams on the page": async () => { // a Chromium before RTCRtpScriptTransform
    if (kind !== "chromium") return;
    const [a1, a2] = await Promise.all([player("a1", { open: true, fallback: true }), player("a2")]);
    await hears(a2, "a2 hears a1");
    await a2.talk(true);
    await hears(a1, "a1 hears a2");
  },
};

let failed = 0;
for (const [name, run] of Object.entries(tests)) {
  if (process.env.ONLY && !name.includes(process.env.ONLY)) continue;
  await tell("new");
  const start = Date.now();
  let error;
  try {
    await run();
  } catch (e) {
    error = e;
    failed++;
  }
  console.log(`--- ${error ? "FAIL" : "PASS"}: TestVoiceBrowser/${name.replaceAll(" ", "_")} (${((Date.now() - start) / 1000).toFixed(2)}s)`);
  if (error) console.log(`    ${error.message}`);
  await Promise.all(pages.splice(0).map((p) => p.close()));
}
await browser.close();
server.stdin.end();
process.exitCode = failed ? 1 : 0;
