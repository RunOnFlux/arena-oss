// Connecting to the match's server (arena plan P2.5 T05; docs/transports.md): the best transport of the assignment this
// page may use, the slot's certificate pinned by its hash, and one text message at a time each way, whatever carries
// it. join adds the join message of the web game's protocol (examples/web-game/wire): a game with its own protocol uses
// connect and says what it likes.
import type { Assignment } from "./matchmaking.js";

/**
 * Why there is no connection, in `code`: `expired` (the assignment has ended: queue again), `no_usable_transport` (this
 * page can use none of the server's transports), `no_port` (`onPort`), `connect_failed`, `connection_lost`, or the server's reason for
 * refusing the join.
 */
export class ConnectError extends Error {
  constructor(
    readonly code: string,
    message: string,
  ) {
    super(message);
    this.name = "ConnectError";
  }
}

/** One connection. Set onmessage before the next await: messages that came earlier are kept until it is set. */
export interface Connection {
  readonly transport: "webtransport" | "ws";
  send(message: string): void;
  close(): void;
  onmessage: ((message: string) => void) | null;
  /** Called once, when the server or the network ends the connection; not after close(). */
  onclose: (() => void) | null;
}

export interface ConnectOptions {
  /** How long one transport may take to connect; 4 s by default. */
  timeoutMs?: number;
  /** Try only this transport. */
  only?: "webtransport" | "ws";
  /** Stand-ins for the browser's own, for tests. */
  WebTransport?: typeof WebTransport;
  WebSocket?: typeof WebSocket;
}

export interface JoinOptions extends ConnectOptions {
  /** How often, and how many times, to try again while the server does not have the match yet; 1 s, 10 times. */
  retryMs?: number;
  tries?: number;
}

export interface JoinedMatch {
  connection: Connection;
  /** The server's `joined` message. */
  joined: Record<string, unknown>;
}

const defaults = { timeoutMs: 4000, retryMs: 1000, tries: 10 };

/**
 * The assignment with the ways to the match's port of that name, for a match with several: `connect` and `join` then go
 * there. They never go to another port of the match by themselves.
 */
export function onPort(assignment: Assignment, name: string): Assignment {
  const port = assignment.ports?.find((p) => p.name === name);
  if (!port) throw new ConnectError("no_port", `match ${assignment.matchId} has no port named ${name}`);
  return { ...assignment, transports: port.transports ?? [] };
}

/** Connects by the first transport that works: WebTransport, then WebSocket. */
export async function connect(assignment: Assignment, options: ConnectOptions = {}): Promise<Connection> {
  if (assignment.expiresAt && Date.parse(assignment.expiresAt) <= Date.now()) {
    throw new ConnectError("expired", `match ${assignment.matchId} has ended`);
  }
  const WT = options.WebTransport ?? globalThis.WebTransport;
  const WS = options.WebSocket ?? globalThis.WebSocket;
  const timeout = options.timeoutMs ?? defaults.timeoutMs;
  let failure: unknown;
  for (const t of assignment.transports ?? []) {
    if (!t.url || (options.only && t.type !== options.only)) continue;
    try {
      // The browser offers WebTransport only to a secure page, and refuses ws:// from an https:// one.
      if (t.type === "webtransport" && WT) return await webTransport(WT, t.url, [t.certSha256, t.nextCertSha256], timeout);
      if (t.type === "ws" && WS && !(globalThis.location?.protocol === "https:" && t.url.startsWith("ws:"))) return await webSocket(WS, t.url, timeout);
    } catch (e) {
      failure = e;
    }
  }
  if (failure) throw new ConnectError("connect_failed", `match ${assignment.matchId}: ${failure instanceof Error ? failure.message : failure}`);
  throw new ConnectError("no_usable_transport", `match ${assignment.matchId}: this page can use none of the server's transports`);
}

/**
 * Connects and joins the match with the player's seat, trying again while the server does not have the match yet or
 * can't check the seat. Joining again with the same assignment is how a player comes back after a lost connection.
 */
export async function join(assignment: Assignment, playerId: string, options: JoinOptions = {}): Promise<JoinedMatch> {
  const seat = assignment.seats?.find((s) => s.playerId === playerId)?.joinToken;
  if (!seat) throw new ConnectError("no_seat", `match ${assignment.matchId} has no seat for this player`);
  for (let left = options.tries ?? defaults.tries; ; left--) {
    const c = await connect(assignment, options);
    const answer = await new Promise<Record<string, unknown>>((resolve) => {
      const timer = setTimeout(() => resolve({ type: "refused", reason: "connection_lost" }), options.timeoutMs ?? defaults.timeoutMs);
      const settle = (m: Record<string, unknown>) => {
        clearTimeout(timer);
        c.onmessage = c.onclose = null;
        resolve(m);
      };
      c.onclose = () => settle({ type: "refused", reason: "connection_lost" });
      c.onmessage = (text) => {
        const m = JSON.parse(text) as Record<string, unknown>;
        if (m.type === "joined" || m.type === "refused") settle(m); // a state may overtake the answer
      };
      c.send(JSON.stringify({ type: "join", matchId: assignment.matchId, playerId, seat }));
    });
    if (answer.type === "joined") return { connection: c, joined: answer };
    c.close();
    const reason = String(answer.reason ?? "refused");
    if (left <= 1 || !["no_match", "agent_unavailable", "connection_lost"].includes(reason)) {
      throw new ConnectError(reason, `match ${assignment.matchId} refused the join: ${reason}`);
    }
    await new Promise((r) => setTimeout(r, options.retryMs ?? defaults.retryMs));
  }
}

/** The part both transports share: what came before onmessage was set is kept, and onclose is called once. */
class Conn implements Connection {
  onclose: (() => void) | null = null;
  private handler: ((m: string) => void) | null = null;
  private waiting: string[] = [];
  private ended = false;

  constructor(
    readonly transport: "webtransport" | "ws",
    private readonly write: (m: string) => void,
    private readonly hangUp: () => void,
  ) {}

  get onmessage() {
    return this.handler;
  }
  set onmessage(f) {
    this.handler = f;
    while (this.handler && this.waiting.length) this.handler(this.waiting.shift()!);
  }
  send(m: string) {
    if (!this.ended) this.write(m);
  }
  close() {
    this.ended = true;
    this.hangUp();
  }
  got(m: string) {
    if (this.handler) this.handler(m);
    else this.waiting.push(m);
  }
  lost() {
    if (this.ended) return;
    this.ended = true;
    this.onclose?.();
  }
}

function within<T>(ms: number, p: Promise<T>): Promise<T> {
  let t: ReturnType<typeof setTimeout>;
  return Promise.race([p, new Promise<never>((_, no) => (t = setTimeout(() => no(new Error("timed out")), ms)))]).finally(() => clearTimeout(t));
}

async function webTransport(WT: typeof WebTransport, url: string, hashes: (string | undefined)[], timeout: number): Promise<Connection> {
  const pins = hashes.filter((h): h is string => !!h).map((h) => ({ algorithm: "sha-256", value: Uint8Array.from(h.match(/../g)!, (b) => parseInt(b, 16)) }));
  const wt = new WT(url, { serverCertificateHashes: pins });
  wt.closed.catch(() => {}); // its failure is reported by ready, or by the reader below
  try {
    await within(timeout, wt.ready);
    // One stream both ways, one message a line.
    const stream = await within(timeout, wt.createBidirectionalStream());
    const writer = stream.writable.getWriter();
    const encoder = new TextEncoder();
    const c = new Conn("webtransport", (m) => void writer.write(encoder.encode(m + "\n")).catch(() => {}), () => wt.close());
    void (async () => {
      const reader = stream.readable.getReader();
      const decoder = new TextDecoder();
      let buffered = "";
      try {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          buffered += decoder.decode(value, { stream: true });
          for (let end; (end = buffered.indexOf("\n")) >= 0; buffered = buffered.slice(end + 1)) c.got(buffered.slice(0, end));
        }
      } catch {
        // the session closed
      }
      c.lost();
    })();
    return c;
  } catch (e) {
    try {
      wt.close();
    } catch {
      // it never opened
    }
    throw e;
  }
}

async function webSocket(WS: typeof WebSocket, url: string, timeout: number): Promise<Connection> {
  const ws = new WS(url);
  const c = new Conn("ws", (m) => ws.send(m), () => ws.close());
  ws.onmessage = (e) => c.got(String(e.data));
  try {
    await within(timeout, new Promise<void>((ok, no) => {
      ws.onopen = () => ok();
      ws.onerror = ws.onclose = () => no(new Error(`could not connect to ${url}`));
    }));
  } catch (e) {
    ws.close();
    throw e;
  }
  ws.onerror = null;
  ws.onclose = () => c.lost();
  return c;
}
