#nullable enable
using System;
using System.Collections.Generic;
using System.Linq;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    public sealed class Channel
    {
        public string ChannelId { get; }

        /// <summary>"party" and "direct", which players make; "guild" and "world", which the studio's backend makes and names.</summary>
        public string Kind { get; }
        public string Name { get; }

        /// <summary>A party's owner.</summary>
        public string OwnerId { get; }
        public int MemberCount { get; }

        /// <summary>The newest message's Seq, 0 without one.</summary>
        public long LastSeq { get; }
        public DateTimeOffset? LastMessageAt { get; }

        internal Channel(JsonValue v)
        {
            ChannelId = v.Str("channelId");
            Kind = Api.Word(v.Str("kind"), "CHANNEL_KIND_");
            Name = v.Str("name");
            OwnerId = v.Str("ownerId");
            MemberCount = v.Int("memberCount");
            LastSeq = v.Long("lastSeq");
            LastMessageAt = Api.Time(v["lastMessageAt"]);
        }
    }

    public sealed class ChatMessage
    {
        public string ChannelId { get; }

        /// <summary>The message's number in its channel, from 1.</summary>
        public long Seq { get; }
        public string MessageId { get; }

        /// <summary>Who sent it; empty for the studio's backend.</summary>
        public string SenderId { get; }

        /// <summary>What a player wrote, after the word filter: show it as plain text, without rich text tags.</summary>
        public string Text { get; }
        public DateTimeOffset? SentAt { get; }

        internal ChatMessage(JsonValue v)
        {
            ChannelId = v.Str("channelId");
            Seq = v.Long("seq");
            MessageId = v.Str("messageId");
            SenderId = v.Str("senderId");
            Text = v.Str("text");
            SentAt = Api.Time(v["sentAt"]);
        }
    }

    public sealed class MessagePage
    {
        /// <summary>Oldest first.</summary>
        public IReadOnlyList<ChatMessage> Messages { get; }

        /// <summary>Whether there are more in the direction read.</summary>
        public bool More { get; }

        internal MessagePage(JsonValue v)
        {
            Messages = Api.List(v["messages"], m => new ChatMessage(m));
            More = v["more"].IsTrue;
        }
    }

    public sealed class ChatConfig : PlayerConfig
    {
        /// <summary>Each new message of the player's channels, their own too: in the order of Seq, each once.</summary>
        public Action<ChatMessage>? OnMessage { get; set; }

        /// <summary>The player is in a channel now, by themselves or by another. Its earlier messages are History's.</summary>
        public Action<Channel>? OnJoined { get; set; }

        /// <summary>The player is out of the channel of this ID.</summary>
        public Action<string>? OnLeft { get; set; }

        /// <summary>New messages have ended for good: replaced (another device took over), or the game is gone. The calls still work.</summary>
        public Action<ArenaException>? OnClose { get; set; }

        internal LiveSystem System { get; set; } = new LiveSystem();
    }

    /// <summary>
    /// Text chat outside a match (docs/web-sdk.md, Chat): parties, direct messages, and the channels a studio's backend puts players
    /// in. The callbacks are called where Start was: in Unity on the main thread.
    /// </summary>
    public sealed class Chat : IDisposable
    {
        private const int MissedMost = 200; // who was away longer reads the rest with History
        private const double PollMs = 3000;
        private const double PollSlowestMs = 30_000;
        private const int Tries = 3;

        private readonly ChatConfig cfg;
        private readonly CancellationTokenSource stop = new CancellationTokenSource();
        private readonly object gate = new object();
        private readonly Dictionary<string, long> seen = new Dictionary<string, long>(); // by channel: the last seq given to the game; only the work's
        private Task work = Task.CompletedTask; // guarded by gate
        private Caller? caller;
        private Live? live;
        private volatile bool news; // since the last poll
        private volatile bool missed; // something could not be read

        public Chat(ChatConfig cfg) => this.cfg = cfg;

        private bool Closed => stop.IsCancellationRequested;

        /// <summary>
        /// Starts listening, and answers the player's channels. Messages from now on come to OnMessage; it keeps the connection by
        /// itself, and reads what came while it was away.
        /// </summary>
        public async Task<IReadOnlyList<Channel>> Start(CancellationToken ct = default)
        {
            var mine = new Caller();
            var channels = await Channels(ct).ConfigureAwait(false);
            lock (gate)
            {
                if (caller != null || Closed) return channels;
                caller = mine;
                foreach (var c in channels) seen[c.ChannelId] = c.LastSeq;
                live = new Live(cfg, cfg.System, (name, data) => Queue(() => Event(name, data)), () => Queue(CatchUp), End);
            }
            _ = live.Run();
            _ = Poll();
            return channels;
        }

        /// <summary>Stops listening. No callback is called any more.</summary>
        public void Close()
        {
            stop.Cancel();
            live?.Close();
        }

        public void Dispose() => Close();

        /// <summary>The player's channels.</summary>
        public Task<IReadOnlyList<Channel>> Channels(CancellationToken ct = default) =>
            Pages("/v1/chat/channels", "channels", c => new Channel(c), ct);

        /// <summary>Makes a party the player owns, with others in it at once.</summary>
        public Task<Channel> CreateParty(IEnumerable<string>? playerIds = null, CancellationToken ct = default) => Make("PARTY", playerIds ?? new string[0], ct);

        /// <summary>The direct channel with another player; the same one each time.</summary>
        public Task<Channel> Direct(string playerId, CancellationToken ct = default) => Make("DIRECT", new[] { playerId }, ct);

        /// <summary>Adds players to a party the player owns.</summary>
        public async Task<Channel> Add(string channelId, IEnumerable<string> playerIds, CancellationToken ct = default) =>
            new Channel((await Api.Call(cfg, "POST", At(channelId) + "/members", JsonValue.Object(("playerIds", playerIds)), ct).ConfigureAwait(false))["channel"]);

        /// <summary>Takes a player out of a party the player owns.</summary>
        public Task Remove(string channelId, string playerId, CancellationToken ct = default) =>
            Api.Call(cfg, "DELETE", $"{At(channelId)}/members/{Api.Escape(playerId)}", null, ct);

        public Task Leave(string channelId, CancellationToken ct = default) => Remove(channelId, cfg.PlayerId, ct);

        /// <summary>The IDs of who is in a channel.</summary>
        public Task<IReadOnlyList<string>> Members(string channelId, CancellationToken ct = default) =>
            Pages(At(channelId) + "/members", "members", m => m.Str("playerId"), ct);

        /// <summary>
        /// Sends a message, and answers it as the others see it. Throws ArenaException rate_limited when the player writes too fast and
        /// chat_message_refused when the game's filter refuses it. A lost network is tried again without doubling the message.
        /// </summary>
        public async Task<ChatMessage> Send(string channelId, string text, CancellationToken ct = default)
        {
            var body = JsonValue.Object(("text", text), ("clientMessageId", Auth.RandomId()));
            for (var n = 1; ; n++)
            {
                try
                {
                    return new ChatMessage((await Api.Call(cfg, "POST", At(channelId) + "/messages", body, ct).ConfigureAwait(false))["message"]);
                }
                catch (Exception e) when (n < Tries && Api.Passing(e) && !(e is ArenaException a && a.Status == 429))
                {
                    await cfg.System.Delay(500 * n, ct).ConfigureAwait(false);
                }
            }
        }

        /// <summary>A page of a channel's messages, oldest first: the newest, or those before a Seq.</summary>
        public Task<MessagePage> History(string channelId, long? before = null, CancellationToken ct = default) =>
            Messages(channelId, "beforeSeq", before, ct);

        /// <summary>Reports a message to the studio, with the player's reason.</summary>
        public Task Report(string channelId, long seq, string reason, CancellationToken ct = default) =>
            Api.Call(cfg, "POST", "/v1/chat/reports", JsonValue.Object(("channelId", channelId), ("seq", seq), ("reason", reason)), ct);

        private void End(ArenaException e)
        {
            var tell = !Closed;
            Close();
            if (tell && cfg.OnClose != null) caller!.Call(() => cfg.OnClose(e));
        }

        private async Task Event(string name, JsonValue data)
        {
            var channelId = data.Str("channelId");
            if (name == "chat.message") await Arrived(new ChatMessage(data)).ConfigureAwait(false);
            if (name == "chat.channel.left") Left(channelId);
            if (name == "chat.channel.joined" && !seen.ContainsKey(channelId)) await Joined(channelId, null).ConfigureAwait(false);
        }

        private async Task Arrived(ChatMessage m)
        {
            if (!seen.TryGetValue(m.ChannelId, out var last)) await Joined(m.ChannelId, m.Seq - 1).ConfigureAwait(false);
            else if (m.Seq > last + 1) await ReadOn(m.ChannelId, m.Seq).ConfigureAwait(false);
            Give(m);
        }

        private async Task Joined(string channelId, long? last)
        {
            Channel c;
            try
            {
                c = new Channel((await Api.Call(cfg, "GET", At(channelId), null, stop.Token).ConfigureAwait(false))["channel"]);
            }
            catch (ArenaException e) when (e.Status == 404 || e.Status == 403)
            {
                return; // out again already
            }
            seen[channelId] = last ?? c.LastSeq;
            Tell(cfg.OnJoined, c);
        }

        private void Left(string channelId)
        {
            if (seen.Remove(channelId)) Tell(cfg.OnLeft, channelId);
        }

        private void Give(ChatMessage m)
        {
            if (Closed || !seen.TryGetValue(m.ChannelId, out var last) || m.Seq <= last) return;
            seen[m.ChannelId] = m.Seq;
            news = true;
            Tell(cfg.OnMessage, m);
        }

        private void Tell<T>(Action<T>? f, T what)
        {
            if (f == null) return;
            caller!.Call(() =>
            {
                if (!Closed) f(what);
            });
        }

        /// <summary>Reads what a channel has after the last message given.</summary>
        private async Task ReadOn(string channelId, long newest)
        {
            seen.TryGetValue(channelId, out var last);
            var after = Math.Max(last, newest - MissedMost);
            for (var more = true; more && !Closed;)
            {
                var p = await Messages(channelId, "afterSeq", after, stop.Token).ConfigureAwait(false);
                foreach (var m in p.Messages) Give(m);
                more = p.More && p.Messages.Count > 0;
                if (more) after = p.Messages[p.Messages.Count - 1].Seq;
            }
        }

        private async Task CatchUp()
        {
            var now = await Channels(stop.Token).ConfigureAwait(false);
            foreach (var known in seen.Keys.Except(now.Select(c => c.ChannelId)).ToList()) Left(known);
            foreach (var c in now)
            {
                if (!seen.TryGetValue(c.ChannelId, out var last))
                {
                    seen[c.ChannelId] = c.LastSeq;
                    Tell(cfg.OnJoined, c);
                }
                else if (c.LastSeq > last)
                {
                    await ReadOn(c.ChannelId, c.LastSeq).ConfigureAwait(false);
                }
            }
        }

        /// <summary>One thing at a time, so messages keep their order. What fails is made up for by a catch-up.</summary>
        private Task Queue(Func<Task> f)
        {
            lock (gate) return work = Next(work, f);
        }

        private async Task Next(Task before, Func<Task> f)
        {
            await before.ConfigureAwait(false);
            if (Closed) return;
            try
            {
                await f().ConfigureAwait(false);
            }
            catch (Exception)
            {
                missed = true;
            }
        }

        /// <summary>While there is no connection, or something could not be read, the same catching up every few seconds.</summary>
        private async Task Poll()
        {
            var ms = PollMs;
            for (;;)
            {
                try
                {
                    await cfg.System.Delay(ms, stop.Token).ConfigureAwait(false);
                }
                catch (OperationCanceledException)
                {
                    return;
                }
                if (live!.Ready && !missed)
                {
                    ms = PollMs;
                    continue;
                }
                missed = news = false;
                await Queue(CatchUp).ConfigureAwait(false);
                ms = news ? PollMs : Math.Min(ms * 1.5, PollSlowestMs);
            }
        }

        private async Task<Channel> Make(string kind, IEnumerable<string> playerIds, CancellationToken ct) =>
            new Channel((await Api.Call(cfg, "POST", "/v1/chat/channels", JsonValue.Object(("kind", "CHANNEL_KIND_" + kind), ("playerIds", playerIds)), ct).ConfigureAwait(false))["channel"]);

        private async Task<MessagePage> Messages(string channelId, string which, long? seq, CancellationToken ct) =>
            new MessagePage(await Api.Call(cfg, "GET", At(channelId) + "/messages" + Api.Query((which, Api.Number(seq))), null, ct).ConfigureAwait(false));

        private async Task<IReadOnlyList<T>> Pages<T>(string at, string field, Func<JsonValue, T> read, CancellationToken ct)
        {
            var all = new List<T>();
            string? next = null;
            do
            {
                var p = await Api.Call(cfg, "GET", at + Api.Query(("pageToken", next)), null, ct).ConfigureAwait(false);
                all.AddRange(Api.List(p[field], read));
                next = p["nextPageToken"].Text;
            }
            while (!string.IsNullOrEmpty(next));
            return all;
        }

        private static string At(string channelId) => "/v1/chat/channels/" + Api.Escape(channelId);
    }
}
