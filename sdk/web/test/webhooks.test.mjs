// The check of a webhook's signature, over the signed requests that the Go SDK's test reads too (sdk/testdata/webhooks.json).
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { readWebhook, WebhookError } from "../dist/src/webhooks.js";

const { cases } = JSON.parse(readFileSync(new URL("../../testdata/webhooks.json", import.meta.url), "utf8"));

test("there are samples", () => assert.ok(cases.length > 0));

for (const c of cases) {
  for (const [how, body] of [["text", c.body], ["bytes", new TextEncoder().encode(c.body)]]) {
    test(`${c.name}, as ${how}`, async () => {
      const read = readWebhook(c.signature, body, c.secrets, { now: c.now * 1000 });
      if (c.problem) {
        await assert.rejects(read, (e) => e instanceof WebhookError && e.problem === c.problem && c.secrets.every((s) => !s || !e.message.includes(s)));
      } else {
        const event = await read;
        assert.equal(event.id, c.id);
      }
    });
  }
}

test("one secret as text, and no header at all", async () => {
  const c = cases[0];
  assert.equal((await readWebhook(c.signature, c.body, c.secrets[0], { now: c.now * 1000 })).data.durationSeconds, 462);
  await assert.rejects(readWebhook(null, c.body, c.secrets[0]), (e) => e.problem === "signature");
});
