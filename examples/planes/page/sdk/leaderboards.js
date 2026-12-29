// Leaderboards, a player's name on them, and the matches they finished (arena plan P2.4 T35; docs/web-sdk.md ›
// Leaderboards). The studio makes the boards; most are filled from the matches' results, which no page can fake.
import { ArenaError } from "./matchmaking.js";
export class Leaderboards {
    cfg;
    constructor(cfg) {
        this.cfg = cfg;
    }
    /** The game's leaderboards, by name. */
    async list() {
        const { leaderboards } = await this.call("GET", "/v1/leaderboards");
        return (leaderboards ?? []).map((b) => ({
            name: b.name,
            order: word(b.order, "LEADERBOARD_ORDER_"),
            reset: word(b.reset, "LEADERBOARD_RESET_"),
            source: word(b.source, "LEADERBOARD_SOURCE_"),
            season: b.season,
            seasonEndsAt: b.seasonEndsAt,
        }));
    }
    /** A board's scores from the first rank, 50 at a time: of this season, or of `season`, whose first 100 are kept. */
    async top(board, options = {}) {
        const q = new URLSearchParams();
        if (options.season)
            q.set("season", String(options.season));
        if (options.next)
            q.set("pageToken", options.next);
        const p = await this.call("GET", `${scores(board)}${q.size ? `?${q}` : ""}`);
        return { season: p.season, scores: (p.scores ?? []).map(rank), next: p.nextPageToken };
    }
    /** The player's own rank this season with the five players above and below, or undefined without a score. */
    async mine(board) {
        try {
            const m = await this.call("GET", this.own(board));
            return { score: rank(m.score), around: m.around.map(rank), season: m.season };
        }
        catch (e) {
            if (e instanceof ArenaError && e.status === 404)
                return undefined;
            throw e;
        }
    }
    /**
     * Sends the player's score to a board that takes scores from players' devices, and answers what the board has for them:
     * their best, or their total. Throws ArenaError `leaderboard_source` for any other board.
     */
    async submit(board, score) {
        return (await this.call("POST", this.own(board), { score })).score ?? 0;
    }
    /** Sets the name others see for the player, up to 32 characters; an empty one removes it. */
    async setName(name) {
        await this.call("PATCH", this.player(), { displayName: name });
    }
    /** The player's finished matches, newest first, 50 at a time. */
    async matches(next) {
        const p = await this.call("GET", `${this.player()}/matches${next ? `?pageToken=${encodeURIComponent(next)}` : ""}`);
        return { matches: p.matches ?? [], next: p.nextPageToken };
    }
    player() {
        return `/v1/players/${encodeURIComponent(this.cfg.playerId)}`;
    }
    own(board) {
        return `${scores(board)}/${encodeURIComponent(this.cfg.playerId)}`;
    }
    async call(method, at, body) {
        const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
        const headers = { Authorization: `Bearer ${token}` };
        if (body !== undefined)
            headers["Content-Type"] = "application/json";
        const r = await (this.cfg.fetch ?? fetch)(this.cfg.api.replace(/\/$/, "") + at, {
            method,
            headers,
            body: body === undefined ? undefined : JSON.stringify(body),
        });
        const json = (await r.json().catch(() => ({})));
        if (!r.ok)
            throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `${method} ${at}: ${r.status}`, json.until);
        return json;
    }
}
function scores(board) {
    return `/v1/leaderboards/${encodeURIComponent(board)}/scores`;
}
function word(name, prefix) {
    return name.replace(prefix, "").toLowerCase();
}
function rank(w) {
    return { rank: w.rank, playerId: w.playerId, playerName: w.playerName, score: w.score ?? 0 };
}
