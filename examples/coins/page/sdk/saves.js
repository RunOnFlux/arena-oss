// A player's saves (arena plan P2.4 T35; docs/web-sdk.md › Saves): named slots of bytes the platform keeps for the player.
// Each save has a version, and a write says which one it replaces, so a second device never overwrites the first unseen:
// it gets `version_conflict`, reads, and the game decides what to keep.
import { ArenaError } from "./matchmaking.js";
export class Saves {
    cfg;
    constructor(cfg) {
        this.cfg = cfg;
    }
    /** The player's saves by slot, without their content. */
    async list() {
        return ((await this.call("GET", "")).saves ?? []).map(info);
    }
    /** The save in a slot, or undefined when it holds none. */
    async get(slot) {
        try {
            const { save } = await this.call("GET", path(slot));
            const data = fromBase64(save.blob ?? "");
            return { ...info(save), data, text: () => new TextDecoder().decode(data) };
        }
        catch (e) {
            if (e instanceof ArenaError && e.status === 404)
                return undefined;
            throw e;
        }
    }
    /**
     * Writes a slot and answers the save's new version. Throws ArenaError `version_conflict` when the save is not the one
     * named (get it, and decide which progress to keep), or a limit's code, such as `saves_max_bytes`.
     */
    async put(slot, data, replaces) {
        const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
        return info((await this.call("PUT", path(slot), { ...replaces, blob: toBase64(bytes) })).save);
    }
    /** Deletes a save. Throws ArenaError `version_conflict`, or `not_found` when the slot holds none. */
    async delete(slot, replaces) {
        const what = "overwrite" in replaces ? "overwrite=true" : `expectedVersion=${replaces.expectedVersion}`;
        await this.call("DELETE", `${path(slot)}?${what}`);
    }
    async call(method, rest, body) {
        const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
        const headers = { Authorization: `Bearer ${token}` };
        if (body !== undefined)
            headers["Content-Type"] = "application/json";
        const at = `/v1/players/${encodeURIComponent(this.cfg.playerId)}/saves${rest}`;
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
function path(slot) {
    return "/" + encodeURIComponent(slot);
}
function info(w) {
    return { slot: w.slot, version: w.version, size: w.size ?? 0, updatedAt: w.updatedAt };
}
function toBase64(bytes) {
    const step = 0x8000; // a call takes only so many arguments
    let s = "";
    for (let i = 0; i < bytes.length; i += step)
        s += String.fromCharCode(...bytes.subarray(i, i + step));
    return btoa(s);
}
function fromBase64(text) {
    return Uint8Array.from(atob(text), (c) => c.charCodeAt(0));
}
