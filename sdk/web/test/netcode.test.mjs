// The netcode helpers give the answers of framework/netcode, from the same cases (arena plan P2.5 T07).
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { Ticker, ClockSync, Inputs, Applied, Snapshots, History } from "../dist/src/index.js";

const v = JSON.parse(readFileSync(new URL("../../../framework/netcode/testdata/vectors.json", import.meta.url)));
const mix = (a, b, at) => a + (b - a) * at;

test("Ticker", () => {
  for (const c of v.ticker) {
    const t = new Ticker(c.stepMs, c.maxCatchUp);
    for (const [now, steps, skipped] of c.calls) assert.deepEqual(t.due(now), { steps, skipped }, `${c.name} at ${now}`);
  }
});
test("ClockSync", () => {
  assert.equal(new ClockSync().best(), undefined);
  for (const c of v.clock) {
    const s = new ClockSync(c.keep);
    for (const a of c.answers) s.add(...a);
    assert.deepEqual(s.best(), { rttMs: c.rttMs, offsetMs: c.offsetMs }, c.name);
  }
});
test("Inputs and Applied", () => {
  const i = new Inputs();
  for (let n = 0; n < v.inputs.add; n++) i.add("x");
  for (const [seq, want] of v.inputs.acks) {
    i.ack(seq);
    assert.deepEqual(i.pending().map((p) => p.seq), want);
  }
  const a = new Applied();
  for (const [seq, want] of v.applied.take) assert.equal(a.take(seq), want);
  assert.equal(a.last, v.applied.last);
});
test("Snapshots", () => {
  const s = new Snapshots(v.snapshots.keep);
  assert.equal(s.at(0, mix), undefined);
  for (const a of v.snapshots.add) s.add(...a);
  for (const [at, want] of v.snapshots.at) assert.equal(s.at(at, mix), want);
});
test("History", () => {
  const h = new History(v.history.keepMs);
  for (const a of v.history.add) h.add(...a);
  for (const [at, want] of v.history.rewind) assert.equal(h.rewind(at, mix), want ?? undefined);
});
