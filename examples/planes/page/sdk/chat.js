// Text chat outside a match (arena plan P2.4 T20-T24; docs/web-sdk.md › Chat): parties, direct messages, and the channels a
// studio's backend puts players in. A module of its own, "@fluxarena/sdk/chat". Text inside a match is voice's.
import { ArenaError } from "./matchmaking.js";
import { call, passing, query, sleep } from "./http.js";
import { Live } from "./live.js";
const missedMax = 200; // who was away longer reads the rest with history
const pollMs = 3000;
const pollSlowest = 30_000;
const triesMax = 3;
export class Chat {
    cfg;
    seen = new Map(); // by channel: the last seq given to the game
    live;
    work = Promise.resolve();
    started = false;
    closed = false;
    poll;
    pollIn = pollMs;
    news = false; // since the last poll
    missed = false; // something could not be read
    constructor(cfg) {
        this.cfg = cfg;
    }
    /**
     * Starts listening, and answers the player's channels. Messages from now on come to `onmessage`; it keeps the connection by
     * itself, and reads what came while it was away.
     */
    async start() {
        const channels = await this.channels();
        if (this.started || this.closed)
            return channels;
        this.started = true;
        for (const c of channels)
            this.seen.set(c.channelId, c.lastSeq);
        this.live = new Live(this.cfg, {
            onevent: (event, data) => this.queue(() => this.event(event, data)),
            oncatchup: () => this.queue(() => this.catchUp()),
            onend: (e) => {
                this.close();
                this.cfg.onclose?.(e);
            },
        });
        this.pollLater();
        return channels;
    }
    /** Stops listening. */
    close() {
        this.closed = true;
        clearTimeout(this.poll);
        this.live?.close();
    }
    /** The player's channels. */
    async channels() {
        return this.pages(async (pageToken) => {
            const p = await call(this.cfg, "GET", `/v1/chat/channels${query({ pageToken })}`);
            return [(p.channels ?? []).map(channel), p.nextPageToken];
        });
    }
    /** Makes a party the player owns, with others in it at once. */
    async createParty(playerIds = []) {
        return this.make("PARTY", playerIds);
    }
    /** The direct channel with another player; the same one each time. */
    async direct(playerId) {
        return this.make("DIRECT", [playerId]);
    }
    /** Adds players to a party the player owns. */
    async add(channelId, playerIds) {
        return channel((await call(this.cfg, "POST", `${at(channelId)}/members`, { playerIds })).channel);
    }
    /** Takes a player out of a party the player owns. */
    async remove(channelId, playerId) {
        await call(this.cfg, "DELETE", `${at(channelId)}/members/${encodeURIComponent(playerId)}`);
    }
    async leave(channelId) {
        await this.remove(channelId, this.cfg.playerId);
    }
    /** The IDs of who is in a channel. */
    async members(channelId) {
        return this.pages(async (pageToken) => {
            const p = await call(this.cfg, "GET", `${at(channelId)}/members${query({ pageToken })}`);
            return [(p.members ?? []).map((m) => m.playerId), p.nextPageToken];
        });
    }
    /**
     * Sends a message, and answers it as the others see it. Throws ArenaError `rate_limited` when the player writes too fast and
     * `chat_message_refused` when the game's filter refuses it. A lost network is tried again without doubling the message.
     */
    async send(channelId, text) {
        const clientMessageId = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
        for (let n = 1;; n++) {
            try {
                return message((await call(this.cfg, "POST", `${at(channelId)}/messages`, { text, clientMessageId })).message);
            }
            catch (e) {
                if (n >= triesMax || !passing(e) || (e instanceof ArenaError && e.status === 429))
                    throw e;
                await sleep(500 * n);
            }
        }
    }
    /** A page of a channel's messages, oldest first: the newest, or those before a `seq`. */
    async history(channelId, before) {
        return this.messages(channelId, { beforeSeq: before });
    }
    /** Reports a message to the studio, with the player's reason. */
    async report(channelId, seq, reason) {
        await call(this.cfg, "POST", "/v1/chat/reports", { channelId, seq, reason });
    }
    async event(event, data) {
        if (event === "chat.message")
            return this.arrived(message(data));
        if (event === "chat.channel.left")
            return this.left(data.channelId);
        if (event === "chat.channel.joined" && !this.seen.has(data.channelId))
            await this.joined(data.channelId);
    }
    async arrived(m) {
        const last = this.seen.get(m.channelId);
        if (last === undefined)
            await this.joined(m.channelId, m.seq - 1);
        else if (m.seq > last + 1)
            await this.readOn(m.channelId, m.seq);
        this.give(m);
    }
    async joined(channelId, last) {
        let c;
        try {
            c = channel((await call(this.cfg, "GET", at(channelId))).channel);
        }
        catch (e) {
            if (e instanceof ArenaError && (e.status === 404 || e.status === 403))
                return; // out again already
            throw e;
        }
        this.seen.set(channelId, last ?? c.lastSeq);
        this.tell(() => this.cfg.onjoined?.(c));
    }
    left(channelId) {
        if (this.seen.delete(channelId))
            this.tell(() => this.cfg.onleft?.(channelId));
    }
    give(m) {
        if (this.closed || m.seq <= (this.seen.get(m.channelId) ?? Infinity))
            return;
        this.seen.set(m.channelId, m.seq);
        this.news = true;
        this.tell(() => this.cfg.onmessage?.(m));
    }
    /** Calls the game. Its own error is its page's, and stops no message after it. */
    tell(f) {
        if (this.closed)
            return;
        try {
            f();
        }
        catch (e) {
            setTimeout(() => {
                throw e;
            });
        }
    }
    /** Reads what a channel has after the last message given. */
    async readOn(channelId, newest) {
        let after = Math.max(this.seen.get(channelId) ?? 0, newest - missedMax);
        for (let more = true; more && !this.closed;) {
            const p = await this.messages(channelId, { afterSeq: after });
            for (const m of p.messages)
                this.give(m);
            more = p.more && p.messages.length > 0;
            after = p.messages.at(-1)?.seq ?? after;
        }
    }
    async catchUp() {
        const now = await this.channels();
        const ids = new Set(now.map((c) => c.channelId));
        for (const known of [...this.seen.keys()])
            if (!ids.has(known))
                this.left(known);
        for (const c of now) {
            const last = this.seen.get(c.channelId);
            if (last === undefined) {
                this.seen.set(c.channelId, c.lastSeq);
                this.tell(() => this.cfg.onjoined?.(c));
            }
            else if (c.lastSeq > last)
                await this.readOn(c.channelId, c.lastSeq);
        }
    }
    /** One thing at a time, so messages keep their order. What fails is made up for by a catch-up. */
    queue(f) {
        const done = this.work.then(async () => {
            if (this.closed)
                return;
            try {
                await f();
            }
            catch {
                this.missed = true;
            }
        });
        this.work = done;
        return done;
    }
    /** While there is no connection, or something could not be read, the same catching up every few seconds. */
    pollLater() {
        if (this.closed)
            return;
        this.poll = setTimeout(async () => {
            if (!this.live?.ready || this.missed) {
                this.missed = this.news = false;
                await this.queue(() => this.catchUp());
                this.pollIn = this.news ? pollMs : Math.min(this.pollIn * 1.5, pollSlowest);
            }
            else
                this.pollIn = pollMs;
            this.pollLater();
        }, this.pollIn);
    }
    async make(kind, playerIds) {
        return channel((await call(this.cfg, "POST", "/v1/chat/channels", { kind: `CHANNEL_KIND_${kind}`, playerIds })).channel);
    }
    async messages(channelId, which) {
        const p = await call(this.cfg, "GET", `${at(channelId)}/messages${query(which)}`);
        return { messages: (p.messages ?? []).map(message), more: p.more ?? false };
    }
    async pages(page) {
        const all = [];
        let next;
        do {
            const [some, token] = await page(next);
            all.push(...some);
            next = token || undefined;
        } while (next);
        return all;
    }
}
function at(channelId) {
    return `/v1/chat/channels/${encodeURIComponent(channelId)}`;
}
function channel(w) {
    return {
        channelId: w.channelId,
        kind: (w.kind ?? "").replace("CHANNEL_KIND_", "").toLowerCase(),
        name: w.name ?? "",
        ownerId: w.ownerId ?? "",
        memberCount: w.memberCount ?? 0,
        lastSeq: w.lastSeq ?? 0,
        lastMessageAt: w.lastMessageAt,
    };
}
function message(w) {
    return { channelId: w.channelId, seq: w.seq, messageId: w.messageId ?? "", senderId: w.senderId ?? "", text: w.text ?? "", sentAt: w.sentAt ?? "" };
}
