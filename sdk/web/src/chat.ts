// Text chat outside a match (arena plan P2.4 T20-T24; docs/web-sdk.md › Chat): parties, direct messages, and the channels a
// studio's backend puts players in. A module of its own, "@fluxarena/sdk/chat". Text inside a match is voice's.
import { ArenaError } from "./matchmaking.js";
import { call, passing, query, sleep } from "./http.js";
import { Live, type LiveConfig } from "./live.js";

export interface Channel {
  channelId: string;
  /** Players make parties and direct channels; the studio's backend makes guilds and worlds, and names them. */
  kind: "party" | "direct" | "guild" | "world";
  name: string;
  /** A party's owner. */
  ownerId: string;
  memberCount: number;
  /** The newest message's `seq`, 0 without one. */
  lastSeq: number;
  lastMessageAt?: string;
}

export interface Message {
  channelId: string;
  /** The message's number in its channel, from 1. */
  seq: number;
  messageId: string;
  /** Who sent it; empty for the studio's backend. */
  senderId: string;
  /** What a player wrote, after the word filter: show it as text. */
  text: string;
  sentAt: string;
}

export interface ChatConfig extends LiveConfig {
  /** Each new message of the player's channels, their own too: in the order of `seq`, each once. */
  onmessage?: (message: Message) => void;
  /** The player is in a channel now, by themselves or by another. Its earlier messages are `history`'s. */
  onjoined?: (channel: Channel) => void;
  onleft?: (channelId: string) => void;
  /** New messages have ended for good: `replaced` (another tab or device took over), or the game is gone. The calls still work. */
  onclose?: (error: ArenaError) => void;
}

type WireChannel = Partial<Omit<Channel, "kind">> & { channelId: string; kind?: string };
type WireMessage = Partial<Message> & { channelId: string; seq: number };

const missedMax = 200; // who was away longer reads the rest with history
const pollMs = 3000;
const pollSlowest = 30_000;
const triesMax = 3;

export class Chat {
  private readonly seen = new Map<string, number>(); // by channel: the last seq given to the game
  private live?: Live;
  private work: Promise<unknown> = Promise.resolve();
  private started = false;
  private closed = false;
  private poll?: ReturnType<typeof setTimeout>;
  private pollIn = pollMs;
  private news = false; // since the last poll
  private missed = false; // something could not be read

  constructor(private readonly cfg: ChatConfig) {}

  /**
   * Starts listening, and answers the player's channels. Messages from now on come to `onmessage`; it keeps the connection by
   * itself, and reads what came while it was away.
   */
  async start(): Promise<Channel[]> {
    const channels = await this.channels();
    if (this.started || this.closed) return channels;
    this.started = true;
    for (const c of channels) this.seen.set(c.channelId, c.lastSeq);
    this.live = new Live(this.cfg, {
      onevent: (event, data) => this.queue(() => this.event(event, data as WireMessage)),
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
  close(): void {
    this.closed = true;
    clearTimeout(this.poll);
    this.live?.close();
  }

  /** The player's channels. */
  async channels(): Promise<Channel[]> {
    return this.pages(async (pageToken) => {
      const p = await call<{ channels?: WireChannel[]; nextPageToken?: string }>(this.cfg, "GET", `/v1/chat/channels${query({ pageToken })}`);
      return [(p.channels ?? []).map(channel), p.nextPageToken];
    });
  }

  /** Makes a party the player owns, with others in it at once. */
  async createParty(playerIds: string[] = []): Promise<Channel> {
    return this.make("PARTY", playerIds);
  }

  /** The direct channel with another player; the same one each time. */
  async direct(playerId: string): Promise<Channel> {
    return this.make("DIRECT", [playerId]);
  }

  /** Adds players to a party the player owns. */
  async add(channelId: string, playerIds: string[]): Promise<Channel> {
    return channel((await call<{ channel: WireChannel }>(this.cfg, "POST", `${at(channelId)}/members`, { playerIds })).channel);
  }

  /** Takes a player out of a party the player owns. */
  async remove(channelId: string, playerId: string): Promise<void> {
    await call(this.cfg, "DELETE", `${at(channelId)}/members/${encodeURIComponent(playerId)}`);
  }

  async leave(channelId: string): Promise<void> {
    await this.remove(channelId, this.cfg.playerId);
  }

  /** The IDs of who is in a channel. */
  async members(channelId: string): Promise<string[]> {
    return this.pages(async (pageToken) => {
      const p = await call<{ members?: { playerId: string }[]; nextPageToken?: string }>(this.cfg, "GET", `${at(channelId)}/members${query({ pageToken })}`);
      return [(p.members ?? []).map((m) => m.playerId), p.nextPageToken];
    });
  }

  /**
   * Sends a message, and answers it as the others see it. Throws ArenaError `rate_limited` when the player writes too fast and
   * `chat_message_refused` when the game's filter refuses it. A lost network is tried again without doubling the message.
   */
  async send(channelId: string, text: string): Promise<Message> {
    const clientMessageId = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
    for (let n = 1; ; n++) {
      try {
        return message((await call<{ message: WireMessage }>(this.cfg, "POST", `${at(channelId)}/messages`, { text, clientMessageId })).message);
      } catch (e) {
        if (n >= triesMax || !passing(e) || (e instanceof ArenaError && e.status === 429)) throw e;
        await sleep(500 * n);
      }
    }
  }

  /** A page of a channel's messages, oldest first: the newest, or those before a `seq`. */
  async history(channelId: string, before?: number): Promise<{ messages: Message[]; more: boolean }> {
    return this.messages(channelId, { beforeSeq: before });
  }

  /** Reports a message to the studio, with the player's reason. */
  async report(channelId: string, seq: number, reason: string): Promise<void> {
    await call(this.cfg, "POST", "/v1/chat/reports", { channelId, seq, reason });
  }

  private async event(event: string, data: WireMessage): Promise<void> {
    if (event === "chat.message") return this.arrived(message(data));
    if (event === "chat.channel.left") return this.left(data.channelId);
    if (event === "chat.channel.joined" && !this.seen.has(data.channelId)) await this.joined(data.channelId);
  }

  private async arrived(m: Message): Promise<void> {
    const last = this.seen.get(m.channelId);
    if (last === undefined) await this.joined(m.channelId, m.seq - 1);
    else if (m.seq > last + 1) await this.readOn(m.channelId, m.seq);
    this.give(m);
  }

  private async joined(channelId: string, last?: number): Promise<void> {
    let c: Channel;
    try {
      c = channel((await call<{ channel: WireChannel }>(this.cfg, "GET", at(channelId))).channel);
    } catch (e) {
      if (e instanceof ArenaError && (e.status === 404 || e.status === 403)) return; // out again already
      throw e;
    }
    this.seen.set(channelId, last ?? c.lastSeq);
    this.tell(() => this.cfg.onjoined?.(c));
  }

  private left(channelId: string): void {
    if (this.seen.delete(channelId)) this.tell(() => this.cfg.onleft?.(channelId));
  }

  private give(m: Message): void {
    if (this.closed || m.seq <= (this.seen.get(m.channelId) ?? Infinity)) return;
    this.seen.set(m.channelId, m.seq);
    this.news = true;
    this.tell(() => this.cfg.onmessage?.(m));
  }

  /** Calls the game. Its own error is its page's, and stops no message after it. */
  private tell(f: () => void): void {
    if (this.closed) return;
    try {
      f();
    } catch (e) {
      setTimeout(() => {
        throw e;
      });
    }
  }

  /** Reads what a channel has after the last message given. */
  private async readOn(channelId: string, newest: number): Promise<void> {
    let after = Math.max(this.seen.get(channelId) ?? 0, newest - missedMax);
    for (let more = true; more && !this.closed; ) {
      const p = await this.messages(channelId, { afterSeq: after });
      for (const m of p.messages) this.give(m);
      more = p.more && p.messages.length > 0;
      after = p.messages.at(-1)?.seq ?? after;
    }
  }

  private async catchUp(): Promise<void> {
    const now = await this.channels();
    const ids = new Set(now.map((c) => c.channelId));
    for (const known of [...this.seen.keys()]) if (!ids.has(known)) this.left(known);
    for (const c of now) {
      const last = this.seen.get(c.channelId);
      if (last === undefined) {
        this.seen.set(c.channelId, c.lastSeq);
        this.tell(() => this.cfg.onjoined?.(c));
      } else if (c.lastSeq > last) await this.readOn(c.channelId, c.lastSeq);
    }
  }

  /** One thing at a time, so messages keep their order. What fails is made up for by a catch-up. */
  private queue(f: () => Promise<void>): Promise<void> {
    const done = this.work.then(async () => {
      if (this.closed) return;
      try {
        await f();
      } catch {
        this.missed = true;
      }
    });
    this.work = done;
    return done;
  }

  /** While there is no connection, or something could not be read, the same catching up every few seconds. */
  private pollLater(): void {
    if (this.closed) return;
    this.poll = setTimeout(async () => {
      if (!this.live?.ready || this.missed) {
        this.missed = this.news = false;
        await this.queue(() => this.catchUp());
        this.pollIn = this.news ? pollMs : Math.min(this.pollIn * 1.5, pollSlowest);
      } else this.pollIn = pollMs;
      this.pollLater();
    }, this.pollIn);
  }

  private async make(kind: string, playerIds: string[]): Promise<Channel> {
    return channel((await call<{ channel: WireChannel }>(this.cfg, "POST", "/v1/chat/channels", { kind: `CHANNEL_KIND_${kind}`, playerIds })).channel);
  }

  private async messages(channelId: string, which: { afterSeq?: number; beforeSeq?: number }): Promise<{ messages: Message[]; more: boolean }> {
    const p = await call<{ messages?: WireMessage[]; more?: boolean }>(this.cfg, "GET", `${at(channelId)}/messages${query(which)}`);
    return { messages: (p.messages ?? []).map(message), more: p.more ?? false };
  }

  private async pages<T>(page: (token?: string) => Promise<[T[], string | undefined]>): Promise<T[]> {
    const all: T[] = [];
    let next: string | undefined;
    do {
      const [some, token] = await page(next);
      all.push(...some);
      next = token || undefined;
    } while (next);
    return all;
  }
}

function at(channelId: string): string {
  return `/v1/chat/channels/${encodeURIComponent(channelId)}`;
}

function channel(w: WireChannel): Channel {
  return {
    channelId: w.channelId,
    kind: (w.kind ?? "").replace("CHANNEL_KIND_", "").toLowerCase() as Channel["kind"],
    name: w.name ?? "",
    ownerId: w.ownerId ?? "",
    memberCount: w.memberCount ?? 0,
    lastSeq: w.lastSeq ?? 0,
    lastMessageAt: w.lastMessageAt,
  };
}

function message(w: WireMessage): Message {
  return { channelId: w.channelId, seq: w.seq, messageId: w.messageId ?? "", senderId: w.senderId ?? "", text: w.text ?? "", sentAt: w.sentAt ?? "" };
}
