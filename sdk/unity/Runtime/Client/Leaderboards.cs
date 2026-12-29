#nullable enable
using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>A leaderboard and its current season.</summary>
    public sealed class Board
    {
        public string Name { get; }

        /// <summary>Which score is best: "highest", "lowest", or "sum", where a player has the total of all theirs.</summary>
        public string Order { get; }

        /// <summary>"never", "weekly" or "monthly".</summary>
        public string Reset { get; }

        /// <summary>Where scores come from: "match_score", "match_wins", "server", or "player": the players' own devices (Submit), who can fake them.</summary>
        public string Source { get; }

        /// <summary>Counts from 1; each reset starts the next.</summary>
        public int Season { get; }

        /// <summary>When this season ends; null for a board that never resets.</summary>
        public DateTimeOffset? SeasonEndsAt { get; }

        internal Board(JsonValue v)
        {
            Name = v.Str("name");
            Order = Api.Word(v.Str("order"), "LEADERBOARD_ORDER_");
            Reset = Api.Word(v.Str("reset"), "LEADERBOARD_RESET_");
            Source = Api.Word(v.Str("source"), "LEADERBOARD_SOURCE_");
            Season = v.Int("season");
            SeasonEndsAt = Api.Time(v["seasonEndsAt"]);
        }
    }

    /// <summary>A player's place. Equal scores share a rank.</summary>
    public sealed class Rank
    {
        public long Place { get; }
        public string PlayerId { get; }

        /// <summary>What to show, never empty. A player wrote it: show it as plain text, without rich text tags.</summary>
        public string PlayerName { get; }
        public double Score { get; }

        internal Rank(JsonValue v)
        {
            Place = v.Long("rank");
            PlayerId = v.Str("playerId");
            PlayerName = v.Str("playerName");
            Score = v["score"].Number ?? 0;
        }
    }

    public sealed class ScorePage
    {
        public int Season { get; }
        public IReadOnlyList<Rank> Scores { get; }

        /// <summary>Pass it to Top for the next scores; null at the end.</summary>
        public string? Next { get; }

        internal ScorePage(JsonValue v)
        {
            Season = v.Int("season");
            Scores = Api.List(v["scores"], s => new Rank(s));
            Next = v["nextPageToken"].Text;
        }
    }

    public sealed class OwnRank
    {
        public Rank Score { get; }

        /// <summary>The player and the five above and below.</summary>
        public IReadOnlyList<Rank> Around { get; }
        public int Season { get; }

        internal OwnRank(JsonValue v)
        {
            Score = new Rank(v["score"]);
            Around = Api.List(v["around"], s => new Rank(s));
            Season = v.Int("season");
        }
    }

    /// <summary>A finished match, as the game's server named the player in its results.</summary>
    public sealed class FinishedMatch
    {
        public string MatchId { get; }
        public int? Place { get; }
        public double? Score { get; }
        public int? Team { get; }
        public DateTimeOffset? EndedAt { get; }

        internal FinishedMatch(JsonValue v)
        {
            MatchId = v.Str("matchId");
            Place = (int?)v["place"].Number;
            Score = v["score"].Number;
            Team = (int?)v["team"].Number;
            EndedAt = Api.Time(v["endedAt"]);
        }
    }

    public sealed class MatchPage
    {
        public IReadOnlyList<FinishedMatch> Matches { get; }
        public string? Next { get; }

        internal MatchPage(JsonValue v)
        {
            Matches = Api.List(v["matches"], m => new FinishedMatch(m));
            Next = v["nextPageToken"].Text;
        }
    }

    /// <summary>
    /// Leaderboards, a player's name on them, and the matches they finished (docs/web-sdk.md, Leaderboards). The studio makes the
    /// boards; most are filled from the matches' results, which no client can fake.
    /// </summary>
    public sealed class Leaderboards
    {
        private readonly PlayerConfig cfg;

        public Leaderboards(PlayerConfig cfg) => this.cfg = cfg;

        /// <summary>The game's leaderboards, by name.</summary>
        public async Task<IReadOnlyList<Board>> List(CancellationToken ct = default) =>
            Api.List((await Api.Call(cfg, "GET", "/v1/leaderboards", null, ct).ConfigureAwait(false))["leaderboards"], b => new Board(b));

        /// <summary>A board's scores from the first rank, 50 at a time: of this season, or of an earlier one, whose first 100 are kept.</summary>
        public async Task<ScorePage> Top(string board, int? season = null, string? next = null, CancellationToken ct = default) =>
            new ScorePage(await Api.Call(cfg, "GET", Scores(board) + Api.Query(("season", Api.Number(season)), ("pageToken", next)), null, ct).ConfigureAwait(false));

        /// <summary>The player's own rank this season with the five players above and below, or null without a score.</summary>
        public async Task<OwnRank?> Mine(string board, CancellationToken ct = default)
        {
            try
            {
                return new OwnRank(await Api.Call(cfg, "GET", Own(board), null, ct).ConfigureAwait(false));
            }
            catch (ArenaException e) when (e.Status == 404)
            {
                return null;
            }
        }

        /// <summary>
        /// Sends the player's score to a board that takes scores from players' devices, and answers what the board has for them: their
        /// best, or their total. Throws ArenaException leaderboard_source for any other board.
        /// </summary>
        public async Task<double> Submit(string board, double score, CancellationToken ct = default) =>
            (await Api.Call(cfg, "POST", Own(board), JsonValue.Object(("score", score)), ct).ConfigureAwait(false))["score"].Number ?? 0;

        /// <summary>Sets the name others see for the player, up to 32 characters; an empty one removes it.</summary>
        public Task SetName(string name, CancellationToken ct = default) =>
            Api.Call(cfg, "PATCH", Player, JsonValue.Object(("displayName", name)), ct);

        /// <summary>The player's finished matches, newest first, 50 at a time.</summary>
        public async Task<MatchPage> Matches(string? next = null, CancellationToken ct = default) =>
            new MatchPage(await Api.Call(cfg, "GET", Player + "/matches" + Api.Query(("pageToken", next)), null, ct).ConfigureAwait(false));

        private string Player => "/v1/players/" + Api.Escape(cfg.PlayerId);

        private string Own(string board) => Scores(board) + "/" + Api.Escape(cfg.PlayerId);

        private static string Scores(string board) => $"/v1/leaderboards/{Api.Escape(board)}/scores";
    }
}
