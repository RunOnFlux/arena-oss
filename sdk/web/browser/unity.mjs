// TestUnityBesideBrowser (arena plan P2.5-unity U2): the Unity SDK's client, in C# and outside Unity, plays a race of coins on
// `arena dev` beside a player in real Chromium: one comes by tcp-tls, the other by the browser's transports. `make ui` runs it.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { playMatch } from "./arena.mjs";

const transports = ["webtransport:/play", "ws:/play", "tcp-tls"].flatMap((t) => ["--transport", t]);

await playMatch("TestUnityBesideBrowser", "coins", transports, async ({ page, event, ended, addPlayer }) => {
  const ann = await addPlayer("p1");
  const unity = promisify(execFile)("dotnet", [process.env.UNITY_PLAY, new URL("/arena.json", page.url()).href]);
  await ann.getByText("Run to the coin").waitFor({ timeout: 60_000 });
  const { players } = await event("formed");
  assert.equal(new Set(players).size, 2);

  // Ann stands still, so the other runs to every coin, and she sees it.
  const { player, winner, status } = JSON.parse((await unity).stdout);
  assert.equal(status, "You won");
  assert.equal(winner, player);
  assert.ok(players.includes(player));
  await ann.getByText("You lost").waitFor();
  assert.equal(await ended, 0, "arena dev's exit code");
  assert.equal((await event("ended")).reason, "won");
});
