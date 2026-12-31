// The docs site in real Chromium (arena plan P2.10 T28), as `make docs` built it in bin/docs: `make ui-a11y`. Each page loads
// without an error, asks no other host, is no wider than a phone and passes axe in light and dark; search, copying, the choice
// of a theme and of a system work from the keyboard; and everything can be read without JavaScript.
//
//   AXE=<axe.min.js>   axe-core, which this repository does not carry: without it that part is SKIPPED, and says so
//   SHOTS=<folder>     also takes the pictures a person looks at
import assert from "node:assert/strict";
import { existsSync, mkdirSync, readFileSync, readdirSync, statSync } from "node:fs";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { extname, join } from "node:path";
import { gzipSync } from "node:zlib";

const { chromium } = createRequire(new URL("../../../sdk/web/", import.meta.url))("playwright-core");
const dir = new URL("../../../bin/docs", import.meta.url).pathname;
const kinds = { ".html": "text/html", ".css": "text/css", ".js": "text/javascript", ".json": "application/json", ".svg": "image/svg+xml", ".woff2": "font/woff2", ".md": "text/markdown", ".txt": "text/plain" };
const server = createServer((req, res) => {
  let file = join(dir, decodeURIComponent(new URL(req.url, "http://x").pathname));
  if (existsSync(file) && statSync(file).isDirectory()) file = join(file, "index.html");
  const there = file.startsWith(dir) && existsSync(file);
  if (!there) file = join(dir, "404.html");
  res.writeHead(there ? 200 : 404, { "content-type": (kinds[extname(file)] ?? "application/octet-stream") + "; charset=utf-8" });
  res.end(readFileSync(file));
});
await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
const base = `http://127.0.0.1:${server.address().port}/`;
const pages = readdirSync(dir).filter((f) => f.endsWith(".html"));
const axe = process.env.AXE ? readFileSync(process.env.AXE, "utf8") : "";

const browser = await chromium.launch();
let failed = 0;
async function test(name, options, run) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, ...options });
  const page = await context.newPage();
  const wrong = [];
  page.on("console", (m) => { if (m.type() === "error" && !m.text().includes("404")) wrong.push(m.text()); });
  page.on("pageerror", (e) => wrong.push(String(e)));
  page.on("request", (r) => { if (!r.url().startsWith(base) && !r.url().startsWith("data:")) wrong.push("another host was asked: " + r.url()); });
  try {
    await run(page, context);
    assert.deepEqual(wrong, []);
    console.log(`ok    ${name}`);
  } catch (e) {
    failed++;
    console.log(`FAIL  ${name}: ${e.message}`);
  }
  await context.close();
}
const open = (page, name) => page.goto(base + name, { waitUntil: "load" });
const active = (page) => page.evaluate(() => document.activeElement?.id ?? "");

for (const colorScheme of ["light", "dark"]) {
  await test(`every page, ${colorScheme}: axe`, { colorScheme }, async (page) => {
    if (!axe) return console.log("      SKIPPED: AXE is not set, so axe did not run");
    const bad = [];
    for (const name of pages) {
      await open(page, name);
      await page.evaluate(axe);
      const { violations } = await page.evaluate(() => axe.run(document, { resultTypes: ["violations"] }));
      for (const v of violations) bad.push(`${name}: ${v.id}: ${v.nodes.slice(0, 3).map((n) => n.target.join(" ")).join(", ")}`);
    }
    await open(page, "errors.html");
    await page.keyboard.press("/");
    await page.keyboard.type("no_ready_server");
    await page.locator("#search-found a").first().waitFor();
    await page.evaluate(axe);
    for (const v of (await page.evaluate(() => axe.run("#search"))).violations) bad.push(`the search: ${v.id}: ${v.nodes[0].target}`);
    assert.deepEqual(bad, []);
  });
}
await test("no page is wider than its screen", { viewport: { width: 390, height: 844 } }, async (page) => {
  const bad = [];
  for (const width of [390, 700, 1024, 1600]) {
    await page.setViewportSize({ width, height: 844 });
    for (const name of pages) {
      await open(page, name);
      const over = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
      if (over > 0) bad.push(`${name} at ${width}: ${over} px too wide`);
    }
  }
  assert.deepEqual(bad, []);
});
await test("search from the keyboard", {}, async (page) => {
  await open(page, "index.html");
  await page.keyboard.press("/");
  assert.equal(await active(page), "search-text");
  await page.keyboard.type("spend cap");
  await page.locator("#search-found a").nth(1).waitFor();
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("ArrowUp");
  await page.keyboard.press("Escape");
  assert.equal(await page.locator("#search").evaluate((d) => d.open), false);
  await page.keyboard.press("Control+k");
  await page.keyboard.type("spend_cap_reached");
  await page.locator("#search-found a[aria-selected=true]", { hasText: "spend_cap_reached" }).waitFor();
  await page.keyboard.press("Enter");
  await page.waitForURL("**/errors.html#code-spend_cap_reached");
  assert.equal(await page.locator("tr:target").count(), 1);
  await page.keyboard.press("/");
  await page.keyboard.type("zxqv");
  await page.locator("#search-says", { hasText: "Nothing here has" }).waitFor();
});
await test("the search takes less than 50 ms a key", {}, async (page) => {
  await open(page, "index.html");
  const ms = await page.evaluate(async () => {
    const { open, search } = await import("./assets/search.js");
    const index = open(await (await fetch("search.json")).json());
    const from = performance.now();
    for (let i = 0; i < 20; i++) search(index, "a server of the match");
    return (performance.now() - from) / 20;
  });
  console.log(`      ${ms.toFixed(1)} ms`);
  assert.ok(ms < 50, `${ms} ms`);
});
await test("copying a sample and a page", { permissions: ["clipboard-read", "clipboard-write"] }, async (page) => {
  await open(page, "arena-dev.html");
  const clip = () => page.evaluate(() => navigator.clipboard.readText());
  await page.locator(".code button").first().click();
  await page.locator(".code button", { hasText: "Copied" }).waitFor();
  assert.equal(await clip(), "arena dev . --page page");
  await page.locator("#copy-page").click();
  await page.locator("#copy-page", { hasText: "Copied" }).waitFor();
  assert.equal(await clip(), readFileSync(join(dir, "arena-dev.md"), "utf8"));
});
await test("light and dark: the system's, then the reader's", { colorScheme: "dark" }, async (page) => {
  const colour = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  await open(page, "deploy.html");
  const dark = await colour();
  await page.locator("#theme").press("Enter");
  assert.notEqual(await colour(), dark);
  await open(page, "errors.html");
  assert.notEqual(await colour(), dark, "the next page forgot it");
  await page.locator("#theme").press("Enter");
  assert.equal(await colour(), dark);
  assert.equal(await page.evaluate(() => localStorage.getItem("theme")), null, "the system's again, so nothing is kept");
});
await test("a sample for the reader's system", {}, async (page) => {
  await open(page, "ai-agents.html");
  const windows = page.locator('[data-system="windows"]').first();
  assert.equal(await windows.isVisible(), false);
  await page.locator(".pick button", { hasText: "Windows" }).first().click();
  assert.equal(await windows.isVisible(), true);
  await open(page, "index.html");
  assert.equal(await page.locator('[data-system="windows"]').first().isVisible(), true, "the next page forgot it");
});
await test("the heading being read is marked", {}, async (page) => {
  await open(page, "web-sdk.html#leaderboards");
  await page.locator('.contents a[aria-current][href="#leaderboards"]').waitFor();
});
await test("the pages on a phone", { viewport: { width: 390, height: 844 } }, async (page) => {
  await open(page, "deploy.html");
  assert.equal(await page.locator("#nav").isVisible(), false);
  await page.locator(".menu").press("Enter");
  assert.equal(await page.locator("#nav").isVisible(), true);
  await page.keyboard.press("Escape");
  assert.equal(await page.locator("#nav").isVisible(), false);
  await page.locator(".menu").click();
  await page.locator("#nav a", { hasText: "Webhooks" }).click();
  await page.waitForURL("**/webhooks.html");
});
await test("without JavaScript", { javaScriptEnabled: false }, async (page) => {
  for (const name of pages) {
    await open(page, name);
    assert.ok(await page.locator("#nav a").first().isVisible(), name + ": no navigation");
    assert.equal(await page.locator("#find, #theme, #copy-page").filter({ visible: true }).count(), 0, name + ": a button that does nothing");
  }
  await open(page, "ai-agents.html");
  assert.equal(await page.locator("[data-system]").filter({ visible: false }).count(), 0, "a sample is hidden");
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator(".menu").click();
  assert.ok(await page.locator("#nav").isVisible(), "no navigation on a phone");
});
await test("a wrong address", {}, async (page) => {
  const answer = await page.goto(base + "no/such/page");
  assert.equal(answer.status(), 404);
  assert.match(await page.locator("h1").textContent(), /no page here/);
  assert.notEqual(await page.evaluate(() => getComputedStyle(document.body).marginTop), "8px", "the page has no style");
  await page.keyboard.press("/");
  await page.keyboard.type("webhooks");
  await page.locator("#search-found a").first().waitFor();
  await page.keyboard.press("Enter");
  await page.waitForURL("**/webhooks.html");
});

const size = (name) => gzipSync(readFileSync(join(dir, name)), { level: 9 }).length;
const kb = (n) => (n / 1024).toFixed(0) + " kB";
const shared = ["assets/site.css", "assets/theme.js", "assets/site.js", "assets/favicon.svg"].reduce((n, f) => n + size(f), 0);
const fonts = readdirSync(join(dir, "assets/fonts")).filter((f) => f.endsWith(".woff2")).reduce((n, f) => n + statSync(join(dir, "assets/fonts", f)).size, 0);
console.log(`weight, compressed: style and scripts ${kb(shared)}, fonts ${kb(fonts)} at most, search ${kb(size("search.json") + size("assets/search.js"))} when it is opened;`,
  pages.map((p) => `${p} ${kb(size(p))}`).join(", "));

if (process.env.SHOTS) {
  mkdirSync(process.env.SHOTS, { recursive: true });
  for (const colorScheme of ["light", "dark"]) {
    for (const width of [390, 1024, 1600]) {
      const page = await browser.newPage({ colorScheme, viewport: { width, height: width === 390 ? 844 : width === 1024 ? 768 : 1000 } });
      const shot = (name, fullPage = false) => page.screenshot({ path: join(process.env.SHOTS, `${name}-${width}-${colorScheme}.png`), fullPage });
      await open(page, "index.html");
      await shot("home");
      await shot("home-whole", true);
      await open(page, "web-sdk.html#leaderboards");
      await shot("guide-web-sdk");
      await open(page, "framework.html");
      await shot("guide-framework");
      await open(page, "contract-agent-api.html#post-v1hello");
      await shot("reference-contract");
      await open(page, "errors.html#code-spend_cap_reached");
      await shot("reference-errors");
      await open(page, "cli.html#arena-dev");
      await shot("reference-cli");
      await open(page, "index.html");
      await page.locator("#find").click();
      await page.keyboard.type("leaderboard");
      await page.locator("#search-found a").nth(3).waitFor();
      await shot("search");
      await page.goto(base + "no/such/page");
      await shot("404");
      if (width === 390) {
        await open(page, "deploy.html");
        await page.locator(".menu").click();
        await page.waitForTimeout(200);
        await shot("menu");
      }
      await page.close();
    }
  }
}
await browser.close();
server.close();
if (failed) process.exit(1);
