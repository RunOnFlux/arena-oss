#nullable enable
using System;
using System.Collections.Generic;
using System.Linq;

namespace FluxArena
{
    /// <summary>One way to reach a port of the match (docs/transports.md).</summary>
    public sealed class Transport
    {
        /// <summary>"tcp-tls", which Connection uses; "udp", for the game's own protocol; "webtransport" and "ws", for browsers.</summary>
        public string Type { get; }
        public string Url { get; }
        public string Host { get; }
        public int Port { get; }

        /// <summary>The SHA-256 of the server's certificate in hex, and of its next one around a rotation: either is right.</summary>
        public string CertSha256 { get; }
        public string NextCertSha256 { get; }

        internal Transport(JsonValue v)
        {
            Type = v.Str("type");
            Url = v.Str("url");
            Host = v.Str("host");
            Port = v.Int("port");
            CertSha256 = v.Str("certSha256");
            NextCertSha256 = v.Str("nextCertSha256");
        }
    }

    /// <summary>One public port of the match, with the build's name and protocol for it, such as query and udp.</summary>
    public sealed class MatchPort
    {
        public string Name { get; }
        public string Host { get; }
        public int Port { get; }
        public string Protocol { get; }
        public IReadOnlyList<Transport> Transports { get; }

        internal MatchPort(JsonValue v)
        {
            Name = v.Str("name");
            Host = v.Str("host");
            Port = v.Int("port");
            Protocol = v.Str("protocol");
            Transports = Api.List(v["transports"], t => new Transport(t));
        }
    }

    /// <summary>Where the match runs and this ticket's players' seats (docs/player-flow.md, step 3).</summary>
    public sealed class Assignment
    {
        private readonly Dictionary<string, string> seats;

        public string MatchId { get; }
        public string Region { get; }

        /// <summary>The ways to the match's first port, best first.</summary>
        public IReadOnlyList<Transport> Transports { get; }

        /// <summary>All the match's ports, in the build's order.</summary>
        public IReadOnlyList<MatchPort> Ports { get; }

        /// <summary>When the match must have ended.</summary>
        public DateTimeOffset? ExpiresAt { get; }

        /// <summary>The whole assignment as the API wrote it, for fields this class does not have.</summary>
        public JsonValue Json { get; }

        private Assignment(JsonValue v, IReadOnlyList<Transport> transports)
        {
            Json = v;
            MatchId = v.Str("matchId");
            Region = v.Str("region");
            Transports = transports;
            Ports = Api.List(v["ports"], p => new MatchPort(p));
            ExpiresAt = Api.Time(v["expiresAt"]);
            seats = new Dictionary<string, string>();
            foreach (var s in v["seats"].Items) seats[s.Str("playerId")] = s.Str("joinToken");
        }

        internal Assignment(JsonValue v) : this(v, Api.List(v["transports"], t => new Transport(t)))
        {
        }

        /// <summary>The player's join token, which shows the game server their seat, or null. It is a secret of the player's.</summary>
        public string? Seat(string playerId) => seats.TryGetValue(playerId, out var token) && token != "" ? token : null;

        /// <summary>
        /// The way of a type to the match's first port, or null. For a game with its own protocol: Find("udp") has the Host and Port
        /// to send to, and Seat the join token to show there.
        /// </summary>
        public Transport? Find(string type) => Transports.FirstOrDefault(t => t.Type == type);

        /// <summary>
        /// The assignment with the ways to the match's port of that name, for a match with several: Connection then goes there. It
        /// never goes to another port of the match by itself. Throws ConnectException no_port.
        /// </summary>
        public Assignment OnPort(string name)
        {
            var port = Ports.FirstOrDefault(p => p.Name == name) ?? throw new ConnectException("no_port", $"match {MatchId} has no port named {name}");
            return new Assignment(Json, port.Transports);
        }
    }
}
