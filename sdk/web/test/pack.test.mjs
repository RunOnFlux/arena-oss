// The package as a studio installs it (arena plan P2.5 D13): packed, installed into an empty project, imported by Node and
// compiled by TypeScript in the two ways projects resolve modules, with nothing from this folder.
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("..", import.meta.url));
const run = (cwd, cmd, ...args) => execFileSync(cmd, args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });

test("the packed SDK installs and works in an empty project", () => {
  const dir = mkdtempSync(join(tmpdir(), "sdk-"));
  try {
    const [packed] = JSON.parse(run(root, "npm", "pack", "--json", "--ignore-scripts", "--pack-destination", dir));
    const files = packed.files.map((f) => f.path);
    for (const f of ["LICENSE", "README.md", "package.json", "dist/src/index.js", "dist/src/index.d.ts", "dist/src/chat.js", "dist/src/lobbies.js", "dist/src/voice.js", "dist/src/webhooks.js"]) {
      assert.ok(files.includes(f), `${f} is not in the package`);
    }
    assert.deepEqual(files.filter((f) => !/^(LICENSE|README\.md|package\.json|dist\/src\/[a-z]+(\.d\.ts|\.js))$/.test(f)), []);
    writeFileSync(join(dir, "package.json"), '{"private":true,"type":"module"}');
    run(dir, "npm", "install", "--offline", "--no-audit", "--no-fund", join(dir, packed.filename));
    writeFileSync(join(dir, "use.ts"), `import { Auth, Keys, LiveConfig, Matchmaking, join } from "@fluxarena/sdk";
import { Chat } from "@fluxarena/sdk/chat";
import { Lobbies, type Lobby } from "@fluxarena/sdk/lobbies";
import { joinVoice } from "@fluxarena/sdk/voice";
import { readWebhook, type WebhookEvent } from "@fluxarena/sdk/webhooks";
const all: unknown[] = [Auth, Keys, LiveConfig, Matchmaking, join, Chat, Lobbies, joinVoice, readWebhook];
if (all.some((x) => typeof x !== "function")) throw new Error("something is missing");
export type L = Lobby | WebhookEvent;
`);
    for (const [module, resolution] of [["esnext", "bundler"], ["nodenext", "nodenext"]]) {
      run(dir, "node", join(root, "node_modules/typescript/bin/tsc"), "--strict", "--target", "es2022", "--lib", "es2022,dom", "--module", module, "--moduleResolution", resolution, "use.ts");
    }
    run(dir, "node", "use.js");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the package has the release's version", () => {
  const version = JSON.parse(readFileSync(join(root, "package.json"), "utf8")).version;
  const [, newest] = readFileSync(join(root, "../../CHANGELOG.md"), "utf8").match(/^## v(\d+\.\d+\.\d+)/m);
  assert.equal(version, newest);
});
