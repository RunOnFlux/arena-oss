#nullable enable
using System;
using System.Collections.Generic;
using System.IO;
using System.Net.WebSockets;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>What the live connection takes from the system: a test gives it others.</summary>
    internal class LiveSystem
    {
        public virtual DateTimeOffset Now => DateTimeOffset.UtcNow;
        public virtual double Random() => new Random().NextDouble();
        public virtual Task Delay(double ms, CancellationToken ct) => Task.Delay(TimeSpan.FromMilliseconds(ms), ct);
        public virtual ILiveSocket Socket() => new LiveSocket();
    }

    internal interface ILiveSocket : IDisposable
    {
        Task Open(Uri url, CancellationToken ct);
        Task Send(string text, CancellationToken ct);

        /// <summary>The next message, or null once the platform closed the connection.</summary>
        Task<string?> Read(CancellationToken ct);

        int CloseCode { get; }
    }

    internal sealed class LiveSocket : ILiveSocket
    {
        private readonly ClientWebSocket ws = new ClientWebSocket();
        private readonly byte[] part = new byte[4096];

        public int CloseCode => (int)(ws.CloseStatus ?? 0);

        public Task Open(Uri url, CancellationToken ct) => ws.ConnectAsync(url, ct);

        public Task Send(string text, CancellationToken ct) =>
            ws.SendAsync(new ArraySegment<byte>(Encoding.UTF8.GetBytes(text)), WebSocketMessageType.Text, true, ct);

        public async Task<string?> Read(CancellationToken ct)
        {
            using var whole = new MemoryStream();
            for (;;)
            {
                var r = await ws.ReceiveAsync(new ArraySegment<byte>(part), ct).ConfigureAwait(false);
                if (r.MessageType == WebSocketMessageType.Close) return null;
                whole.Write(part, 0, r.Count);
                if (r.EndOfMessage) return Encoding.UTF8.GetString(whole.GetBuffer(), 0, (int)whole.Length);
            }
        }

        public void Dispose() => ws.Dispose();
    }

    /// <summary>
    /// The live connection (docs/web-sdk.md, Chat): one WebSocket on which a player's client hears its events at once. An event may
    /// be lost, so whoever uses it reads what it may have missed at each catch-up, and polls while Ready is false.
    /// </summary>
    internal sealed class Live
    {
        private const double JitterMs = 2000;
        private const double LongestMs = 30_000;
        private const double RenewEarlyMs = 30_000; // Auth has a new token from 60 s before the old one's end
        private const double RenewAgainMs = 15_000;
        private const double FirstSilenceMs = 20_000; // until "ready" says how often the platform pings
        private const double LongestTimerMs = int.MaxValue;

        private static readonly Dictionary<int, (string code, string message)> Ends = new Dictionary<int, (string, string)>
        {
            [4400] = ("bad_message", "the platform did not understand this client"),
            [4403] = ("not_found", "the game was deleted"),
            [4409] = ("replaced", "another device of the player took this connection's place"),
        };

        private readonly PlayerConfig cfg;
        private readonly LiveSystem system;
        private readonly Action<string, JsonValue> onEvent;
        private readonly Action onCatchUp;
        private readonly Action<ArenaException> onEnd;
        private readonly CancellationTokenSource stop = new CancellationTokenSource();
        private volatile bool ready;
        private int failures;

        /// <param name="onCatchUp">Read what may have been missed: the connection is there, or events were lost.</param>
        /// <param name="onEnd">It will not come back by itself: replaced, not_found or bad_message.</param>
        public Live(PlayerConfig cfg, LiveSystem system, Action<string, JsonValue> onEvent, Action onCatchUp, Action<ArenaException> onEnd)
        {
            this.cfg = cfg;
            this.system = system;
            this.onEvent = onEvent;
            this.onCatchUp = onCatchUp;
            this.onEnd = onEnd;
        }

        /// <summary>Whether events come now.</summary>
        public bool Ready => ready;

        public void Close() => stop.Cancel();

        /// <summary>Keeps the connection until Close or its end.</summary>
        public async Task Run()
        {
            while (!stop.IsCancellationRequested)
            {
                var code = await Once().ConfigureAwait(false);
                ready = false;
                if (stop.IsCancellationRequested) return;
                if (Ends.TryGetValue(code, out var end))
                {
                    onEnd(new ArenaException(0, end.code, end.message));
                    return;
                }
                // Another after a while: a random one, so the players of a stopped gateway do not all come at once.
                var n = failures++;
                var ms = system.Random() * Math.Min(JitterMs * Math.Pow(2, n), LongestMs);
                if ((code == 4408 || code == 4401) && n == 0) ms = 0;
                if (code == 4429) ms = 60_000;
                try
                {
                    await system.Delay(ms, stop.Token).ConfigureAwait(false);
                }
                catch (OperationCanceledException)
                {
                    return;
                }
            }
        }

        /// <summary>One connection, from its opening to its end; it answers the close code, or 0.</summary>
        private async Task<int> Once()
        {
            using var over = CancellationTokenSource.CreateLinkedTokenSource(stop.Token);
            CancellationTokenSource? renewal = null;
            var silentMs = FirstSilenceMs;
            try
            {
                var token = await Api.TokenOf(cfg, over.Token).ConfigureAwait(false);
                using var s = system.Socket();
                await Heard(Opened(s, token, over.Token), silentMs, over.Token).ConfigureAwait(false);
                for (;;)
                {
                    var text = await Heard(s.Read(over.Token), silentMs, over.Token).ConfigureAwait(false);
                    if (text == null) return s.CloseCode;
                    JsonValue f;
                    try
                    {
                        f = JsonValue.Parse(text);
                    }
                    catch (FormatException)
                    {
                        continue;
                    }
                    var type = f.Str("type");
                    if (type == "ready")
                    {
                        ready = true;
                        failures = 0;
                        if (f["pingSeconds"].Number > 0) silentMs = Math.Min(f["pingSeconds"].Number!.Value * 3000, LongestTimerMs);
                    }
                    if (type == "ready" || type == "renewed")
                    {
                        renewal?.Cancel();
                        renewal = CancellationTokenSource.CreateLinkedTokenSource(over.Token);
                        if (Api.Time(f["expiresAt"]) is DateTimeOffset end) _ = Renew(s, end, renewal.Token);
                    }
                    if (type == "ready" || type == "resync") onCatchUp();
                    if (type == "event" && f.Str("event") != "") onEvent(f.Str("event"), f["data"]);
                }
            }
            catch (Exception)
            {
                return 0; // no token, no network, silence, or closed
            }
            finally
            {
                over.Cancel();
                renewal?.Dispose();
            }
        }

        private async Task<bool> Opened(ILiveSocket s, string token, CancellationToken ct)
        {
            var ws = cfg.Api.TrimEnd('/');
            if (ws.StartsWith("http", StringComparison.OrdinalIgnoreCase)) ws = "ws" + ws.Substring(4);
            await s.Open(new Uri(ws + "/v1/realtime"), ct).ConfigureAwait(false);
            await s.Send(AuthMessage(token), ct).ConfigureAwait(false);
            return true;
        }

        private static string AuthMessage(string token) => JsonValue.Write(JsonValue.Object(("type", "auth"), ("token", token)));

        /// <summary>Waits for something of the platform's: the connection counts as lost once nothing has come for three pings.</summary>
        private async Task<T> Heard<T>(Task<T> something, double silentMs, CancellationToken ct)
        {
            using var done = CancellationTokenSource.CreateLinkedTokenSource(ct);
            var silence = system.Delay(silentMs, done.Token);
            if (await Task.WhenAny(something, silence).ConfigureAwait(false) != something)
            {
                Api.Forget(something);
                throw new TimeoutException("the platform is silent");
            }
            done.Cancel();
            return await something.ConfigureAwait(false);
        }

        /// <summary>Shows the platform a new token before the one it has ends, which would close the connection with 4401.</summary>
        private async Task Renew(ILiveSocket s, DateTimeOffset end, CancellationToken ct)
        {
            try
            {
                for (;;)
                {
                    var ms = (end - system.Now).TotalMilliseconds - RenewEarlyMs;
                    await system.Delay(Math.Min(Math.Max(ms, RenewAgainMs), LongestTimerMs), ct).ConfigureAwait(false);
                    try
                    {
                        await s.Send(AuthMessage(await Api.TokenOf(cfg, ct).ConfigureAwait(false)), ct).ConfigureAwait(false);
                        return; // "renewed" has the next end
                    }
                    catch (Exception) when (!ct.IsCancellationRequested)
                    {
                        // no token now: once more
                    }
                }
            }
            catch (Exception)
            {
                // the connection is over
            }
        }
    }
}
