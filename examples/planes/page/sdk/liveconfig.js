// The game's live config (arena plan P2.4 T13; docs/web-sdk.md › Live config): JSON the studio changes while the game runs.
// Every player can read it.
import { passing, sleep } from "./http.js";
import { ArenaError } from "./matchmaking.js";
export class LiveConfig {
    /** The values as last read, {} before that and when nothing is published. */
    values = {};
    /** The version of `values`; 0: none is published, or none is read yet. After a rollback it is a lower one. */
    version = 0;
    cfg;
    wait = 60;
    constructor(cfg) {
        this.cfg = cfg;
    }
    /** Reads the config now, and answers its values. */
    async read() {
        const r = await (this.cfg.fetch ?? fetch)(`${this.cfg.api.replace(/\/$/, "")}/v1/config${this.version ? `?version=${this.version}` : ""}`, {
            headers: { Authorization: `Bearer ${this.cfg.clientKey}` },
        });
        const json = (await r.json().catch(() => ({})));
        if (!r.ok)
            throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `GET /v1/config: ${r.status}`);
        if (json.pollSeconds)
            this.wait = json.pollSeconds;
        if (!json.unchanged) {
            this.version = json.version ?? 0;
            this.values = (json.values ?? {});
        }
        return this.values;
    }
    /**
     * Reads the config now and then again as often as the platform asks for, until signal ends it, and calls changed with each
     * version that differs from the one before. While the platform cannot be reached the last values stay. Rejects only when
     * asking again cannot help, such as a wrong key.
     */
    async watch(changed, signal) {
        while (!signal?.aborted) {
            const before = this.version;
            try {
                await this.read();
            }
            catch (e) {
                if (!passing(e))
                    throw e;
            }
            if (signal?.aborted)
                return;
            if (this.version !== before)
                changed(this.values, this.version);
            // A little apart from the other players who began at the same moment.
            await sleep(this.wait * 1000 * (0.9 + 0.2 * Math.random()), signal).catch(() => { });
        }
    }
}
