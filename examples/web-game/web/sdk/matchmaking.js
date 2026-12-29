// Matchmaking for a game client (arena plan P2.3 T06, D42, D43; lane A's options and votes, P2.3 D35): read the
// queue's options, queue a ticket with the player's choices, wait for its match, vote while it is VOTING, read the
// tally, and learn whether the match is new, one joined in progress (late join) or the player's own given back
// (rejoin). FluxArena shows players nothing: the game draws its own picker and vote screen from these calls.
//
// The calls are the public API's (`/v1/matchmaking/...`), made with the player's access token (a client key reads the
// options too). It polls a ticket until realtime updates exist (P2.1 Q10), behind an API that will not change when
// they come (P2.5 D10).
/** An API error: the HTTP status and the API's error code (`option_not_allowed`, `vote_closed`, ...). */
export class ArenaError extends Error {
    status;
    code;
    until;
    constructor(status, code, message, 
    /** Of `player_banned`: when the ban ends, in RFC 3339; absent for one without an end. */
    until) {
        super(message);
        this.status = status;
        this.code = code;
        this.until = until;
        this.name = "ArenaError";
    }
}
const pollDefault = 1000;
const final = ["TICKET_STATE_HOST_ASSIGNED", "TICKET_STATE_CANCELLED", "TICKET_STATE_FAILED"];
export class Matchmaking {
    cfg;
    constructor(cfg) {
        this.cfg = cfg;
    }
    /** The queue's options a client may show; an empty list when the studio lets players choose none. */
    async queueOptions(queue) {
        const r = await this.call("GET", `/v1/matchmaking/queues/${encodeURIComponent(queue)}/options`);
        return r.options ?? [];
    }
    /** Queues a ticket; the first player is the caller. Throws ArenaError option_not_allowed or missing_attribute. */
    async createTicket(queue, players) {
        const r = await this.call("POST", "/v1/matchmaking/tickets", { queue, players });
        return r.ticket;
    }
    async getTicket(ticketId) {
        const r = await this.call("GET", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}`);
        return r.ticket;
    }
    async cancelTicket(ticketId) {
        await this.call("DELETE", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}`);
    }
    /** Votes value for option while the ticket is VOTING; a second vote replaces the first. Throws vote_closed or vote_not_allowed. */
    async vote(ticketId, option, value) {
        const r = await this.call("POST", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}/votes`, { option, value });
        return r.ticket;
    }
    /**
     * Reads the ticket until its match has a server, and resolves with it (HOST_ASSIGNED); rejects with an ArenaError
     * of the ticket's reason when it is CANCELLED or FAILED.
     */
    async wait(ticketId, on = {}) {
        let last;
        for (;;) {
            on.signal?.throwIfAborted();
            const t = await this.getTicket(ticketId);
            if (t.state !== last) {
                last = t.state;
                on.onState?.(t);
            }
            if (t.state === "TICKET_STATE_VOTING" && t.vote)
                on.onVote?.(t.vote, t);
            if (final.includes(t.state)) {
                if (t.state === "TICKET_STATE_HOST_ASSIGNED")
                    return t;
                throw new ArenaError(0, t.reason || t.state, `ticket ${ticketId} ${t.state}${t.reason ? ": " + t.reason : ""}`);
            }
            await sleep(this.cfg.pollMs ?? pollDefault, on.signal);
        }
    }
    async call(method, path, body) {
        const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
        const headers = { Authorization: `Bearer ${token}` };
        if (body !== undefined)
            headers["Content-Type"] = "application/json";
        const f = this.cfg.fetch ?? fetch;
        const r = await f(this.cfg.api.replace(/\/$/, "") + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
        const text = await r.text();
        let json = {};
        try {
            json = text ? JSON.parse(text) : {};
        }
        catch {
            // not JSON: the status says enough
        }
        if (!r.ok) {
            const code = typeof json.code === "string" ? json.code : String(r.status);
            const message = typeof json.message === "string" ? json.message : `${method} ${path}: ${r.status}`;
            throw new ArenaError(r.status, code, message, typeof json.until === "string" ? json.until : undefined);
        }
        return json;
    }
}
/** How the ticket joined its match. */
export function joined(t) {
    return t.joined === "late_join" || t.joined === "rejoin" ? t.joined : "new";
}
/** An option's counts in a tally, most votes first (ties by value), or an empty list when the option is not voted on. */
export function tally(v, option) {
    const o = v.options.find((x) => x.name === option);
    if (!o)
        return [];
    return [...o.counts].sort((a, b) => b.votes - a.votes || a.value.localeCompare(b.value));
}
/** The options a picker shows (chosen by the player), and those its vote screen shows (chosen by a vote). */
export function byChooser(options) {
    return { player: options.filter((o) => o.chosenBy === "player"), vote: options.filter((o) => o.chosenBy === "vote") };
}
function sleep(ms, signal) {
    return new Promise((resolve, reject) => {
        const t = setTimeout(resolve, ms);
        signal?.addEventListener("abort", () => {
            clearTimeout(t);
            reject(signal.reason);
        }, { once: true });
    });
}
