// The small parts most real-time games need between their rules and the network (arena plan P2.5 T07): the browser's
// side of framework/netcode, whose comments say more. Both give the same answers to framework/netcode/testdata.
// Each works on the game's own types and none sends anything. Times are in milliseconds (performance.now()).

/** How many fixed steps are due, so the game moves by the same amount each step however late a frame comes. */
export class Ticker {
  private next?: number;
  constructor(
    readonly stepMs: number,
    /** How many steps may be due at once; a page that was asleep skips the rest. */
    readonly maxCatchUp = 5,
  ) {}
  due(nowMs: number): { steps: number; skipped: number } {
    if (this.next === undefined) {
      this.next = nowMs + this.stepMs;
      return { steps: 0, skipped: 0 };
    }
    if (nowMs < this.next) return { steps: 0, skipped: 0 };
    const due = Math.floor((nowMs - this.next) / this.stepMs) + 1;
    this.next += due * this.stepMs;
    const steps = Math.min(due, this.maxCatchUp);
    return { steps, skipped: due - steps };
  }
}

/** The server's clock, from pings it answers with its own time; the quickest of the last answers counts. */
export class ClockSync {
  private samples: { rttMs: number; offsetMs: number }[] = [];
  constructor(readonly keep = 10) {}
  add(sentMs: number, receivedMs: number, serverMs: number): void {
    if (receivedMs < sentMs) return;
    this.samples.push({ rttMs: receivedMs - sentMs, offsetMs: serverMs - (sentMs + receivedMs) / 2 });
    if (this.samples.length > this.keep) this.samples.shift();
  }
  /** The round trip, and what to add to this page's clock to have the server's; undefined before any answer. */
  best(): { rttMs: number; offsetMs: number } | undefined {
    if (!this.samples.length) return undefined;
    return this.samples.reduce((a, b) => (b.rttMs < a.rttMs ? b : a));
  }
}

export interface Input<T> {
  seq: number;
  value: T;
}

/** The player's inputs, numbered from 1, and those the server has not acknowledged: apply them again after each state. */
export class Inputs<T> {
  private last = 0;
  private list: Input<T>[] = [];
  add(value: T): Input<T> {
    const input = { seq: ++this.last, value };
    this.list.push(input);
    return input;
  }
  ack(seq: number): void {
    this.list = this.list.filter((i) => i.seq > seq);
  }
  pending(): Input<T>[] {
    return [...this.list];
  }
}

/** The server's side of Inputs, for a server in TypeScript. */
export class Applied {
  last = 0;
  take(seq: number): boolean {
    if (seq <= this.last) return false;
    this.last = seq;
    return true;
  }
}

/** Mixes two states: a at 0, b at 1. */
export type Lerp<T> = (a: T, b: T, at: number) => T;
type Timed<T> = { at: number; v: T };

/** The last states received, to draw the game a little in the past, between two of them. Add them by the server's time. */
export class Snapshots<T> {
  private list: Timed<T>[] = [];
  constructor(readonly keep = 32) {}
  add(atMs: number, v: T): void {
    const i = search(this.list, atMs);
    if (this.list[i]?.at === atMs) {
      this.list[i].v = v;
      return;
    }
    this.list.splice(i, 0, { at: atMs, v });
    if (this.list.length > this.keep) this.list.shift();
  }
  /** The state at a time; the first or last one outside what is held, undefined when nothing is. */
  at(atMs: number, mix: Lerp<T>): T | undefined {
    if (!this.list.length) return undefined;
    return at(this.list, Math.min(Math.max(atMs, this.list[0].at), this.list[this.list.length - 1].at), mix);
  }
}

/** Past states to rewind to; a time it does not hold has none, which bounds how far back a player can reach. */
export class History<T> {
  private list: Timed<T>[] = [];
  constructor(readonly keepMs = 250) {}
  add(atMs: number, v: T): void {
    if (this.list.length && atMs <= this.list[this.list.length - 1].at) return;
    this.list.push({ at: atMs, v });
    this.list = this.list.filter((t) => t.at >= atMs - this.keepMs);
  }
  rewind(atMs: number, mix: Lerp<T>): T | undefined {
    if (!this.list.length || atMs < this.list[0].at || atMs > this.list[this.list.length - 1].at) return undefined;
    return at(this.list, atMs, mix);
  }
}

/** The first index whose time is not before atMs. */
function search<T>(list: Timed<T>[], atMs: number): number {
  const i = list.findIndex((t) => t.at >= atMs);
  return i < 0 ? list.length : i;
}

function at<T>(list: Timed<T>[], atMs: number, mix: Lerp<T>): T {
  const i = search(list, atMs);
  if (list[i].at === atMs) return list[i].v;
  const a = list[i - 1];
  const b = list[i];
  return mix(a.v, b.v, (atMs - a.at) / (b.at - a.at));
}
