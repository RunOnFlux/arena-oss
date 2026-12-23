/**
 * Why there is no connection, in `code`: `expired` (the assignment has ended: queue again), `no_usable_transport` (this
 * page can use none of the server's transports), `no_port` (`onPort`), `connect_failed`, `connection_lost`, or the server's reason for
 * refusing the join.
 */
export class ConnectError extends Error {
    code;
    constructor(code, message) {
        super(message);
        this.code = code;
        this.name = "ConnectError";
    }
}
const defaults = { timeoutMs: 4000, retryMs: 1000, tries: 10 };
/**
 * The assignment with the ways to the match's port of that name, for a match with several: `connect` and `join` then go
 * there. They never go to another port of the match by themselves.
 */
export function onPort(assignment, name) {
    const port = assignment.ports?.find((p) => p.name === name);
    if (!port)
        throw new ConnectError("no_port", `match ${assignment.matchId} has no port named ${name}`);
    return { ...assignment, transports: port.transports ?? [] };
}
/** Connects by the first transport that works: WebTransport, then WebSocket. */
export async function connect(assignment, options = {}) {
    if (assignment.expiresAt && Date.parse(assignment.expiresAt) <= Date.now()) {
        throw new ConnectError("expired", `match ${assignment.matchId} has ended`);
    }
    const WT = options.WebTransport ?? globalThis.WebTransport;
    const WS = options.WebSocket ?? globalThis.WebSocket;
    const timeout = options.timeoutMs ?? defaults.timeoutMs;
    let failure;
    for (const t of assignment.transports ?? []) {
        if (!t.url || (options.only && t.type !== options.only))
            continue;
        try {
            // The browser offers WebTransport only to a secure page, and refuses ws:// from an https:// one.
            if (t.type === "webtransport" && WT)
                return await webTransport(WT, t.url, [t.certSha256, t.nextCertSha256], timeout);
            if (t.type === "ws" && WS && !(globalThis.location?.protocol === "https:" && t.url.startsWith("ws:")))
                return await webSocket(WS, t.url, timeout);
        }
        catch (e) {
            failure = e;
        }
    }
    if (failure)
        throw new ConnectError("connect_failed", `match ${assignment.matchId}: ${failure instanceof Error ? failure.message : failure}`);
    throw new ConnectError("no_usable_transport", `match ${assignment.matchId}: this page can use none of the server's transports`);
}
/**
 * Connects and joins the match with the player's seat, trying again while the server does not have the match yet or
 * can't check the seat. Joining again with the same assignment is how a player comes back after a lost connection.
 */
export async function join(assignment, playerId, options = {}) {
    const seat = assignment.seats?.find((s) => s.playerId === playerId)?.joinToken;
    if (!seat)
        throw new ConnectError("no_seat", `match ${assignment.matchId} has no seat for this player`);
    for (let left = options.tries ?? defaults.tries;; left--) {
        const c = await connect(assignment, options);
        const answer = await new Promise((resolve) => {
            const timer = setTimeout(() => resolve({ type: "refused", reason: "connection_lost" }), options.timeoutMs ?? defaults.timeoutMs);
            const settle = (m) => {
                clearTimeout(timer);
                c.onmessage = c.onclose = null;
                resolve(m);
            };
            c.onclose = () => settle({ type: "refused", reason: "connection_lost" });
            c.onmessage = (text) => {
                const m = JSON.parse(text);
                if (m.type === "joined" || m.type === "refused")
                    settle(m); // a state may overtake the answer
            };
            c.send(JSON.stringify({ type: "join", matchId: assignment.matchId, playerId, seat }));
        });
        if (answer.type === "joined")
            return { connection: c, joined: answer };
        c.close();
        const reason = String(answer.reason ?? "refused");
        if (left <= 1 || !["no_match", "agent_unavailable", "connection_lost"].includes(reason)) {
            throw new ConnectError(reason, `match ${assignment.matchId} refused the join: ${reason}`);
        }
        await new Promise((r) => setTimeout(r, options.retryMs ?? defaults.retryMs));
    }
}
/** The part both transports share: what came before onmessage was set is kept, and onclose is called once. */
class Conn {
    transport;
    write;
    hangUp;
    onclose = null;
    handler = null;
    waiting = [];
    ended = false;
    constructor(transport, write, hangUp) {
        this.transport = transport;
        this.write = write;
        this.hangUp = hangUp;
    }
    get onmessage() {
        return this.handler;
    }
    set onmessage(f) {
        this.handler = f;
        while (this.handler && this.waiting.length)
            this.handler(this.waiting.shift());
    }
    send(m) {
        if (!this.ended)
            this.write(m);
    }
    close() {
        this.ended = true;
        this.hangUp();
    }
    got(m) {
        if (this.handler)
            this.handler(m);
        else
            this.waiting.push(m);
    }
    lost() {
        if (this.ended)
            return;
        this.ended = true;
        this.onclose?.();
    }
}
function within(ms, p) {
    let t;
    return Promise.race([p, new Promise((_, no) => (t = setTimeout(() => no(new Error("timed out")), ms)))]).finally(() => clearTimeout(t));
}
async function webTransport(WT, url, hashes, timeout) {
    const pins = hashes.filter((h) => !!h).map((h) => ({ algorithm: "sha-256", value: Uint8Array.from(h.match(/../g), (b) => parseInt(b, 16)) }));
    const wt = new WT(url, { serverCertificateHashes: pins });
    wt.closed.catch(() => { }); // its failure is reported by ready, or by the reader below
    try {
        await within(timeout, wt.ready);
        // One stream both ways, one message a line.
        const stream = await within(timeout, wt.createBidirectionalStream());
        const writer = stream.writable.getWriter();
        const encoder = new TextEncoder();
        const c = new Conn("webtransport", (m) => void writer.write(encoder.encode(m + "\n")).catch(() => { }), () => wt.close());
        void (async () => {
            const reader = stream.readable.getReader();
            const decoder = new TextDecoder();
            let buffered = "";
            try {
                for (;;) {
                    const { value, done } = await reader.read();
                    if (done)
                        break;
                    buffered += decoder.decode(value, { stream: true });
                    for (let end; (end = buffered.indexOf("\n")) >= 0; buffered = buffered.slice(end + 1))
                        c.got(buffered.slice(0, end));
                }
            }
            catch {
                // the session closed
            }
            c.lost();
        })();
        return c;
    }
    catch (e) {
        try {
            wt.close();
        }
        catch {
            // it never opened
        }
        throw e;
    }
}
async function webSocket(WS, url, timeout) {
    const ws = new WS(url);
    const c = new Conn("ws", (m) => ws.send(m), () => ws.close());
    ws.onmessage = (e) => c.got(String(e.data));
    try {
        await within(timeout, new Promise((ok, no) => {
            ws.onopen = () => ok();
            ws.onerror = ws.onclose = () => no(new Error(`could not connect to ${url}`));
        }));
    }
    catch (e) {
        ws.close();
        throw e;
    }
    ws.onerror = null;
    ws.onclose = () => c.lost();
    return c;
}
