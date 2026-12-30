// TestTemplateBrowser (arena plan P2.10 T26): the game that `arena init web-game` makes, in real Chromium. Two people press
// Play, see each other, one moves, and the match ends when both have left. `make ui` runs it.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { playMatch } from "./arena.mjs";

const at = mkdtempSync(join(tmpdir(), "arena-template-"));
const game = join(at, "duel");
execFileSync(process.env.ARENA, ["init", "web-game", game, "--sdk", fileURLToPath(new URL("../../..", import.meta.url))], { stdio: ["ignore", "ignore", "inherit"] });

await playMatch("TestTemplateBrowser", game, ["--late-join"], async ({ event, ended, addPlayer }) => {
  const tabs = [await addPlayer("p1"), await addPlayer("p2")];
  for (const tab of tabs) {
    assert.equal(await tab.title(), "duel");
    await tab.getByRole("button", { name: "Play" }).click();
  }
  for (const tab of tabs) {
    await tab.getByText("Playing: move with the arrow keys or WASD.").waitFor();
    await tab.locator("#players", { hasText: "2" }).waitFor();
  }
  const field = () => tabs[1].evaluate(() => document.getElementById("field").toDataURL());
  const before = await field();
  await tabs[0].bringToFront();
  await tabs[0].keyboard.down("ArrowRight");
  await tabs[0].waitForTimeout(500);
  await tabs[0].keyboard.up("ArrowRight");
  await tabs[1].bringToFront();
  await tabs[1].waitForTimeout(200);
  assert.notEqual(await field(), before, "the other player's dot did not move");
  for (const tab of tabs) await tab.close();
  assert.equal(await ended, 0, "arena dev's exit code");
  assert.equal((await event("ended")).reason, "completed");
}, [], "web");
rmSync(at, { recursive: true, force: true });
