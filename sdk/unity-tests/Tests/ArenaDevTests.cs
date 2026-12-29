using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Reflection;
using UnityEngine;

namespace FluxArena.Tests;

/// <summary>A test on `arena dev`, whose program ARENA names, as `make test MOD=sdk/unity` does.</summary>
public sealed class ArenaDevFactAttribute : FactAttribute
{
    public ArenaDevFactAttribute()
    {
        if (string.IsNullOrEmpty(Environment.GetEnvironmentVariable("ARENA"))) Skip = "ARENA names no arena program";
    }
}

/// <summary>
/// The SDK on `arena dev` with the coins example: FluxArena's calls from the stand-in, and the game's own server on our framework, so
/// its tcp-tls, certificate and seats are the real ones.
/// </summary>
public class ArenaDevTests
{
    /// <summary>`arena dev examples/coins`, and its events.</summary>
    private sealed class Dev : IDisposable
    {
        private readonly Process dev;
        private readonly List<JsonValue> events = [];

        public JsonValue Page { get; private set; } = JsonValue.Parse("null");

        private Dev(params string[] flags)
        {
            var arena = Environment.GetEnvironmentVariable("ARENA")!;
            dev = new Process
            {
                StartInfo = new ProcessStartInfo(arena, ["dev", "examples/coins", "--port", "0", "--json", "--no-watch", "--timeout", "3m", "--transport", "webtransport:/play", "--transport", "tcp-tls", .. flags])
                {
                    WorkingDirectory = PackageTests.Repository(), RedirectStandardOutput = true, RedirectStandardError = true,
                },
            };
            dev.OutputDataReceived += (_, e) =>
            {
                if (e.Data == null) return;
                lock (events) events.Add(JsonValue.Parse(e.Data));
            };
            dev.ErrorDataReceived += (_, _) => { };
            dev.Start();
            dev.BeginOutputReadLine();
            dev.BeginErrorReadLine();
        }

        public static async Task<Dev> Start(params string[] flags)
        {
            var d = new Dev(flags);
            d.Page = await d.Event("page");
            await d.Event("running");
            return d;
        }

        public async Task<JsonValue> Event(string kind)
        {
            for (var end = DateTime.UtcNow.AddMinutes(2); ; await Task.Delay(50))
            {
                lock (events)
                {
                    if (events.Find(e => e["event"].Text == kind) is { } found) return found;
                    if (events.Find(e => e["event"].Text == "error") is { } error) Assert.Fail(error.ToString());
                }
                Assert.True(DateTime.UtcNow < end && !dev.HasExited, $"arena dev never said {kind}");
            }
        }

        public void Dispose()
        {
            if (!dev.HasExited) Process.Start("kill", ["-INT", dev.Id.ToString()]).WaitForExit(); // as Ctrl+C: it stops its game and bots
            if (!dev.WaitForExit(20_000)) dev.Kill(true);
            dev.Dispose();
        }
    }

    /// <summary>A guest of the game, with the calls they make.</summary>
    private sealed class Guest
    {
        public required string Id;
        public required PlayerConfig Config;
        public required Matchmaking Matchmaking;
        public required Lobbies Lobbies;

        public static async Task<Guest> SignIn(Dev dev)
        {
            var api = dev.Page["api"].Text!;
            var auth = new Auth(new AuthConfig { Api = api, ClientKey = dev.Page["clientKey"].Text!, StorageKey = Guid.NewGuid().ToString() });
            var id = (await auth.SignIn()).PlayerId;
            return new Guest
            {
                Id = id,
                Config = new PlayerConfig { Api = api, PlayerId = id, Token = auth.Token },
                Matchmaking = new Matchmaking(new MatchmakingConfig { Api = api, PlayerId = id, Token = auth.Token, Poll = TimeSpan.FromMilliseconds(100) }),
                Lobbies = new Lobbies(new LobbiesConfig { Api = api, PlayerId = id, Token = auth.Token, Poll = TimeSpan.FromMilliseconds(100) }),
            };
        }

        public async Task<Assignment> Match(Dev dev) => (await Matchmaking.Wait((await Matchmaking.CreateTicket(dev.Page["queue"].Text!)).TicketId)).Assignment!;
    }

    /// <summary>The sample's own script, on stand-ins of Unity's types, plays a race beside the example's bot, a client of the Go SDK.</summary>
    [ArenaDevFact]
    public async Task TheSampleFindsAMatchAndPlaysCoinsBesideTheGoClient()
    {
        using var dev = await Dev.Start("--bots", "1", "--bot-cmd", "go run ./bot");
        await MainThread.Run(async _ =>
        {
            PlayerPrefs.StubReset();
            var sample = new CoinsSample { gameJson = dev.Page["api"].Text + "/arena.json" };
            typeof(CoinsSample).GetMethod("Start", BindingFlags.NonPublic | BindingFlags.Instance)!.Invoke(sample, null);
            for (var end = DateTime.UtcNow.AddMinutes(2); sample.Winner == ""; await Task.Delay(50))
            {
                Assert.True(DateTime.UtcNow < end, "no winner: " + sample.Status);
            }
            sample.StubDestroy();
            var formed = await dev.Event("formed");
            Assert.Equal(2, formed["players"].Items.Select(p => p.Text).Distinct().Count());
            Assert.Contains(sample.PlayerId, formed["players"].Items.Select(p => p.Text));
            var ended = await dev.Event("ended");
            Assert.Equal("won", ended["reason"].Text);
            Assert.Contains(sample.Winner, formed["players"].Items.Select(p => p.Text));
            Assert.Equal(sample.Winner == sample.PlayerId ? "You won" : "You lost", sample.Status);
        });
    }

    /// <summary>A way to the server that a test can cut: what a lost network does.</summary>
    private sealed class Cable : IDisposable
    {
        private readonly TcpListener listener = new(IPAddress.Loopback, 0);
        private readonly List<Socket> ends = [];

        public Cable(int to)
        {
            listener.Start();
            _ = Task.Run(async () =>
            {
                for (;;)
                {
                    var near = await listener.AcceptSocketAsync();
                    var far = new Socket(SocketType.Stream, ProtocolType.Tcp);
                    await far.ConnectAsync(IPAddress.Loopback, to);
                    lock (ends) ends.AddRange([near, far]);
                    _ = new NetworkStream(near).CopyToAsync(new NetworkStream(far));
                    _ = new NetworkStream(far).CopyToAsync(new NetworkStream(near));
                }
            });
        }

        public int Port => ((IPEndPoint)listener.LocalEndpoint).Port;

        public void Cut()
        {
            lock (ends) ends.ForEach(e => e.Close(0));
        }

        public void Dispose() => listener.Dispose();
    }

    [ArenaDevFact]
    public async Task APlayerWhoLostTheConnectionJoinsAgainAndHasTheirSeatAndCoins()
    {
        using var dev = await Dev.Start();
        var (ann, bob) = (await Guest.SignIn(dev), await Guest.SignIn(dev));
        var matches = await Task.WhenAll(ann.Match(dev), bob.Match(dev));
        var way = matches[0].Find("tcp-tls")!;
        using var cable = new Cable(way.Port);
        var mine = new Assignment(JsonValue.Parse(matches[0].Json.ToString().Replace($"\"port\":{way.Port}", $"\"port\":{cable.Port}")));

        // Bob stays where he is; he only says that he is there.
        using var bobs = (await Connection.Join(matches[1], bob.Id)).Connection;
        bobs.OnMessage = _ => bobs.Send("""{"type":"ping"}""");

        var (coins, winner) = (0, "");
        TaskCompletionSource<string> lost = null!;
        async Task<Connection> Join()
        {
            var c = (await Connection.Join(mine, ann.Id)).Connection;
            var over = lost = new TaskCompletionSource<string>();
            c.OnClose = e => over.TrySetResult(e.Code);
            c.OnMessage = text =>
            {
                var m = JsonValue.Parse(text);
                if (m["type"].Text == "ended") winner = m["winner"].Text ?? "nobody";
                if (m["type"].Text != "state") return;
                coins = (int)m["players"].Items.Single(p => p["id"].Text == ann.Id)["coins"].Number!;
                c.Send(JsonValue.Write(new Dictionary<string, object?> { ["type"] = "move", ["x"] = m["coin"]["x"], ["y"] = m["coin"]["y"] }));
            };
            return c;
        }

        using var first = await Join();
        await Until(() => coins >= 2, "two coins");
        cable.Cut();
        Assert.Equal("connection_lost", await lost.Task.WaitAsync(TimeSpan.FromSeconds(20)));
        var had = coins;
        coins = -1;
        using var second = await Join();
        await Until(() => coins >= 0, "a state");
        Assert.InRange(coins, had, had + 1);
        await Until(() => winner != "", "the end");
        Assert.Equal(ann.Id, winner);
        Assert.Equal("won", (await dev.Event("ended"))["reason"].Text);
    }

    /// <summary>The Web SDK's dev-social.mjs: friends meet in a party, one opens a lobby, and both play the match it starts.</summary>
    [ArenaDevFact]
    public async Task FriendsChatAndPlayFromALobbyAndASaveIsKept()
    {
        using var dev = await Dev.Start("--leaderboard", "wins:sum:match_wins");
        var (ann, bob) = (await Guest.SignIn(dev), await Guest.SignIn(dev));
        var heard = new List<string>();
        Chat Listen(Guest g, string who) => new(new ChatConfig
        {
            Api = g.Config.Api, PlayerId = g.Config.PlayerId, Token = g.Config.Token,
            OnMessage = m => Note($"{who} reads {m.Text}"), OnJoined = c => Note($"{who} in {c.Kind}"), OnLeft = _ => Note($"{who} out"),
        });
        void Note(string s)
        {
            lock (heard) heard.Add(s);
        }
        Task Hears(string what) => Until(() =>
        {
            lock (heard) return heard.Contains(what);
        }, what);

        using var anns = Listen(ann, "ann");
        using var bobs = Listen(bob, "bob");
        await Task.WhenAll(anns.Start(), bobs.Start());
        var party = await anns.CreateParty([bob.Id]);
        await Task.WhenAll(Hears("ann in party"), Hears("bob in party"));
        await anns.Send(party.ChannelId, "come to my lobby");
        await Hears("bob reads come to my lobby");
        Assert.Equal("come to my lobby", Assert.Single((await bobs.History(party.ChannelId)).Messages).Text);
        Assert.Equal(2, (await bobs.Members(party.ChannelId)).Count);

        var mine = await ann.Lobbies.Create(new NewLobby { Name = "Ann's", MaxPlayers = 2, Access = "private", Metadata = new Dictionary<string, object?> { ["map"] = "docks" } });
        Assert.Equal("docks", mine.Metadata["map"].Text);
        await ann.Lobbies.Invite(mine.LobbyId, [bob.Id]);
        Assert.Empty((await bob.Lobbies.List()).Lobbies); // a private one is not listed
        Assert.All((await bob.Lobbies.Join(mine.LobbyId)).Members, m => Assert.True(m.Confirmed));
        var both = Task.WhenAll(ann.Lobbies.Wait(mine.LobbyId), bob.Lobbies.Wait(mine.LobbyId));
        await ann.Lobbies.Start(mine.LobbyId);
        var started = await both;
        Assert.Equal(started[0].Assignment!.MatchId, started[1].Assignment!.MatchId);
        foreach (var playing in await Task.WhenAll(Connection.Join(started[0].Assignment!, ann.Id), Connection.Join(started[1].Assignment!, bob.Id)))
        {
            playing.Connection.Close();
        }

        await bobs.Leave(party.ChannelId);
        await Hears("bob out");

        var saves = new Saves(ann.Config);
        Assert.Null(await saves.Get("progress"));
        var kept = await saves.Put("progress", "level 2", Replaces.Version(0));
        Assert.Equal("level 2", (await saves.Get("progress"))!.Text);
        Assert.Equal("version_conflict", (await Assert.ThrowsAsync<ArenaException>(() => saves.Put("progress", "x", Replaces.Version(0)))).Code);
        await saves.Delete("progress", Replaces.Version(kept.Version));
        Assert.Empty(await saves.List());

        var boards = new Leaderboards(ann.Config);
        await boards.SetName("Ann");
        Assert.Equal(("wins", "sum", "match_wins"), (await boards.List()).Select(b => (b.Name, b.Order, b.Source)).Single());
        Assert.Null(await boards.Mine("wins"));
        Assert.Equal("leaderboard_source", (await Assert.ThrowsAsync<ArenaException>(() => boards.Submit("wins", 5))).Code);
    }

    private static async Task Until(Func<bool> condition, string what)
    {
        for (var end = DateTime.UtcNow.AddMinutes(1); !condition(); await Task.Delay(20)) Assert.True(DateTime.UtcNow < end, "never: " + what);
    }
}
