// Voice and text in a match (arena plan P2.4 voice T05; docs/web-sdk.md › Voice): one WebRTC connection to the agent beside
// the game server, which passes each voice on to those who may hear it. Voices are encrypted from player to player: the
// server never has the key. It is a module of its own, "@fluxarena/sdk/voice", so a game without voice does not load it.
import { ArenaError } from "./matchmaking.js";
const lines = 8; // the most voices heard at once
const renewAt = 0.8; // of a pass's life
const settleMs = 1500; // how long the others get to fetch a new key before voices use it
const quietMs = 400; // a voice is silent this long before its sign goes out
const retryMs = [500, 1000, 2000, 4000, 8000];
/** Joins the voice and text of a match. Throws ArenaError: `comms_off` when the match has neither, `comms_unavailable` when its server cannot. */
export async function joinVoice(cfg) {
    const v = new Voice(cfg);
    try {
        await v.connect();
    }
    catch (e) {
        v.close(); // a match without voice leaves nothing behind
        throw e;
    }
    return v;
}
export class Voice {
    cfg;
    reach = { voice: "off", text: "off" };
    token;
    pc;
    channel;
    mic;
    track;
    talking;
    crypt;
    audio = new Map(); // by line
    speaker = new Map(); // who has each line
    heardAt = new Map(); // by line: its last packet, and when that was new here
    muted = new Set();
    volumes = new Map();
    waiting = new Map();
    renewal;
    watch;
    speaking = "";
    closed = false;
    failures = 0;
    n = 0;
    unlock = () => this.audio.forEach((a) => void a.play().catch(() => undefined));
    constructor(cfg) {
        this.cfg = cfg;
        const seat = cfg.assignment.seats?.find((s) => s.playerId === cfg.playerId);
        if (!seat?.joinToken)
            throw new ArenaError(0, "no_seat", `the assignment has no seat of ${cfg.playerId}`);
        this.token = seat.joinToken;
        this.talking = cfg.open ?? false;
        this.crypt = new Crypt();
        // A browser plays no sound before the player has touched the page.
        globalThis.addEventListener?.("pointerdown", this.unlock);
        globalThis.addEventListener?.("keydown", this.unlock);
    }
    /** @internal */
    async connect() {
        const pc = new RTCPeerConnection(this.crypt.options());
        try {
            const mic = pc.addTransceiver("audio", { direction: "sendrecv" });
            this.crypt.send(mic.sender);
            for (let i = 1; i < lines; i++)
                pc.addTransceiver("audio", { direction: "recvonly" });
            pc.ontrack = (e) => this.hear(e);
            const channel = pc.createDataChannel("chat");
            channel.onmessage = (e) => this.event(JSON.parse(e.data));
            await pc.setLocalDescription();
            await gathered(pc);
            const j = await this.call("", { offer: pc.localDescription.sdp });
            if (this.closed)
                throw new ArenaError(0, "closed", "the voice was closed");
            this.reached({ voice: reachOf(j.voice), text: reachOf(j.text) });
            await this.crypt.key(j.key, true);
            const old = this.pc;
            this.pc = pc;
            this.channel = channel;
            this.mic = mic.sender;
            this.speaker.clear();
            // Longer packets: a third of the overhead, and of the agent's work (D12).
            await pc.setRemoteDescription({ type: "answer", sdp: j.answer.replace(/(a=rtpmap:\d+ opus[^\r\n]*\r?\n)/gi, "$1a=ptime:60\r\n") });
            old?.close();
            if (this.track)
                await this.mic.replaceTrack(this.track);
            await opened(pc, channel);
            pc.onconnectionstatechange = () => {
                if (this.pc === pc && ["failed", "disconnected", "closed"].includes(pc.connectionState))
                    void this.again();
            };
            channel.onclose = () => void (this.pc === pc && this.again());
            this.renewIn(j.expiresAt);
            this.watch ??= setInterval(() => this.signs(), quietMs / 2);
            this.failures = 0;
        }
        catch (e) {
            pc.close();
            throw e;
        }
        if (this.talking)
            await this.talk(true);
    }
    /**
     * Opens or closes the microphone: on a key's press and release for push-to-talk. The first time the browser asks the player,
     * and throws `NotAllowedError` if they refuse; they still hear and read the others.
     */
    async talk(on) {
        this.talking = on;
        if (on && !this.track) {
            const s = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
            this.track = s.getAudioTracks()[0];
            if (this.closed)
                return this.track?.stop();
            await this.mic?.replaceTrack(this.track ?? null);
        }
        if (this.track)
            this.track.enabled = this.talking;
        if (this.mic)
            await active(this.mic, this.talking); // not even silence leaves a closed microphone
    }
    /** Sends a message of the match. Throws ArenaError with why it was refused: `off`, `invalid`, `too_long`, `rate_limited` or `filtered`. */
    say(text) {
        return new Promise((resolve, reject) => {
            if (this.channel?.readyState !== "open")
                return reject(new ArenaError(0, "connection_lost", "the match's text is not connected"));
            const id = String(++this.n);
            this.waiting.set(id, { resolve, reject });
            this.channel.send(JSON.stringify({ id, text }));
        });
    }
    /** Silences a player for this one, their messages too, or hears them again. */
    mute(playerId, on = true) {
        if (on)
            this.muted.add(playerId);
        else
            this.muted.delete(playerId);
        this.levels();
    }
    /** How loud a player is, from 0 to 1. */
    volume(playerId, level) {
        this.volumes.set(playerId, Math.min(1, Math.max(0, level)));
        this.levels();
    }
    /** Leaves the voice and text, and lets go of the microphone. */
    close() {
        this.end();
    }
    end(error) {
        if (this.closed)
            return;
        this.closed = true;
        clearTimeout(this.renewal);
        clearInterval(this.watch);
        globalThis.removeEventListener?.("pointerdown", this.unlock);
        globalThis.removeEventListener?.("keydown", this.unlock);
        this.track?.stop();
        this.pc?.close();
        this.audio.forEach((a) => (a.srcObject = null));
        this.lost();
        this.crypt.close();
        if (error)
            this.cfg.onclose?.(error);
    }
    lost() {
        for (const w of this.waiting.values())
            w.reject(new ArenaError(0, "connection_lost", "the connection ended before the message was sent"));
        this.waiting.clear();
    }
    joining = false;
    /** Connects anew after the connection was lost, until the API says the match has none for the player. */
    async again() {
        if (this.closed || this.joining)
            return;
        this.joining = true;
        this.lost();
        clearTimeout(this.renewal);
        for (;;) {
            await new Promise((r) => setTimeout(r, retryMs[Math.min(this.failures, retryMs.length - 1)] * (0.5 + Math.random() / 2)));
            if (this.closed)
                break;
            try {
                await this.connect();
                break;
            }
            catch (e) {
                const final = e instanceof ArenaError && [400, 401, 403, 409].includes(e.status);
                if (final || ++this.failures > retryMs.length) {
                    this.end(e instanceof ArenaError ? e : new ArenaError(0, "connection_lost", String(e)));
                    break;
                }
            }
        }
        this.joining = false;
    }
    renewIn(expiresAt) {
        clearTimeout(this.renewal);
        this.renewal = setTimeout(() => void this.renew(), Math.max(0, Date.parse(expiresAt) - Date.now()) * renewAt);
    }
    async renew() {
        try {
            const r = await this.call("/renew", {});
            await this.crypt.key(r.key, false);
            this.renewIn(r.expiresAt);
        }
        catch (e) {
            if (this.closed)
                return;
            if (e instanceof ArenaError && e.status === 404)
                return void this.again();
            this.renewal = setTimeout(() => void this.renew(), retryMs[2]); // the connection's own end decides
        }
    }
    event(e) {
        switch (e.type) {
            case "message":
                if (e.id) {
                    this.waiting.get(e.id)?.resolve();
                    this.waiting.delete(e.id);
                }
                if (e.from && !this.muted.has(e.from))
                    this.cfg.onmessage?.({ from: e.from, text: e.text ?? "", team: e.team ?? false, at: e.at ?? "" });
                break;
            case "refused":
                if (e.id) {
                    this.waiting.get(e.id)?.reject(new ArenaError(0, e.why ?? "refused", `the message was refused: ${e.why}`));
                    this.waiting.delete(e.id);
                }
                break;
            case "speaker":
                if (e.voice !== undefined && e.from)
                    this.speaker.set(e.voice, e.from);
                this.levels();
                break;
            case "renew": // everyone is told at once
                clearTimeout(this.renewal);
                this.renewal = setTimeout(() => void this.renew(), (Math.random() * settleMs) / 2);
                break;
            case "modes":
                if (e.modes)
                    this.reached(e.modes);
                break;
        }
    }
    reached(r) {
        const changed = r.voice !== this.reach.voice || r.text !== this.reach.text;
        this.reach = { voice: r.voice, text: r.text };
        this.crypt.reach(r.voice);
        if (changed)
            this.cfg.onreach?.(this.reach);
    }
    hear(e) {
        const mid = e.transceiver.mid ?? "";
        this.crypt.receive(e.receiver);
        const a = this.audio.get(mid) ?? new Audio();
        a.srcObject = new MediaStream([e.track]);
        this.audio.set(mid, a);
        this.levels();
        void a.play().catch(() => undefined); // after the player's next touch
    }
    levels() {
        for (const [mid, a] of this.audio) {
            const who = this.speaker.get(mid) ?? "";
            a.muted = this.muted.has(who);
            a.volume = this.volumes.get(who) ?? 1;
        }
    }
    /** Works out who is heard now, from when each line last had sound. Browsers give that on different clocks, so only a change counts. */
    signs() {
        const now = performance.now();
        for (const t of this.pc?.getTransceivers() ?? []) {
            const sound = t.receiver.getSynchronizationSources()[0]?.timestamp;
            if (t.mid && sound && this.heardAt.get(t.mid)?.sound !== sound)
                this.heardAt.set(t.mid, { sound, at: now });
        }
        const who = [...this.speaker].filter(([mid]) => now - (this.heardAt.get(mid)?.at ?? -quietMs) < quietMs).map(([, p]) => p);
        const all = [...new Set(who)].filter((p) => !this.muted.has(p)).sort();
        if (all.join("\n") === this.speaking)
            return;
        this.speaking = all.join("\n");
        this.cfg.onspeaking?.(all);
    }
    async call(at, body) {
        const path = `/v1/matches/${encodeURIComponent(this.cfg.assignment.matchId)}/voice${at}`;
        const r = await (this.cfg.fetch ?? fetch)(this.cfg.api.replace(/\/$/, "") + path, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ joinToken: this.token, ...body }),
        });
        const json = (await r.json().catch(() => ({})));
        if (!r.ok)
            throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `POST ${path}: ${r.status}`, json.until);
        return json;
    }
}
function reachOf(w) {
    const r = (w ?? "").replace("MATCH_REACH_", "").toLowerCase();
    return r === "team" || r === "all" ? r : "off";
}
async function active(s, on) {
    const p = s.getParameters();
    for (const e of p.encodings ?? [])
        e.active = on;
    if (p.encodings?.length)
        await s.setParameters(p).catch(() => undefined);
}
function gathered(pc) {
    if (pc.iceGatheringState === "complete")
        return Promise.resolve();
    return new Promise((resolve) => {
        const done = () => {
            clearTimeout(late);
            resolve();
        };
        // The agent learns a player's address from the first packet, so an address still being looked for is not waited for long.
        const late = setTimeout(done, 1000);
        pc.addEventListener("icegatheringstatechange", () => pc.iceGatheringState === "complete" && done());
    });
}
function opened(pc, d) {
    return new Promise((resolve, reject) => {
        const fail = () => reject(new ArenaError(0, "connect_failed", "the match's server cannot be reached for voice: this network may block UDP"));
        const late = setTimeout(fail, 10_000);
        d.onopen = () => {
            clearTimeout(late);
            resolve();
        };
        pc.onconnectionstatechange = () => {
            if (!["failed", "disconnected", "closed"].includes(pc.connectionState))
                return; // the match may end meanwhile
            clearTimeout(late);
            fail();
        };
    });
}
/** The step each frame goes through. It also runs as text in a worker, so it uses nothing from outside itself. */
function step(w, encrypt) {
    return async (f, out) => {
        try {
            if (encrypt) {
                const use = w.use;
                if (!use || !f.data.byteLength)
                    return; // nothing leaves unencrypted
                const iv = new Uint8Array(12);
                iv.set(w.salt);
                new DataView(iv.buffer).setUint32(8, w.n++);
                const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: "AES-GCM", iv }, use.key, f.data));
                const b = new Uint8Array(14 + sealed.length);
                b[0] = use.at >> 1;
                b[1] = use.at & 1;
                b.set(iv, 2);
                b.set(sealed, 14);
                f.data = b.buffer;
            }
            else {
                const b = new Uint8Array(f.data);
                const key = b.length > 14 ? w.keys.get((b[0] << 1) | b[1]) : undefined;
                if (!key)
                    return;
                f.data = await crypto.subtle.decrypt({ name: "AES-GCM", iv: b.slice(2, 14) }, key, b.slice(14));
            }
            out.enqueue(f);
        }
        catch {
            // not ours to hear, or damaged: silence
        }
    };
}
/** What the worker runs: the same state, told by messages. */
function work(make) {
    const w = { keys: new Map(), salt: crypto.getRandomValues(new Uint8Array(8)), n: 0 };
    const g = globalThis;
    g.onmessage = (e) => void Object.assign(w, e.data);
    g.onrtctransform = (e) => {
        const t = e.transformer;
        void t.readable.pipeThrough(new TransformStream({ transform: make(w, t.options.encrypt) })).pipeTo(t.writable);
    };
}
/** Encrypts and decrypts the voices, in a worker where the browser has RTCRtpScriptTransform, else on the page. */
class Crypt {
    worker;
    local = { keys: new Map(), salt: crypto.getRandomValues(new Uint8Array(8)), n: 0 };
    newest;
    kind = "off";
    settle;
    constructor() {
        if ("RTCRtpScriptTransform" in globalThis) {
            const url = URL.createObjectURL(new Blob([`(${work})(${step})`], { type: "text/javascript" }));
            this.worker = new Worker(url);
            URL.revokeObjectURL(url);
        }
        else if (!("createEncodedStreams" in (globalThis.RTCRtpSender?.prototype ?? {}))) {
            throw new ArenaError(0, "comms_unsupported", "this browser cannot encrypt voices");
        }
    }
    options() {
        return (this.worker ? {} : { encodedInsertableStreams: true });
    }
    send(s) {
        this.attach(s, true);
    }
    receive(r) {
        this.attach(r, false);
    }
    attach(t, encrypt) {
        if (this.worker) {
            t.transform = new RTCRtpScriptTransform(this.worker, { encrypt });
            return;
        }
        const s = t.createEncodedStreams();
        void s.readable.pipeThrough(new TransformStream({ transform: step(this.local, encrypt) })).pipeTo(s.writable);
    }
    /** Takes a key. The voices of others are heard with it at once; the player's own uses it when they had time to get it too. */
    async key(w, now) {
        if (!globalThis.crypto?.subtle)
            return; // a page without https: it has no microphone either, and hears nobody
        const epoch = w.epoch ?? 0;
        if (this.newest?.epoch === epoch)
            return;
        const k = { epoch, everyone: await imported(w.everyone), team: w.team ? await imported(w.team) : undefined };
        for (const old of this.local.keys.keys())
            if (old >> 1 !== ((epoch - 1) & 255))
                this.local.keys.delete(old); // the last one stays, for who still talks with it
        const at = (epoch & 255) << 1;
        this.local.keys.set(at, k.everyone);
        if (k.team)
            this.local.keys.set(at | 1, k.team);
        this.newest = k;
        clearTimeout(this.settle);
        if (now)
            this.choose();
        else
            this.settle = setTimeout(() => this.choose(), settleMs);
        this.tell();
    }
    reach(r) {
        this.kind = r;
        this.choose();
    }
    choose() {
        const k = this.newest;
        if (!k)
            return;
        const team = this.kind === "team" && k.team !== undefined;
        this.local.use = { at: ((k.epoch & 255) << 1) | (team ? 1 : 0), key: team ? k.team : k.everyone };
        this.tell();
    }
    tell() {
        this.worker?.postMessage({ keys: this.local.keys, use: this.local.use });
    }
    close() {
        clearTimeout(this.settle);
        this.worker?.terminate();
    }
}
function imported(base64) {
    return crypto.subtle.importKey("raw", Uint8Array.from(atob(base64), (c) => c.charCodeAt(0)), "AES-GCM", false, ["encrypt", "decrypt"]);
}
