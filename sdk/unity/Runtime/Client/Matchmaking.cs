#nullable enable
using System;
using System.Collections.Generic;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>One option of a queue a game client may show: a mode, a map, a variant.</summary>
    public sealed class QueueOption
    {
        public string Name { get; }

        /// <summary>Who picks the value: "player", each before queueing, or "vote", the match's players once it forms.</summary>
        public string ChosenBy { get; }

        /// <summary>The values the studio allows.</summary>
        public IReadOnlyList<string> Values { get; }

        /// <summary>The value taken when the player picks none, or the vote ends without one.</summary>
        public string? Default { get; }

        internal QueueOption(JsonValue v)
        {
            Name = v.Str("name");
            ChosenBy = v.Str("chosenBy");
            Values = Api.List(v["values"], x => x.Text ?? "");
            Default = v["default"].Text;
        }
    }

    /// <summary>A player of a ticket: the first is the caller.</summary>
    public sealed class TicketPlayer
    {
        public string PlayerId { get; set; } = "";
        public IReadOnlyDictionary<string, object?>? Attrs { get; set; }

        /// <summary>Milliseconds to each region, by its code.</summary>
        public IReadOnlyDictionary<string, double>? LatenciesMs { get; set; }

        /// <summary>The player's picks, by option name.</summary>
        public IReadOnlyDictionary<string, IReadOnlyList<string>>? Options { get; set; }

        public TicketPlayer()
        {
        }

        public TicketPlayer(string playerId) => PlayerId = playerId;

        internal object Wire() => JsonValue.Object(
            ("playerId", PlayerId),
            ("attrs", Attrs),
            ("latenciesMs", LatenciesMs),
            ("options", Options?.ToDictionary(o => o.Key, o => (object?)JsonValue.Object(("values", o.Value)))));
    }

    /// <summary>A ticket's states, as the API writes them. A newer platform may have more.</summary>
    public static class TicketState
    {
        public const string Searching = "TICKET_STATE_SEARCHING";
        public const string Voting = "TICKET_STATE_VOTING";
        public const string MatchFound = "TICKET_STATE_MATCH_FOUND";
        public const string HostAssigned = "TICKET_STATE_HOST_ASSIGNED";
        public const string Cancelled = "TICKET_STATE_CANCELLED";
        public const string Failed = "TICKET_STATE_FAILED";
    }

    public sealed class VoteCount
    {
        public string Value { get; }
        public int Votes { get; }

        internal VoteCount(JsonValue v)
        {
            Value = v.Str("value");
            Votes = v.Int("votes");
        }
    }

    /// <summary>A vote's tally while a ticket is VOTING.</summary>
    public sealed class VoteTally
    {
        private readonly Dictionary<string, List<VoteCount>> options = new Dictionary<string, List<VoteCount>>();

        public DateTimeOffset? ClosesAt { get; }

        /// <summary>How many players vote, and how many have.</summary>
        public int Voters { get; }
        public int Voted { get; }

        internal VoteTally(JsonValue v)
        {
            ClosesAt = Api.Time(v["closesAt"]);
            Voters = v.Int("voters");
            Voted = v.Int("voted");
            foreach (var o in v["options"].Items)
            {
                options[o.Str("name")] = Api.List(o["counts"], c => new VoteCount(c)).OrderByDescending(c => c.Votes).ThenBy(c => c.Value, StringComparer.Ordinal).ToList();
            }
        }

        /// <summary>The names of the options voted on.</summary>
        public IEnumerable<string> Options => options.Keys;

        /// <summary>An option's counts, most votes first; empty when it is not voted on.</summary>
        public IReadOnlyList<VoteCount> Of(string option) => options.TryGetValue(option, out var c) ? c : new List<VoteCount>();
    }

    public sealed class Ticket
    {
        public string TicketId { get; }

        /// <summary>One of TicketState's.</summary>
        public string State { get; }
        public string Reason { get; }

        /// <summary>Where the match runs, once the state is HostAssigned.</summary>
        public Assignment? Assignment { get; }

        /// <summary>How the ticket joined its match: "new", "late_join" (a running one with room) or "rejoin" (the player's own seat again).</summary>
        public string Joined { get; }

        /// <summary>While Voting.</summary>
        public VoteTally? Vote { get; }

        /// <summary>From MatchFound on: the match's decided options.</summary>
        public IReadOnlyDictionary<string, string> Options { get; }

        /// <summary>This ticket's team, in a match with teams.</summary>
        public int? Team { get; }

        internal Ticket(JsonValue v)
        {
            TicketId = v.Str("ticketId");
            State = v.Str("state");
            Reason = v.Str("reason");
            Assignment = v["assignment"].Exists ? new Assignment(v["assignment"]) : null;
            var joined = v.Str("joined");
            Joined = joined == "late_join" || joined == "rejoin" ? joined : "new";
            Vote = v["vote"].Exists ? new VoteTally(v["vote"]) : null;
            Options = v["options"].Fields.ToDictionary(o => o.Key, o => o.Value.Text ?? "");
            Team = v["team"].Exists ? v.Int("team") : (int?)null;
        }
    }

    public sealed class MatchmakingConfig : PlayerConfig
    {
        /// <summary>Between two reads of a ticket while waiting.</summary>
        public TimeSpan Poll { get; set; } = TimeSpan.FromSeconds(1);
    }

    /// <summary>
    /// Matchmaking (docs/player-flow.md, step 2): read a queue's options, queue a ticket with the player's choices, wait for its
    /// match, and vote while it is VOTING. FluxArena shows players nothing: the game draws its own picker and vote.
    /// </summary>
    public sealed class Matchmaking
    {
        private const string Tickets = "/v1/matchmaking/tickets";
        private readonly MatchmakingConfig cfg;

        public Matchmaking(MatchmakingConfig cfg) => this.cfg = cfg;

        /// <summary>The queue's options a client may show; empty when the studio lets players choose none.</summary>
        public async Task<IReadOnlyList<QueueOption>> QueueOptions(string queue, CancellationToken ct = default)
        {
            var r = await Api.Call(cfg, "GET", $"/v1/matchmaking/queues/{Api.Escape(queue)}/options", null, ct).ConfigureAwait(false);
            return Api.List(r["options"], o => new QueueOption(o));
        }

        /// <summary>Queues the player alone, without choices.</summary>
        public Task<Ticket> CreateTicket(string queue, CancellationToken ct = default) =>
            CreateTicket(queue, new[] { new TicketPlayer(cfg.PlayerId) }, ct);

        /// <summary>Queues a ticket; the first player is the caller. Throws ArenaException option_not_allowed or missing_attribute.</summary>
        public Task<Ticket> CreateTicket(string queue, IEnumerable<TicketPlayer> players, CancellationToken ct = default) =>
            Read("POST", Tickets, JsonValue.Object(("queue", queue), ("players", players.Select(p => p.Wire()).ToList())), ct);

        public Task<Ticket> GetTicket(string ticketId, CancellationToken ct = default) => Read("GET", At(ticketId), null, ct);

        public Task CancelTicket(string ticketId, CancellationToken ct = default) => Api.Call(cfg, "DELETE", At(ticketId), null, ct);

        /// <summary>Votes for an option's value while the ticket is VOTING; a second vote replaces the first. Throws vote_closed or vote_not_allowed.</summary>
        public Task<Ticket> Vote(string ticketId, string option, string value, CancellationToken ct = default) =>
            Read("POST", At(ticketId) + "/votes", JsonValue.Object(("option", option), ("value", value)), ct);

        /// <summary>
        /// Reads the ticket until its match has a server, and answers it (HostAssigned). Throws an ArenaException with the ticket's
        /// reason when it is Cancelled or Failed. Cancelling ct stops the wait, not the ticket: call CancelTicket too.
        /// </summary>
        /// <param name="onState">Told each new state of the ticket, the first read included.</param>
        /// <param name="onVote">Told the tally at each read while Voting.</param>
        public async Task<Ticket> Wait(string ticketId, Action<Ticket>? onState = null, Action<VoteTally, Ticket>? onVote = null, CancellationToken ct = default)
        {
            // No ConfigureAwait here: the game is told where it called from, in Unity the main thread.
            var last = "";
            for (;;)
            {
                var t = await GetTicket(ticketId, ct);
                if (t.State != last)
                {
                    last = t.State;
                    onState?.Invoke(t);
                }
                if (t.State == TicketState.Voting && t.Vote != null) onVote?.Invoke(t.Vote, t);
                if (t.State == TicketState.HostAssigned) return t;
                if (t.State == TicketState.Cancelled || t.State == TicketState.Failed)
                {
                    throw new ArenaException(0, t.Reason != "" ? t.Reason : t.State, $"ticket {ticketId} {t.State}{(t.Reason != "" ? ": " + t.Reason : "")}");
                }
                await Task.Delay(cfg.Poll, ct);
            }
        }

        private static string At(string ticketId) => Tickets + "/" + Api.Escape(ticketId);

        private async Task<Ticket> Read(string method, string at, object? body, CancellationToken ct) =>
            new Ticket((await Api.Call(cfg, method, at, body, ct).ConfigureAwait(false))["ticket"]);
    }
}
