// Voice and text in a match (arena plan P2.4 voice T05; docs/web-sdk.md › Voice): one WebRTC connection to the agent beside
// the game server, which passes each voice on to those who may hear it. Voices are encrypted from player to player: the
// server never has the key. It is a module of its own, "@fluxarena/sdk/voice", so a game without voice does not load it.
import { ArenaError, type Assignment } from "./matchmaking.js";

/** Whom something reaches: the player's own team, everyone in the match, or nobody. */
export type Reach = "off" | "team" | "all";

export interface MatchMessage {
  from: string;
  /** What the player wrote, after the game's word filter: show it as text. */
  text: string;
  /** Only the sender's team reads it. */
  team: boolean;
  at: string;
}

export interface VoiceConfig {
  /** The FluxArena API's URL. */
  api: string;
  /** Where the match runs, as matchmaking or your backend answered it. */
  assignment: Assignment;
  playerId: string;
  /** Always on: the microphone is open until `talk(false)`. By default a player holds a key to talk: call `talk` yourself. */
  open?: boolean;
  /** A message of the match, the player's own too. */
  onmessage?: (message: MatchMessage) => void;
  /** Who is heard now, for a sign beside the name. */
  onspeaking?: (playerIds: string[]) => void;
  /** The game changed whom voice and text reach. */
  onreach?: (reach: { voice: Reach; text: Reach }) => void;
  /** Voice and text ended for good: the match did (`match_ended`), the game took the player out, or it cannot be reached. */
  onclose?: (error: ArenaError) => void;
  fetch?: typeof fetch;
}

type Key = { epoch: number; everyone: CryptoKey; team?: CryptoKey };
type WireKey = { epoch?: number; everyone: string; team?: string };
type WireEvent = { type: string; id?: string; from?: string; text?: string; team?: boolean; at?: string; why?: string; voice?: string; modes?: { voice: Reach; text: Reach } };

const lines = 8; // the most voices heard at once
const renewAt = 0.8; // of a pass's life
const settleMs = 1500; // how long the others get to fetch a new key before voices use it
const quietMs = 400; // a voice is silent this long before its sign goes out
const retryMs = [500, 1000, 2000, 4000, 8000];

/** Joins the voice and text of a match. Throws ArenaError: `comms_off` when the match has neither, `comms_unavailable` when its server cannot. */
export async function joinVoice(cfg: VoiceConfig): Promise<Voice> {
  const v = new Voice(cfg);
  try {
    await v.connect();
  } catch (e) {
    v.close(); // a match without voice leaves nothing behind
    throw e;
  }
  return v;
}

export class Voice {
  reach: { voice: Reach; text: Reach } = { voice: "off", text: "off" };
  private readonly token: string;
  private pc?: RTCPeerConnection;
  private channel?: RTCDataChannel;
  private mic?: RTCRtpSender;
  private track?: MediaStreamTrack;
  private talking: boolean;
  private readonly crypt: Crypt;
  private readonly audio = new Map<string, HTMLAudioElement>(); // by line
  private readonly speaker = new Map<string, string>(); // who has each line
  private readonly heardAt = new Map<string, { sound: number; at: number }>(); // by line: its last packet, and when that was new here
  private readonly muted = new Set<string>();
  private readonly volumes = new Map<string, number>();
  private readonly waiting = new Map<string, { resolve: () => void; reject: (e: ArenaError) => void }>();
  private renewal?: ReturnType<typeof setTimeout>;
  private watch?: ReturnType<typeof setInterval>;
  private speaking = "";
  private closed = false;
  private failures = 0;
  private n = 0;
  private readonly unlock = () => this.audio.forEach((a) => void a.play().catch(() => undefined));

  constructor(private readonly cfg: VoiceConfig) {
    const seat = cfg.assignment.seats?.find((s) => s.playerId === cfg.playerId);
    if (!seat?.joinToken) throw new ArenaError(0, "no_seat", `the assignment has no seat of ${cfg.playerId}`);
    this.token = seat.joinToken;
    this.talking = cfg.open ?? false;
    this.crypt = new Crypt();
    // A browser plays no sound before the player has touched the page.
    globalThis.addEventListener?.("pointerdown", this.unlock);
    globalThis.addEventListener?.("keydown", this.unlock);
  }

  /** @internal */
  async connect(): Promise<void> {
    const pc = new RTCPeerConnection(this.crypt.options());
    try {
      const mic = pc.addTransceiver("audio", { direction: "sendrecv" });
      this.crypt.send(mic.sender);
      for (let i = 1; i < lines; i++) pc.addTransceiver("audio", { direction: "recvonly" });
      pc.ontrack = (e) => this.hear(e);
      const channel = pc.createDataChannel("chat");
      channel.onmessage = (e) => this.event(JSON.parse(e.data as string) as WireEvent);
      await pc.setLocalDescription();
      await gathered(pc);
      const j = await this.call<{ answer: string; voice?: string; text?: string; key: WireKey; expiresAt: string }>("", { offer: pc.localDescription!.sdp });
      if (this.closed) throw new ArenaError(0, "closed", "the voice was closed");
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
      if (this.track) await this.mic.replaceTrack(this.track);
      await opened(pc, channel);
      pc.onconnectionstatechange = () => {
        if (this.pc === pc && ["failed", "disconnected", "closed"].includes(pc.connectionState)) void this.again();
      };
      channel.onclose = () => void (this.pc === pc && this.again());
      this.renewIn(j.expiresAt);
      this.watch ??= setInterval(() => this.signs(), quietMs / 2);
      this.failures = 0;
    } catch (e) {
      pc.close();
      throw e;
    }
    if (this.talking) await this.talk(true);
  }

  /**
   * Opens or closes the microphone: on a key's press and release for push-to-talk. The first time the browser asks the player,
   * and throws `NotAllowedError` if they refuse; they still hear and read the others.
   */
  async talk(on: boolean): Promise<void> {
    this.talking = on;
    if (on && !this.track) {
      const s = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
      this.track = s.getAudioTracks()[0];
      if (this.closed) return this.track?.stop();
      await this.mic?.replaceTrack(this.track ?? null);
    }
    if (this.track) this.track.enabled = this.talking;
    if (this.mic) await active(this.mic, this.talking); // not even silence leaves a closed microphone
  }

  /** Sends a message of the match. Throws ArenaError with why it was refused: `off`, `invalid`, `too_long`, `rate_limited` or `filtered`. */
  say(text: string): Promise<void> {
    return new Promise((resolve, reject) => {
      if (this.channel?.readyState !== "open") return reject(new ArenaError(0, "connection_lost", "the match's text is not connected"));
      const id = String(++this.n);
      this.waiting.set(id, { resolve, reject });
      this.channel.send(JSON.stringify({ id, text }));
    });
  }

  /** Silences a player for this one, their messages too, or hears them again. */
  mute(playerId: string, on = true): void {
    if (on) this.muted.add(playerId);
    else this.muted.delete(playerId);
    this.levels();
  }

  /** How loud a player is, from 0 to 1. */
  volume(playerId: string, level: number): void {
    this.volumes.set(playerId, Math.min(1, Math.max(0, level)));
    this.levels();
  }

  /** Leaves the voice and text, and lets go of the microphone. */
  close(): void {
    this.end();
  }

  private end(error?: ArenaError): void {
    if (this.closed) return;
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
    if (error) this.cfg.onclose?.(error);
  }

  private lost(): void {
    for (const w of this.waiting.values()) w.reject(new ArenaError(0, "connection_lost", "the connection ended before the message was sent"));
    this.waiting.clear();
  }

  private joining = false;
  /** Connects anew after the connection was lost, until the API says the match has none for the player. */
  private async again(): Promise<void> {
    if (this.closed || this.joining) return;
    this.joining = true;
    this.lost();
    clearTimeout(this.renewal);
    for (;;) {
      await new Promise((r) => setTimeout(r, retryMs[Math.min(this.failures, retryMs.length - 1)]! * (0.5 + Math.random() / 2)));
      if (this.closed) break;
      try {
        await this.connect();
        break;
      } catch (e) {
        const final = e instanceof ArenaError && [400, 401, 403, 409].includes(e.status);
        if (final || ++this.failures > retryMs.length) {
          this.end(e instanceof ArenaError ? e : new ArenaError(0, "connection_lost", String(e)));
          break;
        }
      }
    }
    this.joining = false;
  }

  private renewIn(expiresAt: string): void {
    clearTimeout(this.renewal);
    this.renewal = setTimeout(() => void this.renew(), Math.max(0, Date.parse(expiresAt) - Date.now()) * renewAt);
  }

  private async renew(): Promise<void> {
    try {
      const r = await this.call<{ key: WireKey; expiresAt: string }>("/renew", {});
      await this.crypt.key(r.key, false);
      this.renewIn(r.expiresAt);
    } catch (e) {
      if (this.closed) return;
      if (e instanceof ArenaError && e.status === 404) return void this.again();
      this.renewal = setTimeout(() => void this.renew(), retryMs[2]); // the connection's own end decides
    }
  }

  private event(e: WireEvent): void {
    switch (e.type) {
      case "message":
        if (e.id) {
          this.waiting.get(e.id)?.resolve();
          this.waiting.delete(e.id);
        }
        if (e.from && !this.muted.has(e.from)) this.cfg.onmessage?.({ from: e.from, text: e.text ?? "", team: e.team ?? false, at: e.at ?? "" });
        break;
      case "refused":
        if (e.id) {
          this.waiting.get(e.id)?.reject(new ArenaError(0, e.why ?? "refused", `the message was refused: ${e.why}`));
          this.waiting.delete(e.id);
        }
        break;
      case "speaker":
        if (e.voice !== undefined && e.from) this.speaker.set(e.voice, e.from);
        this.levels();
        break;
      case "renew": // everyone is told at once
        clearTimeout(this.renewal);
        this.renewal = setTimeout(() => void this.renew(), (Math.random() * settleMs) / 2);
        break;
      case "modes":
        if (e.modes) this.reached(e.modes);
        break;
    }
  }

  private reached(r: { voice: Reach; text: Reach }): void {
    const changed = r.voice !== this.reach.voice || r.text !== this.reach.text;
    this.reach = { voice: r.voice, text: r.text };
    this.crypt.reach(r.voice);
    if (changed) this.cfg.onreach?.(this.reach);
  }

  private hear(e: RTCTrackEvent): void {
    const mid = e.transceiver.mid ?? "";
    this.crypt.receive(e.receiver);
    const a = this.audio.get(mid) ?? new Audio();
    a.srcObject = new MediaStream([e.track]);
    this.audio.set(mid, a);
    this.levels();
    void a.play().catch(() => undefined); // after the player's next touch
  }

  private levels(): void {
    for (const [mid, a] of this.audio) {
      const who = this.speaker.get(mid) ?? "";
      a.muted = this.muted.has(who);
      a.volume = this.volumes.get(who) ?? 1;
    }
  }

  /** Works out who is heard now, from when each line last had sound. Browsers give that on different clocks, so only a change counts. */
  private signs(): void {
    const now = performance.now();
    for (const t of this.pc?.getTransceivers() ?? []) {
      const sound = t.receiver.getSynchronizationSources()[0]?.timestamp;
      if (t.mid && sound && this.heardAt.get(t.mid)?.sound !== sound) this.heardAt.set(t.mid, { sound, at: now });
    }
    const who = [...this.speaker].filter(([mid]) => now - (this.heardAt.get(mid)?.at ?? -quietMs) < quietMs).map(([, p]) => p);
    const all = [...new Set(who)].filter((p) => !this.muted.has(p)).sort();
    if (all.join("\n") === this.speaking) return;
    this.speaking = all.join("\n");
    this.cfg.onspeaking?.(all);
  }

  private async call<T>(at: string, body: object): Promise<T> {
    const path = `/v1/matches/${encodeURIComponent(this.cfg.assignment.matchId)}/voice${at}`;
    const r = await (this.cfg.fetch ?? fetch)(this.cfg.api.replace(/\/$/, "") + path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ joinToken: this.token, ...body }),
    });
    const json = (await r.json().catch(() => ({}))) as { code?: string; message?: string; until?: string };
    if (!r.ok) throw new ArenaError(r.status, json.code ?? String(r.status), json.message ?? `POST ${path}: ${r.status}`, json.until);
    return json as T;
  }
}

function reachOf(w?: string): Reach {
  const r = (w ?? "").replace("MATCH_REACH_", "").toLowerCase();
  return r === "team" || r === "all" ? r : "off";
}

async function active(s: RTCRtpSender, on: boolean): Promise<void> {
  const p = s.getParameters();
  for (const e of p.encodings ?? []) e.active = on;
  if (p.encodings?.length) await s.setParameters(p).catch(() => undefined);
}

function gathered(pc: RTCPeerConnection): Promise<void> {
  if (pc.iceGatheringState === "complete") return Promise.resolve();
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

function opened(pc: RTCPeerConnection, d: RTCDataChannel): Promise<void> {
  return new Promise((resolve, reject) => {
    const fail = () => reject(new ArenaError(0, "connect_failed", "the match's server cannot be reached for voice: this network may block UDP"));
    const late = setTimeout(fail, 10_000);
    d.onopen = () => {
      clearTimeout(late);
      resolve();
    };
    pc.onconnectionstatechange = () => {
      if (!["failed", "disconnected", "closed"].includes(pc.connectionState)) return; // the match may end meanwhile
      clearTimeout(late);
      fail();
    };
  });
}

// What a voice's packet is: the epoch of its key modulo 256, whose key it is (0 everyone's, 1 the team's), 12 bytes of IV,
// then AES-GCM of the Opus frame. The IV is 8 random bytes of the connection and a count, so none is used twice with a key
// that others encrypt with too.
type Work = { keys: Map<number, CryptoKey>; use?: { at: number; key: CryptoKey }; salt: Uint8Array; n: number };
type Frame = { data: ArrayBuffer };

/** The step each frame goes through. It also runs as text in a worker, so it uses nothing from outside itself. */
function step(w: Work, encrypt: boolean) {
  return async (f: Frame, out: { enqueue(f: Frame): void }): Promise<void> => {
    try {
      if (encrypt) {
        const use = w.use;
        if (!use || !f.data.byteLength) return; // nothing leaves unencrypted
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
      } else {
        const b = new Uint8Array(f.data);
        const key = b.length > 14 ? w.keys.get((b[0]! << 1) | b[1]!) : undefined;
        if (!key) return;
        f.data = await crypto.subtle.decrypt({ name: "AES-GCM", iv: b.slice(2, 14) }, key, b.slice(14));
      }
      out.enqueue(f);
    } catch {
      // not ours to hear, or damaged: silence
    }
  };
}

/** What the worker runs: the same state, told by messages. */
function work(make: typeof step): void {
  const w: Work = { keys: new Map(), salt: crypto.getRandomValues(new Uint8Array(8)), n: 0 };
  const g = globalThis as unknown as { onmessage: unknown; onrtctransform: unknown };
  g.onmessage = (e: MessageEvent<Partial<Work>>) => void Object.assign(w, e.data);
  g.onrtctransform = (e: { transformer: { options: { encrypt: boolean }; readable: ReadableStream; writable: WritableStream } }) => {
    const t = e.transformer;
    void t.readable.pipeThrough(new TransformStream({ transform: make(w, t.options.encrypt) as never })).pipeTo(t.writable);
  };
}

type Streams = { createEncodedStreams?: () => { readable: ReadableStream; writable: WritableStream } };

/** Encrypts and decrypts the voices, in a worker where the browser has RTCRtpScriptTransform, else on the page. */
class Crypt {
  private readonly worker?: Worker;
  private readonly local: Work = { keys: new Map(), salt: crypto.getRandomValues(new Uint8Array(8)), n: 0 };
  private newest?: Key;
  private kind: Reach = "off";
  private settle?: ReturnType<typeof setTimeout>;

  constructor() {
    if ("RTCRtpScriptTransform" in globalThis) {
      const url = URL.createObjectURL(new Blob([`(${work})(${step})`], { type: "text/javascript" }));
      this.worker = new Worker(url);
      URL.revokeObjectURL(url);
    } else if (!("createEncodedStreams" in (globalThis.RTCRtpSender?.prototype ?? {}))) {
      throw new ArenaError(0, "comms_unsupported", "this browser cannot encrypt voices");
    }
  }

  options(): RTCConfiguration {
    return (this.worker ? {} : { encodedInsertableStreams: true }) as RTCConfiguration;
  }

  send(s: RTCRtpSender): void {
    this.attach(s, true);
  }

  receive(r: RTCRtpReceiver): void {
    this.attach(r, false);
  }

  private attach(t: (RTCRtpSender | RTCRtpReceiver) & Streams, encrypt: boolean): void {
    if (this.worker) {
      t.transform = new RTCRtpScriptTransform(this.worker, { encrypt });
      return;
    }
    const s = t.createEncodedStreams!();
    void s.readable.pipeThrough(new TransformStream({ transform: step(this.local, encrypt) as never })).pipeTo(s.writable);
  }

  /** Takes a key. The voices of others are heard with it at once; the player's own uses it when they had time to get it too. */
  async key(w: WireKey, now: boolean): Promise<void> {
    if (!globalThis.crypto?.subtle) return; // a page without https: it has no microphone either, and hears nobody
    const epoch = w.epoch ?? 0;
    if (this.newest?.epoch === epoch) return;
    const k: Key = { epoch, everyone: await imported(w.everyone), team: w.team ? await imported(w.team) : undefined };
    for (const old of this.local.keys.keys()) if (old >> 1 !== ((epoch - 1) & 255)) this.local.keys.delete(old); // the last one stays, for who still talks with it
    const at = (epoch & 255) << 1;
    this.local.keys.set(at, k.everyone);
    if (k.team) this.local.keys.set(at | 1, k.team);
    this.newest = k;
    clearTimeout(this.settle);
    if (now) this.choose();
    else this.settle = setTimeout(() => this.choose(), settleMs);
    this.tell();
  }

  reach(r: Reach): void {
    this.kind = r;
    this.choose();
  }

  private choose(): void {
    const k = this.newest;
    if (!k) return;
    const team = this.kind === "team" && k.team !== undefined;
    this.local.use = { at: ((k.epoch & 255) << 1) | (team ? 1 : 0), key: team ? k.team! : k.everyone };
    this.tell();
  }

  private tell(): void {
    this.worker?.postMessage({ keys: this.local.keys, use: this.local.use });
  }

  close(): void {
    clearTimeout(this.settle);
    this.worker?.terminate();
  }
}

function imported(base64: string): Promise<CryptoKey> {
  return crypto.subtle.importKey("raw", Uint8Array.from(atob(base64), (c) => c.charCodeAt(0)), "AES-GCM", false, ["encrypt", "decrypt"]);
}
