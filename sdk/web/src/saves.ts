// A player's saves (arena plan P2.4 T35; docs/web-sdk.md › Saves): named slots of bytes the platform keeps for the player.
// Each save has a version, and a write says which one it replaces, so a second device never overwrites the first unseen:
// it gets `version_conflict`, reads, and the game decides what to keep.
import { ArenaError } from "./matchmaking.js";

/** A save without its content. */
export interface SaveInfo {
  slot: string;
  /** Goes up by one with every write, and never starts again, also after a deletion. */
  version: number;
  size: number;
  updatedAt: string;
}

export interface Save extends SaveInfo {
  data: Uint8Array;
  /** The content as text. */
  text(): string;
}

/**
 * Which save a write or a deletion replaces: the one of the version you read (0 for a write to a slot that holds none),
 * or whatever is there, another device's progress included.
 */
export type Replaces = { expectedVersion: number } | { overwrite: true };

export interface SavesConfig {
  /** The FluxArena API's URL. */
  api: string;
  /** The player, as `Auth.signIn()` answers it. */
  playerId: string;
  /** The player's access token, or a function that returns the current one: `() => auth.token()`. */
  token: string | (() => string | Promise<string>);
  fetch?: typeof fetch;
}

interface Wire {
  slot: string;
  version: number;
  size?: number;
  updatedAt: string;
  blob?: string;
}

export class Saves {
  private readonly cfg: SavesConfig;

  constructor(cfg: SavesConfig) {
    this.cfg = cfg;
  }

  /** The player's saves by slot, without their content. */
  async list(): Promise<SaveInfo[]> {
    return ((await this.call<{ saves?: Wire[] }>("GET", "")).saves ?? []).map(info);
  }

  /** The save in a slot, or undefined when it holds none. */
  async get(slot: string): Promise<Save | undefined> {
    try {
      const { save } = await this.call<{ save: Wire }>("GET", path(slot));
      const data = fromBase64(save.blob ?? "");
      return { ...info(save), data, text: () => new TextDecoder().decode(data) };
    } catch (e) {
      if (e instanceof ArenaError && e.status === 404) return undefined;
      throw e;
    }
  }

  /**
   * Writes a slot and answers the save's new version. Throws ArenaError `version_conflict` when the save is not the one
   * named (get it, and decide which progress to keep), or a limit's code, such as `saves_max_bytes`.
   */
  async put(slot: string, data: Uint8Array | string, replaces: Replaces): Promise<SaveInfo> {
    const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
    return info((await this.call<{ save: Wire }>("PUT", path(slot), { ...replaces, blob: toBase64(bytes) })).save);
  }

  /** Deletes a save. Throws ArenaError `version_conflict`, or `not_found` when the slot holds none. */
  async delete(slot: string, replaces: Replaces): Promise<void> {
    const what = "overwrite" in replaces ? "overwrite=true" : `expectedVersion=${replaces.expectedVersion}`;
    await this.call("DELETE", `${path(slot)}?${what}`);
  }

  private async call<T>(method: string, rest: string, body?: unknown): Promise<T> {
    const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
    const headers: Record<string, string> = { Authorization: `Bearer ${token}` };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const at = `/v1/players/${encodeURIComponent(this.cfg.playerId)}/saves${rest}`;
    const r = await (this.cfg.fetch ?? fetch)(this.cfg.api.replace(/\/$/, "") + at, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const json = (await r.json().catch(() => ({}))) as { code?: string; message?: string; until?: string };
    if (!r.ok) throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `${method} ${at}: ${r.status}`, json.until);
    return json as T;
  }
}

function path(slot: string): string {
  return "/" + encodeURIComponent(slot);
}

function info(w: Wire): SaveInfo {
  return { slot: w.slot, version: w.version, size: w.size ?? 0, updatedAt: w.updatedAt };
}

function toBase64(bytes: Uint8Array): string {
  const step = 0x8000; // a call takes only so many arguments
  let s = "";
  for (let i = 0; i < bytes.length; i += step) s += String.fromCharCode(...bytes.subarray(i, i + step));
  return btoa(s);
}

function fromBase64(text: string): Uint8Array {
  return Uint8Array.from(atob(text), (c) => c.charCodeAt(0));
}
