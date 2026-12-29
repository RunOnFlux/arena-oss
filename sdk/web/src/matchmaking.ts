// Matchmaking for a game client (arena plan P2.3 T06, D42, D43; lane A's options and votes, P2.3 D35): read the
// queue's options, queue a ticket with the player's choices, wait for its match, vote while it is VOTING, read the
// tally, and learn whether the match is new, one joined in progress (late join) or the player's own given back
// (rejoin). FluxArena shows players nothing: the game draws its own picker and vote screen from these calls.
//
// The calls are the public API's (`/v1/matchmaking/...`), made with the player's access token (a client key reads the
// options too). It polls a ticket until realtime updates exist (P2.1 Q10), behind an API that will not change when
// they come (P2.5 D10).

/** Who picks an option's value: each player before queueing, or the match's players by a vote once it forms. */
export type ChosenBy = "player" | "vote";

/** One option of a queue a game client may show: a mode, a map, a variant. */
export interface QueueOption {
  name: string;
  chosenBy: ChosenBy;
  /** The values the studio allows. */
  values: string[];
  /** The value taken when the player picks none, or the vote ends without one. */
  default?: string;
}

/** A player of a ticket: the first is the caller. `options` are the player's picks, by option name. */
export interface TicketPlayer {
  playerId: string;
  attrs?: Record<string, unknown>;
  latenciesMs?: Record<string, number>;
  options?: Record<string, { values: string[] }>;
}

/** A ticket's state, as the API writes it. */
export type TicketState =
  | "TICKET_STATE_SEARCHING"
  | "TICKET_STATE_VOTING"
  | "TICKET_STATE_MATCH_FOUND"
  | "TICKET_STATE_HOST_ASSIGNED"
  | "TICKET_STATE_CANCELLED"
  | "TICKET_STATE_FAILED";

/** A vote's tally while a ticket is VOTING. */
export interface VoteTally {
  closesAt: string;
  options: { name: string; counts: { value: string; votes: number }[] }[];
  /** How many players vote, and how many have. */
  voters: number;
  voted: number;
}

/** One way to reach a port of the match. */
export interface Transport {
  type: string;
  url?: string;
  host?: string;
  port?: number;
  certSha256?: string;
  nextCertSha256?: string;
}

/** One public port of the match, with the build's name and protocol for it, such as `query` and `udp`. */
export interface MatchPort {
  name: string;
  host?: string;
  port: number;
  protocol?: string;
  transports?: Transport[];
}

/** Where the match runs and this ticket's players' seats (the player-flow guide reads it). */
export interface Assignment {
  matchId: string;
  region?: string;
  /** The ways to the match's first port. */
  transports?: Transport[];
  /** All the match's ports, in the build's order. */
  ports?: MatchPort[];
  seats?: { playerId: string; joinToken: string }[];
  expiresAt?: string;
  [field: string]: unknown;
}

/** How a ticket joined its match: a new match, a running one with room (late join), or the player's own seat again. */
export type Joined = "new" | "late_join" | "rejoin";

export interface Ticket {
  ticketId: string;
  state: TicketState;
  reason?: string;
  assignment?: Assignment;
  /** "late_join" or "rejoin" when the ticket did not open a new match; absent otherwise. */
  joined?: string;
  /** While VOTING. */
  vote?: VoteTally;
  /** From MATCH_FOUND on: the match's decided options, and this ticket's team in a match with teams. */
  options?: Record<string, string>;
  team?: number;
}

/** An API error: the HTTP status and the API's error code (`option_not_allowed`, `vote_closed`, ...). */
export class ArenaError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    /** Of `player_banned`: when the ban ends, in RFC 3339; absent for one without an end. */
    readonly until?: string,
  ) {
    super(message);
    this.name = "ArenaError";
  }
}

export interface MatchmakingConfig {
  /** The FluxArena API's URL. */
  api: string;
  /** The player's access token (or the client key, for queueOptions only), or a function that returns the current one. */
  token: string | (() => string | Promise<string>);
  /** Between two reads of a ticket while waiting; 1000 ms by default, as the sample's page. */
  pollMs?: number;
  /** The fetch to use; the global one by default (tests pass a stand-in). */
  fetch?: typeof fetch;
}

export interface WaitHandlers {
  /** Each new state of the ticket, the first read included. */
  onState?: (ticket: Ticket) => void;
  /** Each read while VOTING: the tally so far. */
  onVote?: (tally: VoteTally, ticket: Ticket) => void;
  /** Stops the wait: it rejects with the signal's reason. */
  signal?: AbortSignal;
}

const pollDefault = 1000;
const final: TicketState[] = ["TICKET_STATE_HOST_ASSIGNED", "TICKET_STATE_CANCELLED", "TICKET_STATE_FAILED"];

export class Matchmaking {
  private readonly cfg: MatchmakingConfig;

  constructor(cfg: MatchmakingConfig) {
    this.cfg = cfg;
  }

  /** The queue's options a client may show; an empty list when the studio lets players choose none. */
  async queueOptions(queue: string): Promise<QueueOption[]> {
    const r = await this.call<{ options?: QueueOption[] }>("GET", `/v1/matchmaking/queues/${encodeURIComponent(queue)}/options`);
    return r.options ?? [];
  }

  /** Queues a ticket; the first player is the caller. Throws ArenaError option_not_allowed or missing_attribute. */
  async createTicket(queue: string, players: TicketPlayer[]): Promise<Ticket> {
    const r = await this.call<{ ticket: Ticket }>("POST", "/v1/matchmaking/tickets", { queue, players });
    return r.ticket;
  }

  async getTicket(ticketId: string): Promise<Ticket> {
    const r = await this.call<{ ticket: Ticket }>("GET", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}`);
    return r.ticket;
  }

  async cancelTicket(ticketId: string): Promise<void> {
    await this.call("DELETE", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}`);
  }

  /** Votes value for option while the ticket is VOTING; a second vote replaces the first. Throws vote_closed or vote_not_allowed. */
  async vote(ticketId: string, option: string, value: string): Promise<Ticket> {
    const r = await this.call<{ ticket: Ticket }>("POST", `/v1/matchmaking/tickets/${encodeURIComponent(ticketId)}/votes`, { option, value });
    return r.ticket;
  }

  /**
   * Reads the ticket until its match has a server, and resolves with it (HOST_ASSIGNED); rejects with an ArenaError
   * of the ticket's reason when it is CANCELLED or FAILED.
   */
  async wait(ticketId: string, on: WaitHandlers = {}): Promise<Ticket> {
    let last: TicketState | undefined;
    for (;;) {
      on.signal?.throwIfAborted();
      const t = await this.getTicket(ticketId);
      if (t.state !== last) {
        last = t.state;
        on.onState?.(t);
      }
      if (t.state === "TICKET_STATE_VOTING" && t.vote) on.onVote?.(t.vote, t);
      if (final.includes(t.state)) {
        if (t.state === "TICKET_STATE_HOST_ASSIGNED") return t;
        throw new ArenaError(0, t.reason || t.state, `ticket ${ticketId} ${t.state}${t.reason ? ": " + t.reason : ""}`);
      }
      await sleep(this.cfg.pollMs ?? pollDefault, on.signal);
    }
  }

  private async call<T>(method: string, path: string, body?: unknown): Promise<T> {
    const token = typeof this.cfg.token === "function" ? await this.cfg.token() : this.cfg.token;
    const headers: Record<string, string> = { Authorization: `Bearer ${token}` };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const f = this.cfg.fetch ?? fetch;
    const r = await f(this.cfg.api.replace(/\/$/, "") + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    let json: Record<string, unknown> = {};
    try {
      json = text ? JSON.parse(text) : {};
    } catch {
      // not JSON: the status says enough
    }
    if (!r.ok) {
      const code = typeof json.code === "string" ? json.code : String(r.status);
      const message = typeof json.message === "string" ? json.message : `${method} ${path}: ${r.status}`;
      throw new ArenaError(r.status, code, message, typeof json.until === "string" ? json.until : undefined);
    }
    return json as T;
  }
}

/** How the ticket joined its match. */
export function joined(t: Ticket): Joined {
  return t.joined === "late_join" || t.joined === "rejoin" ? t.joined : "new";
}

/** An option's counts in a tally, most votes first (ties by value), or an empty list when the option is not voted on. */
export function tally(v: VoteTally, option: string): { value: string; votes: number }[] {
  const o = v.options.find((x) => x.name === option);
  if (!o) return [];
  return [...o.counts].sort((a, b) => b.votes - a.votes || a.value.localeCompare(b.value));
}

/** The options a picker shows (chosen by the player), and those its vote screen shows (chosen by a vote). */
export function byChooser(options: QueueOption[]): { player: QueueOption[]; vote: QueueOption[] } {
  return { player: options.filter((o) => o.chosenBy === "player"), vote: options.filter((o) => o.chosenBy === "vote") };
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(resolve, ms);
    signal?.addEventListener(
      "abort",
      () => {
        clearTimeout(t);
        reject(signal.reason);
      },
      { once: true },
    );
  });
}
