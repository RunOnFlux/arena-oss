// Webhooks: the events FluxArena sends to your own backend (docs/webhooks.md). A module of its own,
// "@fluxarena/sdk/webhooks", for a server in JavaScript or TypeScript with Web Crypto: Node 20 or newer, Deno, Bun, a worker.
// It never belongs in a page: it needs your webhook's secret.

/** The request header that carries the signature. */
export const signatureHeader = "X-Arena-Signature";

/** How old a request may be, or how far ahead of your clock, in seconds: an older one may be a copy somebody sends again. */
export const maxAgeSeconds = 300;

/** What FluxArena tells you, whatever it is about. */
export interface WebhookEvent<Data = Record<string, unknown>> {
  /** The same each time the event is sent. An event may come twice: leave out one whose ID you have. */
  id: string;
  /** What happened, such as `match.ended`. New types come: leave out one you do not know. */
  type: string;
  /** The version of `data`. */
  version: number;
  /** When it happened. Events may come in another order; this one orders them. */
  occurredAt: string;
  projectId: string;
  /** The environment, such as `production`; absent for an event of the whole game. */
  env?: string;
  /** True for a sample that *Send test event* sent. */
  test?: boolean;
  data: Data;
}

export interface WebhookPlayer {
  playerId: string;
  partyId: string;
  /** Absent in a match without teams. */
  team?: number;
}

/** The data of `match.started`, `match.ended` and `match.lost`. */
export interface MatchData {
  matchId: string;
  region: string;
  source: "matchmaker" | "lobby" | "api" | "test";
  mode: string;
  map: string;
  maxPlayers: number;
  players: WebhookPlayer[];
  startedAt: string;
  /** Absent in `match.started`, as the next is. */
  endedAt?: string;
  durationSeconds?: number;
  /** Why it ended, in `match.ended`. */
  reason?: string;
  /** Why it was lost, in `match.lost`. */
  cause?: string;
}

/** The data of `match.result`. */
export interface ResultData {
  matchId: string;
  receivedAt: string;
  /** What your game sent. */
  result: Record<string, unknown>;
}

/**
 * Why a request is refused. `signature`: it is not made with your secret: it is not FluxArena's, the secret is another
 * webhook's, or something on the way changed the body. `age`: it is too old, or your clock is wrong. `body`: it is no event.
 */
export type WebhookProblem = "signature" | "age" | "body";

export class WebhookError extends Error {
  constructor(readonly problem: WebhookProblem) {
    super({ signature: "the signature is not made with this secret", age: "the request is too old, or your clock is wrong", body: "the body is no event" }[problem]);
    this.name = "WebhookError";
  }
}

export interface VerifyOptions {
  /** The time to judge the age by, in milliseconds since 1970, for your tests. */
  now?: number;
}

/**
 * Checks a request and answers its event, or rejects with a `WebhookError`. `body` is the body exactly as it came, before
 * anything parsed it. With two secrets a request signed with either passes, as while you change one for the other.
 */
export async function readWebhook<Data = Record<string, unknown>>(signature: string | null | undefined, body: string | Uint8Array, secrets: string | string[], options: VerifyOptions = {}): Promise<WebhookEvent<Data>> {
  await verifyWebhook(signature, body, secrets, options);
  let event: unknown;
  try {
    event = JSON.parse(typeof body === "string" ? body : new TextDecoder().decode(body));
  } catch {
    throw new WebhookError("body");
  }
  const { id, type } = (event ?? {}) as Partial<WebhookEvent>;
  if (typeof id !== "string" || !id || typeof type !== "string" || !type) throw new WebhookError("body");
  return event as WebhookEvent<Data>;
}

/** Checks a body against its signature header, and rejects with a `WebhookError` when FluxArena did not send it, or not lately. */
export async function verifyWebhook(signature: string | null | undefined, body: string | Uint8Array, secrets: string | string[], options: VerifyOptions = {}): Promise<void> {
  let at = "";
  const signatures: Uint8Array<ArrayBuffer>[] = [];
  for (const part of (signature ?? "").split(",")) {
    const cut = part.indexOf("=");
    const name = part.slice(0, cut).trim(), value = part.slice(cut + 1).trim();
    if (name === "t") at = value;
    if (name === "v1" && /^[0-9a-f]{64}$/i.test(value)) signatures.push(Uint8Array.from(value.match(/../g)!, (x) => parseInt(x, 16))); // one for each secret in force
  }
  if (!/^-?\d+$/.test(at)) throw new WebhookError("signature");
  const text = new TextEncoder();
  const start = text.encode(at + "."), rest = typeof body === "string" ? text.encode(body) : body;
  const signed = new Uint8Array(start.length + rest.length);
  signed.set(start);
  signed.set(rest, start.length);
  let ok = false;
  for (const secret of typeof secrets === "string" ? [secrets] : secrets) {
    if (!secret) continue; // a setting that is not there: anybody can sign with nothing
    const key = await crypto.subtle.importKey("raw", text.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["verify"]);
    for (const s of signatures) ok = (await crypto.subtle.verify("HMAC", key, s, signed)) || ok;
  }
  if (!ok) throw new WebhookError("signature");
  if (Math.abs((options.now ?? Date.now()) / 1000 - Number(at)) > maxAgeSeconds) throw new WebhookError("age");
}
