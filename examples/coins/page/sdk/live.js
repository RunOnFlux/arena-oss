// The live connection (arena plan P2.1 T21, D56-D60; api/openapi/public.yaml › Realtime): one WebSocket on which a player's
// client hears its events at once. An event may be lost, so whoever uses it reads what it may have missed at each `ready`
// and `resync`, and polls while there is no connection.
import { ArenaError } from "./matchmaking.js";
import { tokenOf } from "./http.js";
const ends = {
    4400: ["bad_message", "the platform did not understand this client"],
    4403: ["not_found", "the game was deleted"],
    4405: ["player_banned", "the player is banned from this game"],
    4409: ["replaced", "another tab or device of the player took this connection's place"],
};
const jitterMs = 2000;
const longestMs = 30_000;
const renewEarly = 30_000; // Auth has a new token from 60 s before the old one's end
const renewAgain = 15_000;
const firstSilence = 20_000; // until `ready` says how often the platform pings
const timerMax = 2 ** 31 - 1;
export class Live {
    cfg;
    on;
    /** Whether events come now. */
    ready = false;
    socket;
    retry;
    renewal;
    silence;
    silentMs = firstSilence;
    failures = 0;
    closed = false;
    constructor(cfg, on) {
        this.cfg = cfg;
        this.on = on;
        void this.open();
    }
    close() {
        this.closed = true;
        this.drop();
    }
    async open() {
        let token;
        try {
            token = await tokenOf(this.cfg);
        }
        catch (e) {
            if (!this.closed && e instanceof ArenaError && e.code === "player_banned")
                return this.end(e);
            return this.again();
        }
        if (this.closed)
            return;
        const WS = this.cfg.WebSocket ?? globalThis.WebSocket;
        let s;
        try {
            s = new WS(this.cfg.api.replace(/\/$/, "").replace(/^http/, "ws") + "/v1/realtime");
        }
        catch {
            return this.again();
        }
        this.socket = s;
        this.silentMs = firstSilence;
        this.heard(s);
        s.onopen = () => s.send(JSON.stringify({ type: "auth", token }));
        s.onmessage = (e) => {
            if (this.socket === s)
                this.got(s, e.data);
        };
        s.onclose = (e) => {
            if (this.socket === s)
                this.lost(e.code);
        };
    }
    got(s, text) {
        this.heard(s);
        let f;
        try {
            f = JSON.parse(text);
        }
        catch {
            return;
        }
        switch (f.type) {
            case "ready":
                this.ready = true;
                this.failures = 0;
                if (f.pingSeconds)
                    this.silentMs = f.pingSeconds * 3000;
                this.heard(s);
                this.renewIn(s, f.expiresAt);
                this.on.oncatchup();
                break;
            case "renewed":
                this.renewIn(s, f.expiresAt);
                break;
            case "resync":
                this.on.oncatchup();
                break;
            case "event":
                if (f.event)
                    this.on.onevent(f.event, f.data ?? {});
        }
    }
    /** Something came: the connection counts as lost once nothing has for three pings. */
    heard(s) {
        clearTimeout(this.silence);
        this.silence = setTimeout(() => {
            if (this.socket === s)
                this.lost(0);
        }, this.silentMs);
    }
    renewIn(s, expiresAt) {
        clearTimeout(this.renewal);
        if (!expiresAt)
            return;
        const ms = Math.min(Math.max(Date.parse(expiresAt) - Date.now() - renewEarly, renewAgain), timerMax);
        this.renewal = setTimeout(async () => {
            try {
                const token = await tokenOf(this.cfg);
                if (this.socket === s && s.readyState === 1)
                    s.send(JSON.stringify({ type: "auth", token }));
            }
            catch {
                this.renewIn(s, expiresAt); // no token now: once more, before the platform closes with 4401
            }
        }, ms);
    }
    lost(code) {
        this.drop();
        const end = ends[code];
        if (end)
            return this.end(new ArenaError(0, ...end));
        this.again(code);
    }
    end(e) {
        this.closed = true;
        this.on.onend(e);
    }
    /** Opens another after a while: a random one, so the players of a stopped gateway do not all come at once. */
    again(code = 0) {
        if (this.closed)
            return;
        const n = this.failures++;
        let ms = Math.random() * Math.min(jitterMs * 2 ** n, longestMs);
        if (code === 4408 && n === 0)
            ms = 0;
        if (code === 4401 && n === 0)
            ms = 0;
        if (code === 4429)
            ms = 60_000;
        this.retry = setTimeout(() => void this.open(), ms);
    }
    drop() {
        this.ready = false;
        clearTimeout(this.retry);
        clearTimeout(this.renewal);
        clearTimeout(this.silence);
        const s = this.socket;
        this.socket = undefined;
        s?.close();
    }
}
