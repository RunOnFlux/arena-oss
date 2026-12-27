// TestArenaDevVoice (arena plan P2.4 voice T05): with `arena dev --voice team --text all`, two players of the coins sample talk and
// write to each other in real Chromium, with a made-up microphone. `make ui` runs it.
import assert from "node:assert/strict";
import { playMatch } from "./arena.mjs";

await playMatch("TestArenaDevVoice", "coins", ["--voice", "team", "--text", "all"], async ({ event, ended, addPlayer }) => {
  const [ann, bob] = [await addPlayer("p1"), await addPlayer("p2")];
  await event("formed");
  for (const player of [ann, bob]) await player.getByRole("button", { name: "Hold to talk" }).waitFor();

  await ann.getByLabel("Write to the others").fill("the coin is mine");
  await ann.getByLabel("Write to the others").press("Enter");
  await bob.getByText("Other: the coin is mine").waitFor();
  await ann.getByText("You: the coin is mine").waitFor();

  await ann.bringToFront();
  const box = await ann.getByRole("button", { name: "Hold to talk" }).boundingBox();
  await ann.mouse.move(box.x + 5, box.y + 5);
  await ann.mouse.down();
  await bob.getByText("They are talking").waitFor();
  await ann.mouse.up();
  await bob.waitForFunction(() => document.getElementById("speaking").textContent === "", null, { polling: 100 }); // the tab behind draws no frames

  const field = ann.locator("#field");
  const at = await field.boundingBox();
  for (const end = Date.now() + 90_000; !(await ann.getByText(/^You (won|lost)$/).isVisible()); ) {
    assert.ok(Date.now() < end, "no one has won");
    const coin = await field.getAttribute("data-coin");
    if (coin) await field.click({ position: { x: (JSON.parse(coin).x / 100) * at.width, y: (JSON.parse(coin).y / 100) * at.height }, force: true });
    await ann.waitForTimeout(50);
  }
  assert.equal(await ann.locator("#talk").isVisible(), false);
  assert.equal(await ended, 0, "arena dev's exit code");
}, ["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream", "--autoplay-policy=no-user-gesture-required"]);
