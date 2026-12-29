// Leaderboards, a player's name on them, and the matches they finished (arena plan P2.4 T35; docs/web-sdk.md ›
// Leaderboards). The studio makes the boards; most are filled from the matches' results, which no page can fake.
import { ArenaError } from "./matchmaking.js";

/** A leaderboard and its current season. */
export interface Board {
  name: string;
  /** Which score is best. With `sum` a player has the total of all theirs. */
  order: "highest" | "lowest" | "sum";
  reset: "never" | "weekly" | "monthly";
  /** Where scores come from: matches' results, your backend, or the players' own devices (`submit`), who can fake them. */
  source: "match_score" | "match_wins" | "server" | "player";
  /** Counts from 1; each reset starts the next. */
  season: number;
  /** When this season ends; undefined for a board that never resets. */
  seasonEndsAt?: string;
}

/** A player's place. Equal scores share a rank. */
export interface Rank {
  rank: number;
  playerId: string;
  /** What to show, never empty: "Player" and the end of the ID for one without a name. A player wrote it: show it as text. */
  playerName: string;
  score: number;
}

export interface Page {
  season: number;
  scores: Rank[];
  /** Pass it to `top` for the next scores; undefined at the end. */
  next?: string;
}

/** A finished match, as the game's server named the player in its results. */
export interface FinishedMatch {
  matchId: string;
  place?: number;
  score?: number;
  team?: number;
  endedAt: string;
}

export interface LeaderboardsConfig {
  /** The FluxArena API's URL. */
  api: string;
  /** The player, as `Auth.signIn()` answers it. */
  playerId: string;
  /** The player's access token, or a function that returns the current one: `() => auth.token()`. */
  token: string | (() => string | Promise<string>);
  fetch?: typeof fetch;
}

type WireBoard = Omit<Board, "order" | "reset" | "source"> & { order: string; reset: string; source: string };
type WireRank = Omit<Rank, "score"> & { score?: number };

export class Leaderboards {
  private readonly cfg: LeaderboardsConfig;

  constructor(cfg: LeaderboardsConfig) {
    this.cfg = cfg;
  }

  /** The game's leaderboards, by name. */
  async list(): Promise<Board[]> {
    const { leaderboards } = await this.call<{ leaderboards?: WireBoard[] }>("GET", "/v1/leaderboards");
    return (leaderboards ?? []).map((b) => ({
      name: b.name,
      order: word(b.order, "LEADERBOARD_ORDER_") as Board["order"],
      reset: word(b.reset, "LEADERBOARD_RESET_") as Board["reset"],
      source: word(b.source, "LEADERBOARD_SOURCE_") as Board["source"],
      season: b.season,
      seasonEndsAt: b.seasonEndsAt,
    }));
  }

  /** A board's scores from the first rank, 50 at a time: of this season, or of `season`, whose first 100 are kept. */
  async top(board: string, options: { season?: number; next?: string } = {}): Promise<Page> {
    const q = new URLSearchParams();
    if (options.season) q.set("season", String(options.season));
    if (options.next) q.set("pageToken", options.next);
    const p = await this.call<{ scores?: WireRank[]; nextPageToken?: string; season: number }>("GET", `${scores(board)}${q.size ? `?${q}` : ""}`);
    return { season: p.season, scores: (p.scores ?? []).map(rank), next: p.nextPageToken };
  }

  /** The player's own rank this season with the five players above and below, or undefined without a score. */
  async mine(board: string): Promise<{ score: Rank; around: Rank[]; season: number } | undefined> {
    try {
      const m = await this.call<{ score: WireRank; around: WireRank[]; season: number }>("GET", this.own(board));
      return { score: rank(m.score), around: m.around.map(rank), season: m.season };
    } catch (e) {
      if (e instanceof ArenaError && e.status === 404) return undefined;
      throw e;
    }
  }

  /**
   * Sends the player's score to a board that takes scores from players' devices, and answers what the board has for them:
   * their best, or their total. Throws ArenaError `leaderboard_source` for any other board.
   */
  async submit(board: string, score: number): Promise<number> {
    return (await this.call<{ score?: number }>("POST", this.own(board), { score })).score ?? 0;
  }

  /** Sets the name others see for the player, up to 32 characters; an empty one removes it. */
  async setName(name: string): Promise<void> {
    await this.call("PATCH", this.player(), { displayName: name });
  }

  /** The player's finished matches, newest first, 50 at a time. */
  async matches(next?: string): Promise<{ matches: FinishedMatch[]; next?: string }> {
    const p = await this.call<{ matches?: FinishedMatch[]; nextPageToken?: string }>("GET", `${this.player()}/matches${next ? `?pageToken=${encodeURIComponent(next)}` : ""}`);
    return { matches: p.matches ?? [], next: p.nextPageToken };
  }

  private player(): string {
    return `/v1/players/${encodeURIComponent(this.cfg.playerId)}`;
  }

  private own(board: string): string {
    return `${scores(board)}/${encodeURIComponent(this.cfg.playerId)}`;
  }

  private async call<T>(method: string, at: string, body?: unknown): Promise<T> {
    const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
    const headers: Record<string, string> = { Authorization: `Bearer ${token}` };
    if (body !== undefined) headers["Content-Type"] = "application/json";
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

function scores(board: string): string {
  return `/v1/leaderboards/${encodeURIComponent(board)}/scores`;
}

function word(name: string, prefix: string): string {
  return name.replace(prefix, "").toLowerCase();
}

function rank(w: WireRank): Rank {
  return { rank: w.rank, playerId: w.playerId, playerName: w.playerName, score: w.score ?? 0 };
}
