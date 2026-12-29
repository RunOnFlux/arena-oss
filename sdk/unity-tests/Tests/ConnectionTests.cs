using System.Net;
using System.Net.Security;
using System.Net.Sockets;
using System.Security.Authentication;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;

namespace FluxArena.Tests;

/// <summary>
/// Connecting by tcp-tls: the cases of the Web SDK's net.test.mjs and the Go SDK's play_test.go and transport_test.go, against a
/// small TLS server. That it plays with our framework's server is ArenaDevTests'.
/// </summary>
public class ConnectionTests
{
    /// <summary>A slot certificate, as docs/transports.md says: ECDSA P-256, self-signed.</summary>
    private static X509Certificate2 Certificate(int fromDays = -1, int toDays = 12)
    {
        using var key = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        return new CertificateRequest("CN=slot", key, HashAlgorithmName.SHA256).CreateSelfSigned(DateTimeOffset.UtcNow.AddDays(fromDays), DateTimeOffset.UtcNow.AddDays(toDays));
    }

    private static string Hash(X509Certificate2 c) => Convert.ToHexString(SHA256.HashData(c.RawData)).ToLowerInvariant();

    /// <summary>One player's connection at the server.</summary>
    private sealed class Peer(SslStream tls, Socket socket)
    {
        private readonly StreamReader lines = new(tls);

        public Task<string?> Read() => lines.ReadLineAsync();
        public Task Write(string text) => tls.WriteAsync(Encoding.UTF8.GetBytes(text)).AsTask();
        public void Drop() => socket.Close(0);
    }

    /// <summary>A server on tcp-tls that does what serve says with each connection, then hangs up.</summary>
    private sealed class Server : IDisposable
    {
        private readonly TcpListener listener = new(IPAddress.Loopback, 0);

        public X509Certificate2 Certificate { get; }
        public int Connections;
        public int Handshakes;

        public Server(Func<Peer, Task> serve, X509Certificate2? certificate = null, SslProtocols protocol = SslProtocols.Tls13)
        {
            Certificate = certificate ?? ConnectionTests.Certificate();
            listener.Start();
            Port = ((IPEndPoint)listener.LocalEndpoint).Port;
            _ = Task.Run(async () =>
            {
                for (;;)
                {
                    var c = await listener.AcceptSocketAsync();
                    Interlocked.Increment(ref Connections);
                    _ = Task.Run(async () =>
                    {
                        using var tls = new SslStream(new NetworkStream(c, true));
                        try
                        {
                            await tls.AuthenticateAsServerAsync(Certificate, false, protocol, false);
                            Interlocked.Increment(ref Handshakes);
                            await serve(new Peer(tls, c));
                            await tls.ShutdownAsync();
                        }
                        catch (Exception e) when (e is IOException or AuthenticationException or ObjectDisposedException)
                        {
                            // the client left
                        }
                    });
                }
            });
        }

        public int Port { get; }

        public string Transport(string? hash = null, string next = "") =>
            $$"""{"type":"tcp-tls","host":"127.0.0.1","port":{{Port}},"certSha256":"{{hash ?? Hash(Certificate)}}","nextCertSha256":"{{next}}"}""";

        public void Dispose() => listener.Dispose();
    }

    private static Assignment To(string transports, string more = "") => new(JsonValue.Parse(
        $$"""{"matchId":"m1","seats":[{"playerId":"p1","joinToken":"seat1"}],"transports":[{{transports}}]{{more}}}"""));

    private static readonly string Zeros = new('0', 64);

    private static ConnectOptions Quick => new() { Timeout = TimeSpan.FromSeconds(3), Retry = TimeSpan.FromMilliseconds(1) };

    private static async Task Refused(string code, Func<Task> connect) => Assert.Equal(code, (await Assert.ThrowsAsync<ConnectException>(connect)).Code);

    /// <summary>A server that takes no message, until the player hangs up.</summary>
    private static async Task Listen(Peer p)
    {
        while (await p.Read() != null)
        {
        }
    }

    [Fact]
    public async Task AnotherCertificateIsRefusedAndJoinDoesNotTryAgain()
    {
        using var s = new Server(Listen);
        await Refused("wrong_certificate", () => Connection.Connect(To(s.Transport(Zeros)), Quick));
        await Refused("wrong_certificate", () => Connection.Join(To(s.Transport(Zeros, Zeros)), "p1", Quick));
        Assert.Equal(2, s.Connections);
    }

    [Fact]
    public async Task EitherHashIsAcceptedAroundARotation_AndTheOldOneAloneIsNotAfterIt()
    {
        using var before = Certificate();
        using var s = new Server(Listen);
        (await Connection.Connect(To(s.Transport(Hash(s.Certificate).ToUpperInvariant(), Zeros)), Quick)).Close();
        (await Connection.Connect(To(s.Transport(Hash(before), next: Hash(s.Certificate))), Quick)).Close();
        await Refused("wrong_certificate", () => Connection.Connect(To(s.Transport(Hash(before))), Quick));
    }

    [Fact]
    public async Task AnExpiredCertificateIsRefusedThoughItsHashIsRight()
    {
        using var s = new Server(Listen, Certificate(-14, -1));
        var e = await Assert.ThrowsAsync<ConnectException>(() => Connection.Connect(To(s.Transport()), Quick));
        Assert.Equal("wrong_certificate", e.Code);
        Assert.Contains("expired", e.Message);
    }

    [Fact]
    public async Task WithoutAHashNobodyIsDialled()
    {
        using var s = new Server(Listen);
        await Refused("connect_failed", () => Connection.Connect(To(s.Transport("")), Quick));
        Assert.Equal(0, s.Connections);
    }

    [Fact]
    public async Task AnOlderTlsIsRefused()
    {
#pragma warning disable CA5398
        using var s = new Server(Listen, protocol: SslProtocols.Tls12);
#pragma warning restore CA5398
        await Refused("connect_failed", () => Connection.Connect(To(s.Transport()), Quick));
        Assert.Equal(0, s.Handshakes);
    }

    [Fact]
    public async Task MessagesAreWholeAndWaitForAHandler()
    {
        var got = new List<string?>();
        using var s = new Server(async p =>
        {
            got.Add(await p.Read());
            await p.Write("{\"h");
            await p.Write("éllo\":1}\ntwo\n\nbig" + new string('x', 60_000));
            await p.Write("\n");
            got.Add(await p.Read());
        });
        var c = await Connection.Connect(To("""{"type":"future","url":"x:"},{"type":"ws","url":"ws://127.0.0.1:1/play"},""" + s.Transport()), Quick);
        Assert.Equal("tcp-tls", c.Transport);
        c.Send("{\"é\":\"hi\"}");
        await Wait.Settle();
        var came = new List<string>();
        c.OnMessage = came.Add;
        await Wait.Until(() => came.Count == 4, "four messages");
        Assert.Equal(["{\"héllo\":1}", "two", ""], came.Take(3));
        Assert.Equal(60_003, came[3].Length);
        Assert.Throws<ArgumentException>(() => c.Send("two\nlines"));
        Assert.Throws<ArgumentException>(() => c.Send(new string('x', 70_000)));
        // What was sent just before Close arrives.
        c.Send("bye");
        c.Close();
        await Wait.Until(() => got.Count == 2, "the last message");
        Assert.Equal(["{\"é\":\"hi\"}", "bye"], got);
    }

    [Fact]
    public async Task TypedErrors_NothingUsable_NothingConnects_AlreadyOver()
    {
        await Refused("no_usable_transport", () => Connection.Connect(To("""{"type":"ws","url":"ws://127.0.0.1:1/play"}"""), Quick));
        using var gone = new Server(Listen);
        gone.Dispose();
        await Refused("connect_failed", () => Connection.Connect(To(gone.Transport()), Quick));
        await Refused("expired", () => Connection.Connect(To(gone.Transport(), ""","expiresAt":"2020-01-01T00:00:00Z" """), Quick));
        // A server that takes the connection and says nothing.
        var silent = new TcpListener(IPAddress.Loopback, 0);
        silent.Start();
        var to = To($$"""{"type":"tcp-tls","host":"127.0.0.1","port":{{((IPEndPoint)silent.LocalEndpoint).Port}},"certSha256":"{{Zeros}}"}""");
        await Refused("connect_failed", () => Connection.Connect(to, new ConnectOptions { Timeout = TimeSpan.FromMilliseconds(100) }));
        using var stop = new CancellationTokenSource(50);
        await Assert.ThrowsAnyAsync<OperationCanceledException>(() => Connection.Connect(to, Quick, stop.Token));
        silent.Stop();
    }

    [Fact]
    public async Task AMatchsOtherPortIsReachedByItsNameAndNeverByItself()
    {
        using var gone = new Server(Listen);
        gone.Dispose();
        using var query = new Server(Listen);
        var a = To(gone.Transport(), $$""","ports":[{"name":"game","port":1,"transports":[{{gone.Transport()}}]},{"name":"query","port":2,"transports":[{{query.Transport()}}]}]""");
        await Refused("connect_failed", () => Connection.Connect(a, Quick));
        Assert.Equal(0, query.Connections);
        (await Connection.Connect(a.OnPort("query"), Quick)).Close();
        Assert.Equal("no_port", Assert.Throws<ConnectException>(() => a.OnPort("voice")).Code);
    }

    [Fact]
    public async Task JoinShowsTheSeatAndTriesAgainUntilTheServerHasTheMatch()
    {
        var asked = new List<string?>();
        using var s = new Server(async p =>
        {
            asked.Add(await p.Read());
            await p.Write("no json\n{\"type\":\"state\"}\n");
            await p.Write(asked.Count < 3 ? "{\"type\":\"refused\",\"reason\":\"no_match\"}\n" : "{\"type\":\"joined\",\"width\":800}\n{\"type\":\"next\"}\n");
            await Listen(p);
        });
        var j = await Connection.Join(To(s.Transport()), "p1", Quick);
        Assert.Equal(800, j.Joined["width"].Number);
        Assert.Equal(3, asked.Count);
        Assert.Equal("""{"type":"join","matchId":"m1","playerId":"p1","seat":"seat1"}""", asked[0]);
        var next = new TaskCompletionSource<string>();
        j.Connection.OnMessage = m => next.TrySetResult(m);
        Assert.Equal("""{"type":"next"}""", await next.Task);
        j.Connection.Close();
    }

    [Fact]
    public async Task ARefusedSeatIsNotTriedAgain_AMatchThatNeverComesEndsTheTries()
    {
        var reason = "bad_signature";
        using var s = new Server(async p =>
        {
            await p.Read();
            await p.Write($"{{\"type\":\"refused\",\"reason\":\"{reason}\"}}\n");
        });
        await Refused("bad_signature", () => Connection.Join(To(s.Transport()), "p1", Quick));
        Assert.Equal(1, s.Connections);
        reason = "no_match";
        var o = Quick;
        o.Tries = 3;
        await Refused("no_match", () => Connection.Join(To(s.Transport()), "p1", o));
        Assert.Equal(4, s.Connections);
        await Refused("no_seat", () => Connection.Join(To(s.Transport()), "p2", Quick));
        using var mute = new Server(async p => await p.Read());
        await Refused("connection_lost", () => Connection.Join(To(mute.Transport()), "p1", o));
        Assert.Equal(3, mute.Connections);
    }

    [Fact]
    public async Task OnCloseIsToldOnceAfterTheLastMessage_AndNotAfterClose()
    {
        using var s = new Server(p => p.Write("{\"type\":\"ended\"}\n"));
        var told = new List<string>();
        var c = await Connection.Connect(To(s.Transport()), Quick);
        await Wait.Settle(); // it has ended before anybody listens
        c.OnClose = e => told.Add(e.Code);
        c.OnMessage = told.Add;
        await Wait.Until(() => told.Count == 2, "the end");
        c.OnClose = e => told.Add("again");
        c.Send("to nobody");
        await Wait.Settle();
        Assert.Equal(["{\"type\":\"ended\"}", "connection_lost"], told);

        told.Clear();
        c = await Connection.Connect(To(s.Transport()), Quick);
        c.OnClose = e => told.Add(e.Code);
        c.Close();
        await Wait.Settle();
        Assert.Empty(told);
    }

    [Fact]
    public async Task ASilentServerACutOneAndOneThatSendsTooMuchEndTheConnection()
    {
        async Task<string> Why(Func<Peer, Task> serve, ConnectOptions o)
        {
            using var s = new Server(serve);
            var why = new TaskCompletionSource<ConnectException>();
            using var c = await Connection.Connect(To(s.Transport()), o);
            c.OnMessage = _ => { };
            c.OnClose = why.SetResult;
            var e = await why.Task.WaitAsync(TimeSpan.FromSeconds(10));
            Assert.Equal("connection_lost", e.Code);
            return e.Message;
        }

        var o = Quick;
        o.Idle = TimeSpan.FromMilliseconds(100);
        Assert.Equal("the server was silent too long", await Why(Listen, o));
        o = Quick;
        o.MaxMessage = 100;
        Assert.Equal("a message of the server's is too large", await Why(p => p.Write(new string('x', 101)), o));
        await Why(p =>
        {
            p.Drop();
            return Task.CompletedTask;
        }, Quick);
    }

    [Fact]
    public async Task AGameThatReadsSlowlyLosesNothing()
    {
        using var s = new Server(async p =>
        {
            for (var i = 0; i < 1000; i++) await p.Write(i + "\n");
            await Listen(p);
        });
        using var c = await Connection.Connect(To(s.Transport()), Quick);
        await Wait.Settle();
        var came = new List<string>();
        c.OnMessage = came.Add;
        await Wait.Until(() => came.Count == 1000, "all of them");
        Assert.Equal(Enumerable.Range(0, 1000).Select(i => i.ToString()), came);
    }

    /// <summary>What Unity needs: everything comes to the thread that connected, and a mistake in the game's handler stops nothing.</summary>
    [Fact]
    public Task TheGameIsCalledOnItsMainThread() => MainThread.Run(async main =>
    {
        using var s = new Server(async p =>
        {
            await p.Write("1\n2\n3\n");
        });
        var here = Environment.CurrentManagedThreadId;
        var c = await Connection.Connect(To(s.Transport()), Quick);
        Assert.Equal(here, Environment.CurrentManagedThreadId);
        var came = new List<(string, int)>();
        var closed = new TaskCompletionSource<int>();
        c.OnMessage = m =>
        {
            came.Add((m, Environment.CurrentManagedThreadId));
            if (m == "1") throw new InvalidOperationException("the game's");
        };
        c.OnClose = _ => closed.SetResult(Environment.CurrentManagedThreadId);
        Assert.Equal(here, await closed.Task);
        Assert.Equal([("1", here), ("2", here), ("3", here)], came);
        Assert.Equal("the game's", Assert.Single(main.Logged).Message);
    });
}
