// Lobbies: rooms players open, find and start themselves (arena plan P2.3 T16; docs/web-sdk.md › Lobbies). A module of its
// own, "@fluxarena/sdk/lobbies", so a game that only queues does not load it.
import { ArenaError } from "./matchmaking.js";
import { call, passing, query, sleep } from "./http.js";
const pollDefault = 2000;
const beatEvery = 20_000; // a lobby closes a minute after its owner's last heartbeat
const patience = 60_000; // how long reads may fail before the wait does
export class Lobbies {
    cfg;
    constructor(cfg) {
        this.cfg = cfg;
    }
    /** Open lobbies that are listed, 50 at a time. `filter` compares metadata: `{ map: "docks" }`. */
    async list(options = {}) {
        const filter = Object.entries(options.filter ?? {}).map(([k, v]) => `${k}=${v}`);
        const q = query({ mode: options.mode, region: options.region, filter, pageToken: options.next });
        const p = await call(this.cfg, "GET", `/v1/lobbies${q}`);
        return { lobbies: (p.lobbies ?? []).map(lobby), next: p.nextPageToken || undefined };
    }
    /** Opens a lobby with the player in it. Then call `wait`, which also keeps it open. */
    async create(l) {
        const { access, comms, ...rest } = l;
        const reach = (r) => `MATCH_REACH_${(r ?? "off").toUpperCase()}`;
        return this.read("POST", "", {
            ...rest,
            access: `ACCESS_${(access ?? "public").toUpperCase()}`,
            comms: comms && { voice: reach(comms.voice), text: reach(comms.text) },
        });
    }
    async get(lobbyId) {
        return this.read("GET", id(lobbyId));
    }
    /**
     * Takes a seat. With `reserve` it is only held for 30 s, while the game loads: call `confirm`. A lobby whose match already
     * runs answers `started` with the assignment at once.
     */
    async join(lobbyId, options = {}) {
        const { reserve, ...body } = options;
        const l = await this.read("POST", `${id(lobbyId)}/join`, body);
        return reserve || l.state === "started" ? l : this.confirm(lobbyId);
    }
    async confirm(lobbyId) {
        return this.read("POST", `${id(lobbyId)}/confirm`, {});
    }
    /** Gives up the player's seat. The owner leaving closes the lobby. */
    async leave(lobbyId) {
        await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/leave`, {});
    }
    /** Lets players join a private lobby; the owner's call. */
    async invite(lobbyId, playerIds) {
        await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/invites`, { playerIds });
    }
    /** Replaces the lobby's metadata; the owner's call. */
    async setMetadata(lobbyId, metadata) {
        await this.beat(lobbyId, metadata);
    }
    /**
     * Gets a server for the confirmed players; the owner's call. `config` reaches the game with the match. The lobby may still
     * be `starting` in the answer: `wait` tells everyone in it when the match runs.
     */
    async start(lobbyId, config) {
        return this.read("POST", `${id(lobbyId)}/start`, { config });
    }
    /**
     * Reads the lobby until its match runs, and resolves with it and its assignment. For the owner it also keeps the lobby open:
     * one whose owner is not heard of for a minute closes. Rejects with ArenaError `lobby_closed` when it closed, `not_found`
     * when it is gone, and `lobby_no_seat` when the player has no seat in it (any more).
     */
    async wait(lobbyId, on = {}) {
        let last = "";
        let beaten = -Infinity;
        let failing = 0; // since when
        for (;;) {
            on.signal?.throwIfAborted();
            let l;
            try {
                l = await this.get(lobbyId);
                if (l.ownerPlayerId === this.cfg.playerId && l.state !== "started" && l.state !== "closed" && Date.now() - beaten >= beatEvery) {
                    await this.beat(lobbyId);
                    beaten = Date.now();
                }
                failing = 0;
            }
            catch (e) {
                if (!passing(e))
                    throw e;
                failing ||= Date.now();
                if (Date.now() - failing > patience)
                    throw e;
            }
            on.signal?.throwIfAborted();
            if (l) {
                const now = JSON.stringify(l);
                if (now !== last) {
                    last = now;
                    on.onchange?.(l);
                }
                if (l.state === "closed")
                    throw new ArenaError(0, "lobby_closed", `lobby ${lobbyId} closed`);
                if (l.state === "started" && l.assignment)
                    return l;
                if (!l.members.some((m) => m.playerId === this.cfg.playerId)) {
                    throw new ArenaError(0, "lobby_no_seat", `the player has no seat in lobby ${lobbyId}`);
                }
            }
            await sleep(this.cfg.pollMs ?? pollDefault, on.signal);
        }
    }
    async beat(lobbyId, metadata) {
        await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/heartbeat`, { metadata });
    }
    async read(method, at, body) {
        return lobby((await call(this.cfg, method, `/v1/lobbies${at}`, body)).lobby);
    }
}
function id(lobbyId) {
    return `/${encodeURIComponent(lobbyId)}`;
}
function lobby(w) {
    return {
        lobbyId: w.lobbyId,
        name: w.name ?? "",
        ownerPlayerId: w.ownerPlayerId ?? "",
        access: (w.access ?? "").replace("ACCESS_", "").toLowerCase(),
        state: (w.state ?? "").replace("LOBBY_STATE_", "").toLowerCase(),
        mode: w.mode ?? "",
        region: w.region ?? "",
        maxPlayers: w.maxPlayers ?? 0,
        members: (w.members ?? []).map((m) => ({ playerId: m.playerId, confirmed: m.confirmed ?? false, team: m.team, attrs: m.attrs })),
        metadata: w.metadata ?? {},
        assignment: w.assignment,
        startError: w.startError || undefined,
        invited: w.invited ?? [],
    };
}
