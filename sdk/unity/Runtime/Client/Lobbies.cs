#nullable enable
using System;
using System.Collections.Generic;
using System.Globalization;
using System.Linq;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    public sealed class LobbyMember
    {
        public string PlayerId { get; }

        /// <summary>False while the seat is only reserved, for 30 s. A start takes confirmed players only.</summary>
        public bool Confirmed { get; }
        public int? Team { get; }
        public JsonValue Attrs { get; }

        internal LobbyMember(JsonValue v)
        {
            PlayerId = v.Str("playerId");
            Confirmed = v["confirmed"].IsTrue;
            Team = (int?)v["team"].Number;
            Attrs = v["attrs"];
        }
    }

    public sealed class Lobby
    {
        public string LobbyId { get; }

        /// <summary>A player wrote it: show it as plain text, without rich text tags.</summary>
        public string Name { get; }

        /// <summary>Empty when the game's own backend opened it.</summary>
        public string OwnerPlayerId { get; }

        /// <summary>Who may join: "public" for anyone, "password" for who knows it, "private" for who was invited (not listed).</summary>
        public string Access { get; }

        /// <summary>"open", "starting", "started" or "closed".</summary>
        public string State { get; }
        public string Mode { get; }
        public string Region { get; }
        public int MaxPlayers { get; }
        public IReadOnlyList<LobbyMember> Members { get; }
        public JsonValue Metadata { get; }

        /// <summary>Once started, for a player with a seat in the match: pass it to Connection.Join or Connection.Connect.</summary>
        public Assignment? Assignment { get; }

        /// <summary>Why the last start got no server, such as no_ready_server, else empty: the owner may start again.</summary>
        public string StartError { get; }

        /// <summary>Whom the owner invited; only the owner sees them.</summary>
        public IReadOnlyList<string> Invited { get; }

        /// <summary>All that a game sees, to tell whether something changed.</summary>
        internal string Everything { get; }

        internal Lobby(JsonValue v)
        {
            LobbyId = v.Str("lobbyId");
            Name = v.Str("name");
            OwnerPlayerId = v.Str("ownerPlayerId");
            Access = Api.Word(v.Str("access"), "ACCESS_");
            State = Api.Word(v.Str("state"), "LOBBY_STATE_");
            Mode = v.Str("mode");
            Region = v.Str("region");
            MaxPlayers = v.Int("maxPlayers");
            Members = Api.List(v["members"], m => new LobbyMember(m));
            Metadata = v["metadata"];
            Assignment = v["assignment"].Exists ? new Assignment(v["assignment"]) : null;
            StartError = v.Str("startError");
            Invited = Api.List(v["invited"], i => i.Text ?? "");
            var seen = new[] { "name", "ownerPlayerId", "access", "state", "mode", "region", "maxPlayers", "members", "metadata", "assignment", "startError", "invited" };
            Everything = JsonValue.Write(seen.Select(f => v[f]).ToList());
        }
    }

    public sealed class LobbyPage
    {
        public IReadOnlyList<Lobby> Lobbies { get; }

        /// <summary>Pass it to List for the next lobbies; null at the end.</summary>
        public string? Next { get; }

        internal LobbyPage(JsonValue v)
        {
            Lobbies = Api.List(v["lobbies"], l => new Lobby(l));
            Next = string.IsNullOrEmpty(v["nextPageToken"].Text) ? null : v["nextPageToken"].Text;
        }
    }

    /// <summary>What a game says about the player who opens or joins.</summary>
    public class PlayerFacts
    {
        public IReadOnlyDictionary<string, object?>? Attrs { get; set; }

        /// <summary>Milliseconds to each region, by its code.</summary>
        public IReadOnlyDictionary<string, double>? LatenciesMs { get; set; }
    }

    public sealed class NewLobby : PlayerFacts
    {
        public string Name { get; set; } = "";
        public int MaxPlayers { get; set; }

        /// <summary>"public", "password" or "private".</summary>
        public string Access { get; set; } = "public";

        /// <summary>For "password".</summary>
        public string? Password { get; set; }
        public string? Mode { get; set; }

        /// <summary>Where the match is to run; left out, the platform chooses from the players' latencies.</summary>
        public string? Region { get; set; }

        /// <summary>Free fields, which List can filter on.</summary>
        public IReadOnlyDictionary<string, object?>? Metadata { get; set; }

        /// <summary>Whom voice and text reach in the match: "off", "team" or "all". This SDK carries neither; a browser's may.</summary>
        public string Voice { get; set; } = "off";
        public string Text { get; set; } = "off";
    }

    public sealed class JoinLobby : PlayerFacts
    {
        public string? Password { get; set; }
        public int? Team { get; set; }

        /// <summary>Only holds the seat for 30 s, while the game loads: call Confirm.</summary>
        public bool Reserve { get; set; }
    }

    public sealed class LobbiesConfig : PlayerConfig
    {
        /// <summary>Between two reads of a lobby while waiting.</summary>
        public TimeSpan Poll { get; set; } = TimeSpan.FromSeconds(2);
    }

    /// <summary>Lobbies: rooms players open, find and start themselves (docs/web-sdk.md, Lobbies).</summary>
    public sealed class Lobbies
    {
        private static readonly TimeSpan BeatEvery = TimeSpan.FromSeconds(20); // a lobby closes a minute after its owner's last heartbeat
        private static readonly TimeSpan Patience = TimeSpan.FromSeconds(60); // how long reads may fail before the wait does

        private readonly LobbiesConfig cfg;

        public Lobbies(LobbiesConfig cfg) => this.cfg = cfg;

        /// <summary>Open lobbies that are listed, 50 at a time. filter compares metadata, such as map with docks: a string, a number or a bool each.</summary>
        public async Task<LobbyPage> List(string? mode = null, string? region = null, IReadOnlyDictionary<string, object>? filter = null, string? next = null, CancellationToken ct = default)
        {
            var q = new List<(string, string?)> { ("mode", mode), ("region", region) };
            foreach (var f in filter ?? new Dictionary<string, object>()) q.Add(("filter", f.Key + "=" + (f.Value as string ?? JsonValue.Write(f.Value))));
            q.Add(("pageToken", next));
            return new LobbyPage(await Api.Call(cfg, "GET", "/v1/lobbies" + Api.Query(q.ToArray()), null, ct).ConfigureAwait(false));
        }

        /// <summary>Opens a lobby with the player in it. Then call Wait, which also keeps it open.</summary>
        public Task<Lobby> Create(NewLobby l, CancellationToken ct = default) => Read("POST", "", JsonValue.Object(
            ("name", l.Name),
            ("maxPlayers", l.MaxPlayers),
            ("access", "ACCESS_" + l.Access.ToUpperInvariant()),
            ("password", l.Password),
            ("mode", l.Mode),
            ("region", l.Region),
            ("metadata", l.Metadata),
            ("attrs", l.Attrs),
            ("latenciesMs", l.LatenciesMs),
            ("comms", l.Voice == "off" && l.Text == "off" ? null : JsonValue.Object(("voice", Reach(l.Voice)), ("text", Reach(l.Text))))), ct);

        public Task<Lobby> Get(string lobbyId, CancellationToken ct = default) => Read("GET", At(lobbyId), null, ct);

        /// <summary>Takes a seat. A lobby whose match already runs answers "started" with the assignment at once.</summary>
        public async Task<Lobby> Join(string lobbyId, JoinLobby? how = null, CancellationToken ct = default)
        {
            how ??= new JoinLobby();
            var body = JsonValue.Object(("password", how.Password), ("team", how.Team), ("attrs", how.Attrs), ("latenciesMs", how.LatenciesMs));
            var l = await Read("POST", At(lobbyId) + "/join", body, ct).ConfigureAwait(false);
            return how.Reserve || l.State == "started" ? l : await Confirm(lobbyId, ct).ConfigureAwait(false);
        }

        public Task<Lobby> Confirm(string lobbyId, CancellationToken ct = default) => Read("POST", At(lobbyId) + "/confirm", JsonValue.Object(), ct);

        /// <summary>Gives up the player's seat. The owner leaving closes the lobby.</summary>
        public Task Leave(string lobbyId, CancellationToken ct = default) => Post(lobbyId, "leave", JsonValue.Object(), ct);

        /// <summary>Lets players join a private lobby; the owner's call.</summary>
        public Task Invite(string lobbyId, IEnumerable<string> playerIds, CancellationToken ct = default) =>
            Post(lobbyId, "invites", JsonValue.Object(("playerIds", playerIds)), ct);

        /// <summary>Replaces the lobby's metadata; the owner's call.</summary>
        public Task SetMetadata(string lobbyId, IReadOnlyDictionary<string, object?> metadata, CancellationToken ct = default) => Beat(lobbyId, metadata, ct);

        /// <summary>
        /// Gets a server for the confirmed players; the owner's call. config reaches the game with the match. The lobby may still be
        /// "starting" in the answer: Wait tells everyone in it when the match runs.
        /// </summary>
        public Task<Lobby> Start(string lobbyId, IReadOnlyDictionary<string, object?>? config = null, CancellationToken ct = default) =>
            Read("POST", At(lobbyId) + "/start", JsonValue.Object(("config", config)), ct);

        /// <summary>
        /// Reads the lobby until its match runs, and answers it with its assignment. For the owner it also keeps the lobby open: one
        /// whose owner is not heard of for a minute closes. Throws ArenaException lobby_closed when it closed, not_found when it is
        /// gone, and lobby_no_seat when the player has no seat in it (any more). Cancelling ct stops the wait only: call Leave too.
        /// </summary>
        /// <param name="onChange">Told each change of the lobby, the first read included: who is in it, its fields, a start that failed.</param>
        public async Task<Lobby> Wait(string lobbyId, Action<Lobby>? onChange = null, CancellationToken ct = default)
        {
            // No ConfigureAwait here: the game is told where it called from, in Unity the main thread.
            var last = "";
            DateTimeOffset? beaten = null, failing = null;
            for (;;)
            {
                Lobby? l = null;
                try
                {
                    l = await Get(lobbyId, ct);
                    if (l.OwnerPlayerId == cfg.PlayerId && l.State != "started" && l.State != "closed" && !(DateTimeOffset.UtcNow - beaten < BeatEvery))
                    {
                        await Beat(lobbyId, null, ct);
                        beaten = DateTimeOffset.UtcNow;
                    }
                    failing = null;
                }
                catch (Exception e) when (Api.Passing(e))
                {
                    failing ??= DateTimeOffset.UtcNow;
                    if (DateTimeOffset.UtcNow - failing > Patience) throw;
                }
                ct.ThrowIfCancellationRequested();
                if (l != null)
                {
                    if (l.Everything != last)
                    {
                        last = l.Everything;
                        onChange?.Invoke(l);
                    }
                    if (l.State == "closed") throw new ArenaException(0, "lobby_closed", $"lobby {lobbyId} closed");
                    if (l.State == "started" && l.Assignment != null) return l;
                    if (l.Members.All(m => m.PlayerId != cfg.PlayerId)) throw new ArenaException(0, "lobby_no_seat", $"the player has no seat in lobby {lobbyId}");
                }
                await Task.Delay(cfg.Poll, ct);
            }
        }

        private Task Beat(string lobbyId, IReadOnlyDictionary<string, object?>? metadata, CancellationToken ct) =>
            Post(lobbyId, "heartbeat", JsonValue.Object(("metadata", metadata)), ct);

        private Task Post(string lobbyId, string what, object body, CancellationToken ct) => Api.Call(cfg, "POST", $"/v1/lobbies{At(lobbyId)}/{what}", body, ct);

        private async Task<Lobby> Read(string method, string at, object? body, CancellationToken ct) =>
            new Lobby((await Api.Call(cfg, method, "/v1/lobbies" + at, body, ct).ConfigureAwait(false))["lobby"]);

        private static string At(string lobbyId) => "/" + Api.Escape(lobbyId);

        private static string Reach(string r) => "MATCH_REACH_" + r.ToUpperInvariant();
    }
}
