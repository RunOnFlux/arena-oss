// TestArenaDevBrowser (arena plan P2.5-arena-dev T4): `arena dev` with the coins sample in real Chromium, as a studio uses
// it: open the page, add two players, play until one wins, and see the match's end. `make ui` runs it.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";
import { chromium } from "playwright-core";

const coins = fileURLToPath(new URL("../../../examples/coins", import.meta.url));
const dev = spawn(process.env.ARENA, ["dev", coins, "--page", join(coins, "page"), "--port", "0", "--json", "--exit-after", "1", "--timeout", "3m"],
  { stdio: ["ignore", "pipe", "inherit"] });
const ended = new Promise((resolve) => dev.on("exit", resolve));
const waiting = new Map();
const seen = new Map();
createInterface({ input: dev.stdout }).on("line", (line) => {
  const e = JSON.parse(line);
  seen.set(e.event, e);
  waiting.get(e.event)?.(e);
});
const event = (kind) => (seen.has(kind) ? seen.get(kind) : new Promise((resolve) => waiting.set(kind, resolve)));

const start = Date.now();
const browser = await chromium.launch({ headless: true });
let error;
try {
  const { url } = await event("page");
  const context = await browser.newContext(); // one browser, as a studio has: its tabs share what an address stores
  const page = await context.newPage();
  page.on("pageerror", (e) => { error ??= e; });
  await page.goto(url);
  await page.getByText("running", { exact: true }).waitFor({ timeout: 120_000 });

  const players = [];
  for (const name of ["p1", "p2"]) {
    await page.waitForFunction((name) => document.getElementById("add").href.startsWith(`http://${name}.localhost:`), name);
    const [tab] = await Promise.all([context.waitForEvent("page"), page.getByRole("link", { name: "Add a player" }).click()]);
    tab.on("pageerror", (e) => { error ??= e; });
    players.push(tab);
  }
  await page.locator('tr[data-state="running"]').waitFor();
  // Two tabs are two players, not one twice.
  assert.equal(new Set((await event("formed")).players).size, 2);

  const [ann, bob] = players;
  const field = ann.locator("#field");
  const box = await field.boundingBox();
  for (const end = Date.now() + 90_000; !(await ann.getByText(/^You (won|lost)$/).isVisible()); ) {
    assert.ok(Date.now() < end, "no one has won");
    const coin = await field.getAttribute("data-coin");
    if (coin) {
      const { x, y } = JSON.parse(coin);
      await field.click({ position: { x: (x / 100) * box.width, y: (y / 100) * box.height }, force: true });
    }
    await ann.waitForTimeout(50);
  }
  await ann.getByText("You won").waitFor();
  await bob.getByText("You lost").waitFor();
  assert.equal(await ended, 0, "arena dev's exit code");
  const { results, reason } = await event("ended");
  assert.equal(reason, "won");
  assert.equal(Object.keys(results.coins).length, 2);
  if (error) throw error;
} catch (e) {
  error = e;
}
await browser.close();
dev.kill("SIGINT");
await ended;
console.log(`--- ${error ? "FAIL" : "PASS"}: TestArenaDevBrowser (${((Date.now() - start) / 1000).toFixed(2)}s)`);
if (error) console.log(`    ${error.message}`);
process.exitCode = error ? 1 : 0;
