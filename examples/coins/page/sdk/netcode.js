// The small parts most real-time games need between their rules and the network (arena plan P2.5 T07): the browser's
// side of framework/netcode, whose comments say more. Both give the same answers to framework/netcode/testdata.
// Each works on the game's own types and none sends anything. Times are in milliseconds (performance.now()).
/** How many fixed steps are due, so the game moves by the same amount each step however late a frame comes. */
export class Ticker {
    stepMs;
    maxCatchUp;
    next;
    constructor(stepMs, 
    /** How many steps may be due at once; a page that was asleep skips the rest. */
    maxCatchUp = 5) {
        this.stepMs = stepMs;
        this.maxCatchUp = maxCatchUp;
    }
    due(nowMs) {
        if (this.next === undefined) {
            this.next = nowMs + this.stepMs;
            return { steps: 0, skipped: 0 };
        }
        if (nowMs < this.next)
            return { steps: 0, skipped: 0 };
        const due = Math.floor((nowMs - this.next) / this.stepMs) + 1;
        this.next += due * this.stepMs;
        const steps = Math.min(due, this.maxCatchUp);
        return { steps, skipped: due - steps };
    }
}
/** The server's clock, from pings it answers with its own time; the quickest of the last answers counts. */
export class ClockSync {
    keep;
    samples = [];
    constructor(keep = 10) {
        this.keep = keep;
    }
    add(sentMs, receivedMs, serverMs) {
        if (receivedMs < sentMs)
            return;
        this.samples.push({ rttMs: receivedMs - sentMs, offsetMs: serverMs - (sentMs + receivedMs) / 2 });
        if (this.samples.length > this.keep)
            this.samples.shift();
    }
    /** The round trip, and what to add to this page's clock to have the server's; undefined before any answer. */
    best() {
        if (!this.samples.length)
            return undefined;
        return this.samples.reduce((a, b) => (b.rttMs < a.rttMs ? b : a));
    }
}
/** The player's inputs, numbered from 1, and those the server has not acknowledged: apply them again after each state. */
export class Inputs {
    last = 0;
    list = [];
    add(value) {
        const input = { seq: ++this.last, value };
        this.list.push(input);
        return input;
    }
    ack(seq) {
        this.list = this.list.filter((i) => i.seq > seq);
    }
    pending() {
        return [...this.list];
    }
}
/** The server's side of Inputs, for a server in TypeScript. */
export class Applied {
    last = 0;
    take(seq) {
        if (seq <= this.last)
            return false;
        this.last = seq;
        return true;
    }
}
/** The last states received, to draw the game a little in the past, between two of them. Add them by the server's time. */
export class Snapshots {
    keep;
    list = [];
    constructor(keep = 32) {
        this.keep = keep;
    }
    add(atMs, v) {
        const i = search(this.list, atMs);
        if (this.list[i]?.at === atMs) {
            this.list[i].v = v;
            return;
        }
        this.list.splice(i, 0, { at: atMs, v });
        if (this.list.length > this.keep)
            this.list.shift();
    }
    /** The state at a time; the first or last one outside what is held, undefined when nothing is. */
    at(atMs, mix) {
        if (!this.list.length)
            return undefined;
        return at(this.list, Math.min(Math.max(atMs, this.list[0].at), this.list[this.list.length - 1].at), mix);
    }
}
/** Past states to rewind to; a time it does not hold has none, which bounds how far back a player can reach. */
export class History {
    keepMs;
    list = [];
    constructor(keepMs = 250) {
        this.keepMs = keepMs;
    }
    add(atMs, v) {
        if (this.list.length && atMs <= this.list[this.list.length - 1].at)
            return;
        this.list.push({ at: atMs, v });
        this.list = this.list.filter((t) => t.at >= atMs - this.keepMs);
    }
    rewind(atMs, mix) {
        if (!this.list.length || atMs < this.list[0].at || atMs > this.list[this.list.length - 1].at)
            return undefined;
        return at(this.list, atMs, mix);
    }
}
/** The first index whose time is not before atMs. */
function search(list, atMs) {
    const i = list.findIndex((t) => t.at >= atMs);
    return i < 0 ? list.length : i;
}
function at(list, atMs, mix) {
    const i = search(list, atMs);
    if (list[i].at === atMs)
        return list[i].v;
    const a = list[i - 1];
    const b = list[i];
    return mix(a.v, b.v, (atMs - a.at) / (b.at - a.at));
}
