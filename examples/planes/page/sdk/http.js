// One call of the public API with the player's token, for the modules that load on their own (lobbies, chat).
import { ArenaError } from "./matchmaking.js";
export async function tokenOf(cfg) {
    return typeof cfg.token === "function" ? cfg.token() : cfg.token;
}
export async function call(cfg, method, at, body) {
    const headers = { Authorization: `Bearer ${await tokenOf(cfg)}` };
    if (body !== undefined)
        headers["Content-Type"] = "application/json";
    const r = await (cfg.fetch ?? fetch)(cfg.api.replace(/\/$/, "") + at, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
    });
    const json = (await r.json().catch(() => ({})));
    if (!r.ok)
        throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `${method} ${at}: ${r.status}`, json.until);
    return json;
}
/** Whether the same call may work a moment later: the network, or the platform for now. */
export function passing(e) {
    return e instanceof TypeError || (e instanceof ArenaError && (e.status >= 500 || e.status === 429));
}
export function query(fields) {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(fields)) {
        if (Array.isArray(v))
            for (const x of v)
                q.append(k, x);
        else if (v !== undefined && v !== "")
            q.set(k, String(v));
    }
    return q.size ? `?${q}` : "";
}
export function sleep(ms, signal) {
    return new Promise((resolve, reject) => {
        if (signal?.aborted)
            return reject(signal.reason);
        const stop = () => {
            clearTimeout(t);
            reject(signal.reason);
        };
        const t = setTimeout(() => {
            signal?.removeEventListener("abort", stop);
            resolve();
        }, ms);
        signal?.addEventListener("abort", stop, { once: true });
    });
}
