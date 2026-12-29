#nullable enable
using System;
using System.Collections.Generic;
using System.Linq;
using System.Net;
using System.Net.Security;
using System.Net.Sockets;
using System.Security.Authentication;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>
    /// Why there is no connection, in Code (docs/errors.md): expired (the assignment has ended: queue again), no_usable_transport
    /// (the build does not offer tcp-tls), no_port (Assignment.OnPort), no_seat, wrong_certificate (what answered is not the match's
    /// server), connect_failed, connection_lost, or the server's reason for refusing the join.
    /// </summary>
    public sealed class ConnectException : Exception
    {
        public string Code { get; }

        public ConnectException(string code, string message, Exception? inner = null) : base(message, inner) => Code = code;
    }

    public sealed class ConnectOptions
    {
        /// <summary>How long connecting may take, and the server's answer to the join.</summary>
        public TimeSpan Timeout { get; set; } = TimeSpan.FromSeconds(5);

        /// <summary>Join: the wait between two tries.</summary>
        public TimeSpan Retry { get; set; } = TimeSpan.FromSeconds(1);

        /// <summary>Join: how many times to try while the server does not have the match yet, or cannot be reached.</summary>
        public int Tries { get; set; } = 10;

        /// <summary>The largest message in bytes, each way: a larger one from the server ends the connection.</summary>
        public int MaxMessage { get; set; } = 64 << 10;

        /// <summary>
        /// How long the server may be silent before the connection counts as lost: a network that is gone says nothing. For a game
        /// whose server sends less often than this, make it longer, or System.Threading.Timeout.InfiniteTimeSpan for no limit.
        /// </summary>
        public TimeSpan Idle { get; set; } = TimeSpan.FromSeconds(10);
    }

    /// <summary>What Connection.Join answers.</summary>
    public sealed class JoinedMatch
    {
        public Connection Connection { get; }

        /// <summary>The server's "joined" message.</summary>
        public JsonValue Joined { get; }

        internal JoinedMatch(Connection connection, JsonValue joined)
        {
            Connection = connection;
            Joined = joined;
        }
    }

    /// <summary>
    /// A connection to the match's server over tcp-tls (docs/transports.md): TLS 1.3 with the server's certificate checked by its
    /// hash, and one text message a line each way. OnMessage and OnClose are called one at a time, where Connect or Join was called:
    /// in Unity on the main thread. Close it when the game leaves the match.
    /// </summary>
    public sealed class Connection : IDisposable
    {
        private const string TcpTls = "tcp-tls";

        // TLS 1.3 alone, as our framework's servers and the Go SDK. .NET Standard 2.1 has the number without the name.
        private const SslProtocols Tls13 = (SslProtocols)12288;

        private const int MostWaiting = 64; // messages, each way
        private const byte LineEnd = (byte)'\n';
        private static readonly TimeSpan WriteWait = TimeSpan.FromSeconds(5); // how long the server may take to accept a message
        private static readonly TimeSpan HangUp = TimeSpan.FromSeconds(5); // how long Close waits for the server to hang up too

        private readonly TcpClient tcp;
        private readonly SslStream tls;
        private readonly ConnectOptions options;
        private readonly Caller caller;
        private readonly TaskCompletionSource<ConnectException> ended = new TaskCompletionSource<ConnectException>(TaskCreationOptions.RunContinuationsAsynchronously);
        private readonly Task reading;

        private readonly object gate = new object(); // guards all below
        private readonly Queue<string> came = new Queue<string>();
        private readonly Queue<byte[]> going = new Queue<byte[]>();
        private readonly SemaphoreSlim room = new SemaphoreSlim(MostWaiting); // in came
        private readonly SemaphoreSlim work = new SemaphoreSlim(0); // for the writer
        private Action<string>? onMessage;
        private Action<ConnectException>? onClose;
        private Func<string, bool>? first; // Join's, until it has its answer
        private ConnectException? lost;
        private bool closed;
        private bool told;

        private Connection(TcpClient tcp, SslStream tls, ConnectOptions options, Caller caller, Func<string, bool>? first)
        {
            this.tcp = tcp;
            this.tls = tls;
            this.options = options;
            this.caller = caller;
            this.first = first;
            reading = Task.Run(Read);
            _ = Task.Run(Write);
        }

        /// <summary>What carries the messages.</summary>
        public string Transport => TcpTls;

        /// <summary>Gets each message. Those that came before it was set are kept until it is.</summary>
        public Action<string>? OnMessage
        {
            get
            {
                lock (gate) return onMessage;
            }
            set
            {
                lock (gate) onMessage = value;
                caller.Call(Give);
            }
        }

        /// <summary>
        /// Told once, with the reason, when the server or the network ended the connection: after the messages that came before, so
        /// set OnMessage too. Not told after Close. To come back, Join again with the same assignment: the seat is kept.
        /// </summary>
        public Action<ConnectException>? OnClose
        {
            get
            {
                lock (gate) return onClose;
            }
            set
            {
                lock (gate) onClose = value;
                caller.Call(Give);
            }
        }

        /// <summary>
        /// Connects. The game's own protocol starts there; Join is for servers that take the join message. ct bounds the connecting
        /// only. Throws ConnectException.
        /// </summary>
        public static Task<Connection> Connect(Assignment assignment, ConnectOptions? options = null, CancellationToken ct = default) =>
            Connect(assignment, options ?? new ConnectOptions(), new Caller(), null, ct);

        /// <summary>
        /// Connects and joins the match with the player's seat, trying again while the server does not have the match yet, cannot
        /// check the seat, or cannot be reached. Joining again with the same assignment is how a player comes back after a lost
        /// connection. Throws ConnectException.
        /// </summary>
        public static async Task<JoinedMatch> Join(Assignment assignment, string playerId, ConnectOptions? options = null, CancellationToken ct = default)
        {
            var o = options ?? new ConnectOptions();
            var caller = new Caller();
            var seat = assignment.Seat(playerId) ?? throw new ConnectException("no_seat", $"match {assignment.MatchId} has no seat for this player");
            var join = JsonValue.Write(JsonValue.Object(("type", "join"), ("matchId", assignment.MatchId), ("playerId", playerId), ("seat", seat)));
            for (var left = o.Tries; ; left--)
            {
                try
                {
                    return await JoinOnce(assignment, join, o, caller, ct).ConfigureAwait(false);
                }
                catch (ConnectException e) when (left > 1 && Again(e.Code))
                {
                    await Task.Delay(o.Retry, ct).ConfigureAwait(false);
                }
            }
        }

        private static bool Again(string code) => code == "no_match" || code == "agent_unavailable" || code == "connect_failed" || code == "connection_lost";

        private static async Task<JoinedMatch> JoinOnce(Assignment assignment, string join, ConnectOptions o, Caller caller, CancellationToken ct)
        {
            var answered = new TaskCompletionSource<JsonValue>(TaskCreationOptions.RunContinuationsAsynchronously);
            var c = await Connect(assignment, o, caller, text =>
            {
                JsonValue m;
                try
                {
                    m = JsonValue.Parse(text);
                }
                catch (FormatException)
                {
                    return false;
                }
                if (m.Str("type") != "joined" && m.Str("type") != "refused") return false; // a state may overtake the answer
                answered.TrySetResult(m);
                return true;
            }, ct).ConfigureAwait(false);
            var joined = false;
            try
            {
                c.Send(join);
                using var stop = CancellationTokenSource.CreateLinkedTokenSource(ct);
                await Task.WhenAny(answered.Task, c.ended.Task, Task.Delay(o.Timeout, stop.Token)).ConfigureAwait(false);
                stop.Cancel();
                if (!answered.Task.IsCompleted)
                {
                    ct.ThrowIfCancellationRequested();
                    var why = c.ended.Task.IsCompleted ? c.ended.Task.Result.Message : "no answer in time";
                    throw new ConnectException("connection_lost", $"match {assignment.MatchId} did not answer the join: {why}");
                }
                var answer = answered.Task.Result;
                if (answer.Str("type") == "refused")
                {
                    var reason = answer.Str("reason");
                    if (reason == "") reason = "refused";
                    throw new ConnectException(reason, $"match {assignment.MatchId} refused the join: {reason}");
                }
                joined = true;
                return new JoinedMatch(c, answer);
            }
            finally
            {
                if (!joined) c.Close();
            }
        }

        private static async Task<Connection> Connect(Assignment assignment, ConnectOptions o, Caller caller, Func<string, bool>? first, CancellationToken ct)
        {
            if (assignment.ExpiresAt <= DateTimeOffset.UtcNow) throw new ConnectException("expired", $"match {assignment.MatchId} has ended");
            ConnectException? failure = null;
            foreach (var t in assignment.Transports.Where(t => t.Type == TcpTls))
            {
                ct.ThrowIfCancellationRequested();
                try
                {
                    return await Dial(t, o, caller, first, ct).ConfigureAwait(false);
                }
                catch (ConnectException e)
                {
                    if (failure?.Code != "wrong_certificate") failure = e;
                }
            }
            if (failure != null) throw new ConnectException(failure.Code, $"match {assignment.MatchId}: {failure.Message}", failure);
            var offered = string.Join(", ", assignment.Transports.Select(t => t.Type));
            throw new ConnectException("no_usable_transport", $"match {assignment.MatchId}: this SDK connects by {TcpTls}, and the build offers {(offered == "" ? "nothing" : offered)}");
        }

        private static async Task<Connection> Dial(Transport to, ConnectOptions o, Caller caller, Func<string, bool>? first, CancellationToken ct)
        {
            var pin = new Pin(to);
            var tcp = IPAddress.TryParse(to.Host, out var ip) ? new TcpClient(ip.AddressFamily) : new TcpClient();
            var connected = false;
            using var stop = CancellationTokenSource.CreateLinkedTokenSource(ct);
            var late = Task.Delay(o.Timeout, stop.Token);
            try
            {
                tcp.NoDelay = true;
                await By(late, tcp.ConnectAsync(to.Host, to.Port), ct).ConfigureAwait(false);
                var tls = new SslStream(tcp.GetStream(), false, pin.Check);
                // No revocation: a slot's certificate has no authority.
                await By(late, tls.AuthenticateAsClientAsync(to.Host, null, Tls13, false), ct).ConfigureAwait(false);
                pin.Confirm(tls);
                connected = true;
                return new Connection(tcp, tls, o, caller, first);
            }
            catch (Exception e) when (!(e is OperationCanceledException && ct.IsCancellationRequested))
            {
                if (pin.Refusal != null) throw new ConnectException("wrong_certificate", pin.Refusal, e);
                throw new ConnectException("connect_failed", (e.InnerException ?? e).Message + OldUnity, e);
            }
            finally
            {
                stop.Cancel();
                if (!connected) tcp.Dispose();
            }
        }

#if UNITY_6000_0_OR_NEWER && !UNITY_6000_6_OR_NEWER
        private const string OldUnity = " (this Unity version has no TLS 1.3, which FluxArena's servers need: use Unity 6.6 or newer)";
#else
        private const string OldUnity = "";
#endif

        /// <summary>Waits for work until late has come. What is left of the work fails once its socket is closed.</summary>
        private static async Task By(Task late, Task work, CancellationToken ct)
        {
            if (await Task.WhenAny(work, late).ConfigureAwait(false) != work)
            {
                Api.Forget(work);
                ct.ThrowIfCancellationRequested();
                throw new TimeoutException("timed out");
            }
            await work.ConfigureAwait(false);
        }

        /// <summary>
        /// The check of the server's certificate: self-signed and without a name, it is the match's when its SHA-256 is one of the
        /// two in the assignment, and good until it expires. No authority is asked, and nothing else makes another one good.
        /// </summary>
        private sealed class Pin
        {
            private readonly string[] pins;
            private bool good;

            public string? Refusal { get; private set; }

            public Pin(Transport t)
            {
                pins = new[] { t.CertSha256, t.NextCertSha256 }.Where(h => h != "").ToArray();
                if (pins.Length == 0) throw new ConnectException("connect_failed", "the assignment has no certificate hash to check the server by");
            }

            /// <summary>A RemoteCertificateValidationCallback.</summary>
            public bool Check(object sender, X509Certificate? certificate, X509Chain? chain, SslPolicyErrors errors)
            {
                Refusal = Wrong(certificate);
                return good = Refusal == null;
            }

            /// <summary>Checks once more, so a runtime that did not ask Check connects to nobody.</summary>
            public void Confirm(SslStream tls)
            {
                Refusal = good ? Wrong(tls.RemoteCertificate) : "the server's certificate was not checked";
                if (Refusal != null) throw new AuthenticationException(Refusal);
            }

            private string? Wrong(X509Certificate? certificate)
            {
                if (certificate == null) return "the server showed no certificate";
                using var sha = SHA256.Create();
                var hash = BitConverter.ToString(sha.ComputeHash(certificate.GetRawCertData())).Replace("-", "");
                if (!pins.Contains(hash, StringComparer.OrdinalIgnoreCase)) return "the server's certificate is not the match's";
                using var parsed = new X509Certificate2(certificate);
                var end = parsed.NotAfter.ToUniversalTime();
                return DateTime.UtcNow > end ? $"the server's certificate expired at {end:u}, by this device's clock" : null;
            }
        }

        /// <summary>
        /// Sends a message, in order; nothing once the connection has ended. Throws ArgumentException for one that holds a line break,
        /// which JSON never does, or is larger than MaxMessage.
        /// </summary>
        public void Send(string message)
        {
            if (message.IndexOf('\n') >= 0) throw new ArgumentException("a message can't hold a line break: write it as JSON");
            var line = Encoding.UTF8.GetBytes(message + "\n");
            if (line.Length - 1 > options.MaxMessage) throw new ArgumentException($"the message is larger than {options.MaxMessage} bytes");
            var full = false;
            lock (gate)
            {
                if (closed || lost != null) return;
                full = going.Count >= MostWaiting;
                if (!full) going.Enqueue(line);
            }
            if (full) Lost("the server reads too slowly");
            else work.Release();
        }

        /// <summary>Sends what waits, then hangs up. It returns at once; OnMessage and OnClose are not called any more.</summary>
        public void Close()
        {
            lock (gate)
            {
                if (closed) return;
                closed = true;
                came.Clear();
            }
            work.Release();
            room.Release();
        }

        public void Dispose() => Close();

        /// <summary>The connection has ended, and not by Close.</summary>
        private void Lost(string why, Exception? inner = null)
        {
            var e = new ConnectException("connection_lost", why, inner);
            lock (gate)
            {
                if (lost != null) return;
                lost = e;
                if (!closed) going.Clear();
            }
            tcp.Close();
            ended.TrySetResult(e);
            work.Release();
            room.Release();
            caller.Call(Give);
        }

        /// <summary>Gives the game what came, and the end after it.</summary>
        private void Give()
        {
            for (;;)
            {
                Action<string>? message;
                Action<ConnectException>? end = null;
                ConnectException? why;
                string? text = null;
                lock (gate)
                {
                    if (closed) return;
                    message = onMessage;
                    why = lost;
                    if (came.Count > 0)
                    {
                        if (message == null) return;
                        text = came.Dequeue();
                    }
                    else
                    {
                        if (why == null || onClose == null || told) return;
                        told = true;
                        end = onClose;
                    }
                }
                if (text == null)
                {
                    end!(why!);
                    return;
                }
                room.Release();
                try
                {
                    message!(text);
                }
                catch
                {
                    caller.Call(Give); // the game's own error stops no message after it
                    throw;
                }
            }
        }

        private async Task Read()
        {
            using var silence = new Timer(_ => Lost("the server was silent too long"));
            var buffer = new byte[Math.Min(4096, options.MaxMessage + 1)];
            var have = 0;
            try
            {
                for (;;)
                {
                    silence.Change(options.Idle, Timeout.InfiniteTimeSpan);
                    var n = await tls.ReadAsync(buffer, have, buffer.Length - have).ConfigureAwait(false);
                    silence.Change(Timeout.InfiniteTimeSpan, Timeout.InfiniteTimeSpan); // a game that is slow to read is no silent server
                    if (n == 0)
                    {
                        Lost("the server hung up");
                        return;
                    }
                    var start = 0;
                    for (var i = have; i < have + n; i++)
                    {
                        if (buffer[i] != LineEnd) continue;
                        await Came(Encoding.UTF8.GetString(buffer, start, i - start)).ConfigureAwait(false);
                        start = i + 1;
                    }
                    have += n - start;
                    Buffer.BlockCopy(buffer, start, buffer, 0, have);
                    if (have < buffer.Length) continue;
                    if (have > options.MaxMessage)
                    {
                        Lost("a message of the server's is too large");
                        return;
                    }
                    Array.Resize(ref buffer, Math.Min(buffer.Length * 2, options.MaxMessage + 1));
                }
            }
            catch (Exception e)
            {
                Lost(e.Message, e);
            }
        }

        /// <summary>A message. It waits while the game has not taken those before it, which slows the server down.</summary>
        private async Task Came(string text)
        {
            if (first != null)
            {
                if (first(text)) first = null;
                return;
            }
            await room.WaitAsync().ConfigureAwait(false);
            lock (gate)
            {
                if (closed || lost != null)
                {
                    room.Release(); // for the next: what still comes is thrown away
                    return;
                }
                came.Enqueue(text);
            }
            caller.Call(Give);
        }

        private async Task Write()
        {
            using var slow = new Timer(_ => Lost("the server reads too slowly"));
            try
            {
                for (;;)
                {
                    await work.WaitAsync().ConfigureAwait(false);
                    byte[]? line;
                    lock (gate)
                    {
                        if (lost != null) return;
                        line = going.Count > 0 ? going.Dequeue() : null;
                        if (line == null && !closed) continue;
                    }
                    slow.Change(WriteWait, Timeout.InfiniteTimeSpan);
                    if (line == null) break;
                    await tls.WriteAsync(line, 0, line.Length).ConfigureAwait(false);
                    slow.Change(Timeout.InfiniteTimeSpan, Timeout.InfiniteTimeSpan);
                }
                // A socket closed with input unread is reset, and the server could lose the last messages: say the end, then read on
                // until the server hangs up too.
                await tls.ShutdownAsync().ConfigureAwait(false);
                await Task.WhenAny(reading, Task.Delay(HangUp)).ConfigureAwait(false);
            }
            catch (Exception e)
            {
                Lost(e.Message, e);
            }
            tcp.Close();
        }
    }
}
