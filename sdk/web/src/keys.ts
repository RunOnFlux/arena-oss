// A player's keys (arena plan P2.4 T06; docs/web-sdk.md › Keys): small JSON values by name, such as settings and counters.
// The last write wins; for progress that two devices may both change, use Saves.
import { ArenaError } from "./matchmaking.js";
import { call, query, type PlayerConfig } from "./http.js";

/** Any JSON. */
export type Json = null | boolean | number | string | Json[] | { [name: string]: Json };

interface Wire {
  key: string;
  json?: string;
}

export class Keys {
  private readonly cfg: PlayerConfig;

  constructor(cfg: PlayerConfig) {
    this.cfg = cfg;
  }

  /** The value of a key, or undefined when the player has none. */
  async get<T = Json>(key: string): Promise<T | undefined> {
    try {
      return JSON.parse((await call<{ entry: Wire }>(this.cfg, "GET", this.at(key))).entry.json!) as T;
    } catch (e) {
      if (e instanceof ArenaError && e.status === 404) return undefined;
      throw e;
    }
  }

  /**
   * Writes a key over whatever it holds. Throws ArenaError `resource_exhausted` for a value too large or a key too many, and
   * `writes_per_player` for writing too often.
   */
  async set(key: string, value: Json): Promise<void> {
    await call(this.cfg, "PUT", this.at(key), { json: JSON.stringify(value) });
  }

  /** Deletes a key; one the player does not have is no error. */
  async delete(key: string): Promise<void> {
    try {
      await call(this.cfg, "DELETE", this.at(key));
    } catch (e) {
      if (!(e instanceof ArenaError && e.status === 404)) throw e;
    }
  }

  /** The player's keys that start with prefix, all when it is empty, with their values. */
  async list<T = Json>(prefix = ""): Promise<Map<string, T>> {
    const out = new Map<string, T>();
    let pageToken: string | undefined;
    do {
      const p = await call<{ entries?: Wire[]; nextPageToken?: string }>(this.cfg, "GET", this.at() + query({ prefix, pageToken }));
      for (const e of p.entries ?? []) out.set(e.key, JSON.parse(e.json!) as T);
      pageToken = p.nextPageToken;
    } while (pageToken);
    return out;
  }

  private at(key?: string): string {
    return `/v1/players/${encodeURIComponent(this.cfg.playerId)}/kv${key === undefined ? "" : `/${encodeURIComponent(key)}`}`;
  }
}
