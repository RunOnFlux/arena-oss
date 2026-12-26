// TestArenaDevBrowser (arena plan P2.5-arena-dev T4): `arena dev` with the coins sample in real Chromium, as a studio uses
// it: open the page, add two players, play until one wins, and see the match's end. `make ui` runs it.
import assert from "node:assert/strict";
import { playMatch } from "./arena.mjs";

await playMatch("TestArenaDevBrowser", "coins", ["--leaderboard", "wins:sum:match_wins"], async ({ page, event, ended, addPlayer }) => {
  const [ann, bob] = [await addPlayer("p1"), await addPlayer("p2")];
  await page.locator('tr[data-state="running"]').waitFor();
  // Two tabs are two players, not one twice.
  assert.equal(new Set((await event("formed")).players).size, 2);

  // The leaderboard of wins is there and still empty, and a player gives the name it shows.
  await ann.getByLabel("Your name").fill("Ann");
  await ann.getByLabel("Your name").blur();
  assert.equal(await ann.locator("#best li").count(), 0);

  // Watching is playing too: a player who does nothing for longer than the server waits for a silent one stays in.
  await ann.waitForTimeout(12_000);
  for (const player of [ann, bob]) assert.equal(await player.locator("#status").textContent(), "Run to the coin");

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
  await ann.getByText("Your wins: 1").waitFor(); // kept as her save
  assert.equal(await ended, 0, "arena dev's exit code");
  const { results, reason } = await event("ended");
  assert.equal(reason, "won");
  assert.deepEqual(results.players.map((p) => p.place).toSorted(), [1, 2]);
});
