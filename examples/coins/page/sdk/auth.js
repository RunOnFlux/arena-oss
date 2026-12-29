// A player's sign-in (arena plan P2.5 T05; docs/player-flow.md, step 1): a guest by the device's ID, kept signed in with
// the refresh token. A refresh token works once and using it twice signs the player out everywhere, so one refresh runs
// at a time, across the browser's tabs too, and a tab that waited reads the tokens the other one got.
import { ArenaError } from "./matchmaking.js";
const refreshBeforeDefault = 60_000;
export class Auth {
    cfg;
    storage;
    key;
    running;
    constructor(cfg) {
        this.cfg = cfg;
        this.storage = cfg.storage ?? browserStorage();
        this.key = cfg.storageKey ?? "fluxarena";
    }
    /** Signs the player in: the session kept on this device when there is one, else as a guest by the device's ID. */
    async signIn() {
        const kept = await this.kept();
        if (kept && this.fresh(kept))
            return kept;
        return this.renew();
    }
    /** The current access token, refreshed when it is about to end. Pass it to Matchmaking: `token: () => auth.token()`. */
    async token() {
        return (await this.signIn()).accessToken;
    }
    /** Forgets the session. The device ID stays, so the same guest comes back; `forgetDevice` drops it too: a new player. */
    async signOut(forgetDevice = false) {
        await this.storage.removeItem(this.key + ".tokens");
        if (forgetDevice)
            await this.storage.removeItem(this.key + ".device");
    }
    renew() {
        this.running ??= this.locked(async () => {
            const kept = await this.kept(); // another tab may have refreshed while this one waited
            if (kept && this.fresh(kept))
                return kept;
            if (kept && Date.parse(kept.refreshTokenExpiresAt) > Date.now()) {
                try {
                    return await this.keep(await this.post("/v1/auth/players/refresh", { refreshToken: kept.refreshToken }));
                }
                catch (e) {
                    // Only the API's own refusal ends the session; a lost network or a server error does not. A banned player is told so.
                    if (e instanceof ArenaError && e.code === "player_banned")
                        throw e;
                    if (!(e instanceof ArenaError) || e.status < 400 || e.status >= 500 || e.status === 429)
                        throw e;
                }
            }
            const tokens = await this.keep(await this.post("/v1/auth/players/anonymous", { deviceId: await this.deviceId() }));
            if (kept)
                this.cfg.onSignedInAgain?.(tokens);
            return tokens;
        }).finally(() => {
            this.running = undefined;
        });
        return this.running;
    }
    /** Runs f while no other tab of this site does; alone in this page where the browser has no locks. */
    locked(f) {
        const locks = globalThis.navigator?.locks;
        return locks ? locks.request(this.key + ".refresh", f) : f();
    }
    fresh(t) {
        return Date.parse(t.accessTokenExpiresAt) - Date.now() > (this.cfg.refreshBeforeMs ?? refreshBeforeDefault);
    }
    async kept() {
        const s = await this.storage.getItem(this.key + ".tokens");
        if (!s)
            return undefined;
        try {
            const t = JSON.parse(s);
            return t.accessToken && t.refreshToken ? t : undefined;
        }
        catch {
            return undefined; // not ours, or cut off: sign in again
        }
    }
    async keep(t) {
        await this.storage.setItem(this.key + ".tokens", JSON.stringify(t));
        return t;
    }
    async deviceId() {
        let id = await this.storage.getItem(this.key + ".device");
        if (!id) {
            // crypto.randomUUID needs a secure context; a page on http://<address> is not one.
            id = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
            await this.storage.setItem(this.key + ".device", id);
        }
        return id;
    }
    async post(path, body) {
        const r = await (this.cfg.fetch ?? fetch)(this.cfg.api.replace(/\/$/, "") + path, {
            method: "POST",
            headers: { Authorization: `Bearer ${this.cfg.clientKey}`, "Content-Type": "application/json" },
            body: JSON.stringify(body),
        });
        const json = (await r.json().catch(() => ({})));
        if (!r.ok || !json.tokens)
            throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `POST ${path}: ${r.status}`, json.until);
        return json.tokens;
    }
}
function browserStorage() {
    try {
        const s = globalThis.localStorage;
        s.getItem("fluxarena"); // throws where the browser forbids storage
        return s;
    }
    catch {
        const m = new Map();
        return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => void m.set(k, v), removeItem: (k) => void m.delete(k) };
    }
}
