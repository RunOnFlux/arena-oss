// What the browser tests of `arena dev` share: the command with a game of examples/, its events, and players in tabs.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { isAbsolute, join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

/** Plays one match of a game of examples/, or of a folder, with `arena dev` in Chromium (started with args) and prints the test's result; test gets what it needs. */
export async function playMatch(name, game, flags, test, args = [], pageDir = "page") {
  const dir = isAbsolute(game) ? game : fileURLToPath(new URL(`../../../examples/${game}`, import.meta.url));
  const dev = spawn(process.env.ARENA, ["dev", dir, "--page", join(dir, pageDir), "--port", "0", "--json", "--exit-after", "1", "--timeout", "3m", ...flags],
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
  const browser = await chromium.launch({ headless: true, args });
  let error;
  try {
    const { url } = await event("page");
    const context = await browser.newContext(); // one browser, as a studio has: its tabs share what an address stores
    const page = await context.newPage();
    page.on("pageerror", (e) => { error ??= e; });
    await page.goto(url);
    await page.getByText("running", { exact: true }).waitFor({ timeout: 120_000 });
    // addPlayer opens the next player's tab, by its name: p1, p2.
    const addPlayer = async (name) => {
      await page.waitForFunction((name) => document.getElementById("add").href.startsWith(`http://${name}.localhost:`), name);
      const [tab] = await Promise.all([context.waitForEvent("page"), page.getByRole("link", { name: "Add a player" }).click()]);
      tab.on("pageerror", (e) => { error ??= e; });
      return tab;
    };
    await test({ context, page, event, ended, addPlayer });
    if (error) throw error;
  } catch (e) {
    error ??= e; // a page's own error comes first: it is why the test waited in vain
  }
  await browser.close();
  dev.kill("SIGINT");
  await ended;
  console.log(`--- ${error ? "FAIL" : "PASS"}: ${name} (${((Date.now() - start) / 1000).toFixed(2)}s)`);
  if (error) console.log(`    ${error.message}`);
  process.exitCode = error ? 1 : 0;
}
