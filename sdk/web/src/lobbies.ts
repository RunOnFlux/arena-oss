// Lobbies: rooms players open, find and start themselves (arena plan P2.3 T16; docs/web-sdk.md › Lobbies). A module of its
// own, "@fluxarena/sdk/lobbies", so a game that only queues does not load it.
import { ArenaError, type Assignment } from "./matchmaking.js";
import { call, passing, query, sleep, type PlayerConfig } from "./http.js";

/** Who may join: anyone, who knows the password, or who was invited (such a lobby is not listed). */
export type Access = "public" | "password" | "private";

export type LobbyState = "open" | "starting" | "started" | "closed";

export interface LobbyMember {
  playerId: string;
  /** False while the seat is only reserved, for 30 s. A start takes confirmed players only. */
  confirmed: boolean;
  team?: number;
  attrs?: Record<string, unknown>;
}

export interface Lobby {
  lobbyId: string;
  /** A player wrote it: show it as text. */
  name: string;
  /** Empty when the game's own backend opened it. */
  ownerPlayerId: string;
  access: Access;
  state: LobbyState;
  mode: string;
  region: string;
  maxPlayers: number;
  members: LobbyMember[];
  metadata: Record<string, unknown>;
  /** Once started, for a player with a seat in the match: pass it to `join` or `connect`. */
  assignment?: Assignment;
  /** Why the last start got no server, such as `no_ready_server`: the owner may start again. */
  startError?: string;
  /** Whom the owner invited; only the owner sees them. */
  invited: string[];
}

/** What a game says about the player who opens or joins: their attributes, and latencies to regions in ms. */
export interface PlayerFacts {
  attrs?: Record<string, unknown>;
  latenciesMs?: Record<string, number>;
}

export interface NewLobby extends PlayerFacts {
  name: string;
  maxPlayers: number;
  /** `public` by default. */
  access?: Access;
  /** For `password`. */
  password?: string;
  mode?: string;
  /** Where the match is to run; left out, the platform chooses from the players' latencies. */
  region?: string;
  /** Free fields, which `list` can filter on. */
  metadata?: Record<string, unknown>;
  /** Whom voice and text reach in the match; both off by default. */
  comms?: { voice?: "off" | "team" | "all"; text?: "off" | "team" | "all" };
}

export interface LobbiesConfig extends PlayerConfig {
  /** Between two reads of a lobby while waiting; 2000 ms by default. */
  pollMs?: number;
}

export interface LobbyWait {
  /** Each change of the lobby, the first read included: who is in it, its fields, a start that failed (`startError`). */
  onchange?: (lobby: Lobby) => void;
  /** Stops the wait: it rejects with the signal's reason. The player stays in the lobby: call `leave` too. */
  signal?: AbortSignal;
}

type Wire = Partial<Omit<Lobby, "access" | "state" | "members">> & { lobbyId: string; access?: string; state?: string; members?: (Partial<LobbyMember> & { playerId: string })[] };

const pollDefault = 2000;
const beatEvery = 20_000; // a lobby closes a minute after its owner's last heartbeat
const patience = 60_000; // how long reads may fail before the wait does

export class Lobbies {
  constructor(private readonly cfg: LobbiesConfig) {}

  /** Open lobbies that are listed, 50 at a time. `filter` compares metadata: `{ map: "docks" }`. */
  async list(options: { mode?: string; region?: string; filter?: Record<string, string | number | boolean>; next?: string } = {}): Promise<{ lobbies: Lobby[]; next?: string }> {
    const filter = Object.entries(options.filter ?? {}).map(([k, v]) => `${k}=${v}`);
    const q = query({ mode: options.mode, region: options.region, filter, pageToken: options.next });
    const p = await call<{ lobbies?: Wire[]; nextPageToken?: string }>(this.cfg, "GET", `/v1/lobbies${q}`);
    return { lobbies: (p.lobbies ?? []).map(lobby), next: p.nextPageToken || undefined };
  }

  /** Opens a lobby with the player in it. Then call `wait`, which also keeps it open. */
  async create(l: NewLobby): Promise<Lobby> {
    const { access, comms, ...rest } = l;
    const reach = (r?: string) => `MATCH_REACH_${(r ?? "off").toUpperCase()}`;
    return this.read("POST", "", {
      ...rest,
      access: `ACCESS_${(access ?? "public").toUpperCase()}`,
      comms: comms && { voice: reach(comms.voice), text: reach(comms.text) },
    });
  }

  async get(lobbyId: string): Promise<Lobby> {
    return this.read("GET", id(lobbyId));
  }

  /**
   * Takes a seat. With `reserve` it is only held for 30 s, while the game loads: call `confirm`. A lobby whose match already
   * runs answers `started` with the assignment at once.
   */
  async join(lobbyId: string, options: PlayerFacts & { password?: string; team?: number; reserve?: boolean } = {}): Promise<Lobby> {
    const { reserve, ...body } = options;
    const l = await this.read("POST", `${id(lobbyId)}/join`, body);
    return reserve || l.state === "started" ? l : this.confirm(lobbyId);
  }

  async confirm(lobbyId: string): Promise<Lobby> {
    return this.read("POST", `${id(lobbyId)}/confirm`, {});
  }

  /** Gives up the player's seat. The owner leaving closes the lobby. */
  async leave(lobbyId: string): Promise<void> {
    await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/leave`, {});
  }

  /** Lets players join a private lobby; the owner's call. */
  async invite(lobbyId: string, playerIds: string[]): Promise<void> {
    await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/invites`, { playerIds });
  }

  /** Replaces the lobby's metadata; the owner's call. */
  async setMetadata(lobbyId: string, metadata: Record<string, unknown>): Promise<void> {
    await this.beat(lobbyId, metadata);
  }

  /**
   * Gets a server for the confirmed players; the owner's call. `config` reaches the game with the match. The lobby may still
   * be `starting` in the answer: `wait` tells everyone in it when the match runs.
   */
  async start(lobbyId: string, config?: Record<string, unknown>): Promise<Lobby> {
    return this.read("POST", `${id(lobbyId)}/start`, { config });
  }

  /**
   * Reads the lobby until its match runs, and resolves with it and its assignment. For the owner it also keeps the lobby open:
   * one whose owner is not heard of for a minute closes. Rejects with ArenaError `lobby_closed` when it closed, `not_found`
   * when it is gone, and `lobby_no_seat` when the player has no seat in it (any more).
   */
  async wait(lobbyId: string, on: LobbyWait = {}): Promise<Lobby> {
    let last = "";
    let beaten = -Infinity;
    let failing = 0; // since when
    for (;;) {
      on.signal?.throwIfAborted();
      let l: Lobby | undefined;
      try {
        l = await this.get(lobbyId);
        if (l.ownerPlayerId === this.cfg.playerId && l.state !== "started" && l.state !== "closed" && Date.now() - beaten >= beatEvery) {
          await this.beat(lobbyId);
          beaten = Date.now();
        }
        failing = 0;
      } catch (e) {
        if (!passing(e)) throw e;
        failing ||= Date.now();
        if (Date.now() - failing > patience) throw e;
      }
      on.signal?.throwIfAborted();
      if (l) {
        const now = JSON.stringify(l);
        if (now !== last) {
          last = now;
          on.onchange?.(l);
        }
        if (l.state === "closed") throw new ArenaError(0, "lobby_closed", `lobby ${lobbyId} closed`);
        if (l.state === "started" && l.assignment) return l;
        if (!l.members.some((m) => m.playerId === this.cfg.playerId)) {
          throw new ArenaError(0, "lobby_no_seat", `the player has no seat in lobby ${lobbyId}`);
        }
      }
      await sleep(this.cfg.pollMs ?? pollDefault, on.signal);
    }
  }

  private async beat(lobbyId: string, metadata?: Record<string, unknown>): Promise<void> {
    await call(this.cfg, "POST", `/v1/lobbies${id(lobbyId)}/heartbeat`, { metadata });
  }

  private async read(method: string, at: string, body?: unknown): Promise<Lobby> {
    return lobby((await call<{ lobby: Wire }>(this.cfg, method, `/v1/lobbies${at}`, body)).lobby);
  }
}

function id(lobbyId: string): string {
  return `/${encodeURIComponent(lobbyId)}`;
}

function lobby(w: Wire): Lobby {
  return {
    lobbyId: w.lobbyId,
    name: w.name ?? "",
    ownerPlayerId: w.ownerPlayerId ?? "",
    access: (w.access ?? "").replace("ACCESS_", "").toLowerCase() as Access,
    state: (w.state ?? "").replace("LOBBY_STATE_", "").toLowerCase() as LobbyState,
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
