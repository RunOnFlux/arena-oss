// TestPlanesBrowser (arena plan P2.5-game-parts T4): the planes sample in real Chromium. One person starts a match with AI
// planes, another comes late and takes one over, loses the page and gets the same plane back, and a vote ends the match.
// `make ui` runs it.
import assert from "node:assert/strict";
import { playMatch } from "./arena.mjs";

const sky = async (tab) => JSON.parse((await tab.locator("#field").getAttribute("data-state")) ?? "{}");

// until waits for a state that is as wanted.
async function until(tab, what, wanted) {
  for (const end = Date.now() + 60_000; Date.now() < end; await tab.waitForTimeout(30)) {
    const s = await sky(tab);
    if (s.planes && wanted(s)) return s;
  }
  throw new Error(`never: ${what}`);
}

await playMatch("TestPlanesBrowser", "planes", ["--players", "1", "--late-join", "--max-players", "4"], async ({ context, event, ended, addPlayer }) => {
  const ann = await addPlayer("p1");
  await ann.getByText("Your plane is number 1.").waitFor();
  await ann.getByRole("button", { name: "Ready" }).click();
  const first = await until(ann, "five AI planes fly", (s) => s.phase === "fly" && s.planes.filter((p) => p.ai).length === 5);

  // Her own plane goes where she points, and the server lets it.
  const box = await ann.locator("#field").boundingBox();
  await ann.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await until(ann, "her plane flies", (s) => Math.hypot(s.planes[0].x - first.planes[0].x, s.planes[0].y - first.planes[0].y) > 10);

  const before = await until(ann, "plane 2 has a hit", (s) => s.planes[1].score > 0);
  const bob = await addPlayer("p2");
  await bob.getByText("You took over an AI player's plane, number 2.").waitFor();
  const { planes } = await until(bob, "bob flies it", (s) => !s.planes[1].ai);
  assert.equal(planes.filter((p) => p.ai).length, 4);
  assert.ok(planes[1].score >= before.planes[1].score, "the plane lost its score");

  const url = bob.url();
  await bob.close();
  await until(ann, "an AI player flies bob's plane", (s) => s.planes[1].ai);
  const back = await context.newPage();
  await back.goto(url);
  await back.getByText("You are back in your plane, number 2.").waitFor();

  for (const tab of [ann, back]) await tab.getByRole("button", { name: "Stop" }).click({ timeout: 120_000 });
  await ann.getByText(/won the last round$/).waitFor();
  assert.equal(await ended, 0, "arena dev's exit code");
  const { results, reason } = await event("ended");
  assert.equal(reason, "won");
  assert.equal(Object.keys(results.data.scores).length, 6);
});
