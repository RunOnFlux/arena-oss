using System.Threading.Channels;

namespace FluxArena.Tests;

/// <summary>The Web SDK's chat.test.mjs: against a small stand-in of the API and of the live connection.</summary>
public class ChatTests
{
    /// <summary>A clock that moves when the test says so.</summary>
    private sealed class ManualTime : LiveSystem
    {
        private readonly List<(double At, TaskCompletionSource Due)> timers = [];
        private double ms;

        public readonly List<FakeSocket> Sockets = [];

        public override DateTimeOffset Now => new DateTimeOffset(2026, 12, 27, 1, 0, 0, TimeSpan.Zero).AddMilliseconds(ms);
        public override double Random() => 0.5;

        public override ILiveSocket Socket()
        {
            var s = new FakeSocket();
            Sockets.Add(s);
            return s;
        }

        public override Task Delay(double wait, CancellationToken ct)
        {
            var due = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
            ct.Register(() => due.TrySetCanceled(ct));
            lock (timers) timers.Add((ms + wait, due));
            return due.Task;
        }

        public async Task Pass(double wait)
        {
            await Wait.Settle(); // what is still being done sets its timers before the time passes
            List<TaskCompletionSource> due;
            lock (timers)
            {
                ms += wait;
                due = timers.Where(t => t.At <= ms).Select(t => t.Due).ToList();
                timers.RemoveAll(t => t.At <= ms);
            }
            due.ForEach(d => d.TrySetResult());
            await Wait.Settle();
        }
    }

    private sealed class FakeSocket : ILiveSocket
    {
        private readonly TaskCompletionSource open = new(TaskCreationOptions.RunContinuationsAsynchronously);
        private readonly Channel<string?> frames = System.Threading.Channels.Channel.CreateUnbounded<string?>();

        public Uri? Url { get; private set; }
        public List<JsonValue> Sent { get; } = [];
        public int CloseCode { get; private set; }

        public Task Open(Uri url, CancellationToken ct)
        {
            Url = url;
            return open.Task.WaitAsync(ct);
        }

        public Task Send(string text, CancellationToken ct)
        {
            lock (Sent) Sent.Add(JsonValue.Parse(text));
            return Task.CompletedTask;
        }

        public Task<string?> Read(CancellationToken ct) => frames.Reader.ReadAsync(ct).AsTask();

        public void Dispose()
        {
        }

        public void Tell(string frame) => frames.Writer.TryWrite(frame);

        public void Opens(string more = "")
        {
            open.TrySetResult();
            Tell($$"""{"type":"ready","pingSeconds":20{{more}}}""");
        }

        public void Ends(int code)
        {
            CloseCode = code;
            open.TrySetException(new System.Net.WebSockets.WebSocketException("closed")); // before it opened
            frames.Writer.TryWrite(null);
        }
    }

    /// <summary>A platform of channels with messages, and the sockets opened to it.</summary>
    private sealed class Platform
    {
        public readonly System.Collections.Concurrent.ConcurrentDictionary<string, List<string?>> Channels = new();
        public readonly ManualTime Time = new();
        public readonly List<string> Got = [];
        public readonly FakeApi Api;
        public readonly Chat Chat;
        private int tokens;

        public Platform()
        {
            Api = new FakeApi(Answer);
            void Note(string s)
            {
                lock (Got) Got.Add(s);
            }
            Chat = new Chat(new ChatConfig
            {
                Api = "http://api.test", PlayerId = "p_1", Token = _ => Task.FromResult($"tok{Interlocked.Increment(ref tokens)}"), Http = Api.Http, System = Time,
                OnMessage = m => Note($"{m.ChannelId}:{m.Seq}"), OnJoined = c => Note("+" + c.ChannelId), OnLeft = c => Note("-" + c), OnClose = e => Note(e.Code),
            });
        }

        public FakeSocket Socket => Time.Sockets[^1];

        /// <summary>A message in a channel, with its event or without.</summary>
        public string Say(string channel, string text, bool tell = true)
        {
            var c = Channels[channel];
            var m = $$"""{"channelId":"{{channel}}","seq":{{c.Count + 1}},"messageId":"msg_{{c.Count + 1}}","senderId":"p_2","text":"{{text}}","sentAt":"2026-12-27T01:00:00Z"}""";
            c.Add(m);
            if (tell) Event("chat.message", m);
            return m;
        }

        public void Event(string name, string data) => Socket.Tell($$"""{"type":"event","event":"{{name}}","data":{{data}}}""");

        private (int, string) Answer(Call call)
        {
            static string Wire(string id, List<string?> c) => $$"""{"channelId":"{{id}}","kind":"CHANNEL_KIND_PARTY","lastSeq":{{c.Count}}}""";
            var at = call.Path.Split('/', StringSplitOptions.RemoveEmptyEntries); // v1 chat channels <id> messages
            if (at.Length == 3) return (200, $$"""{"channels":[{{string.Join(",", Channels.Select(c => Wire(c.Key, c.Value)))}}]}""");
            if (!Channels.TryGetValue(at[3], out var channel)) return (404, """{"code":"not_found"}""");
            if (at.Length == 4) return (200, $$"""{"channel":{{Wire(at[3], channel)}}}""");
            var after = int.Parse(call.Query.Split("afterSeq=")[1]);
            var page = channel.Select((m, i) => (m, Seq: i + 1)).Where(x => x.m != null && x.Seq > after).Take(2).ToList();
            var more = page.Count > 0 && page[^1].Seq < channel.Count ? "true" : "false";
            return (200, $$"""{"messages":[{{string.Join(",", page.Select(x => x.m))}}],"more":{{more}}}""");
        }

        /// <summary>Starts the chat and opens its connection.</summary>
        public async Task<Platform> Started(string more = "")
        {
            await Chat.Start();
            await Wait.Until(() => Time.Sockets.Count == 1, "a socket");
            Socket.Opens(more);
            await Wait.Until(() => Socket.Sent.Count == 1, "the token");
            await Wait.Settle();
            return this;
        }

        /// <summary>Waits until the game was told these, and no more.</summary>
        public async Task Gets(params string[] want)
        {
            await Wait.Until(() => Got.Count >= want.Length, string.Join(" ", want));
            await Wait.Settle();
            Assert.Equal(want, Got);
            Got.Clear();
        }
    }

    [Fact]
    public async Task MessagesComeOnceAndInOrderWhateverTheConnectionLosesOrRepeats()
    {
        var p = new Platform();
        p.Channels["ch_a"] = [];
        p.Say("ch_a", "before", false);
        await p.Started();
        Assert.Equal("ws://api.test/v1/realtime", p.Socket.Url!.ToString());
        Assert.Equal("""{"type":"auth","token":"tok2"}""", p.Socket.Sent[0].ToString());
        Assert.Empty(p.Got); // what was there before is History's
        var two = p.Say("ch_a", "2");
        p.Event("chat.message", two);
        foreach (var t in new[] { "3", "4", "5" }) p.Say("ch_a", t, false);
        p.Say("ch_a", "6");
        p.Event("module.unknown", "{}");
        await p.Gets("ch_a:2", "ch_a:3", "ch_a:4", "ch_a:5", "ch_a:6");
        p.Say("ch_a", "7", false);
        p.Socket.Tell("""{"type":"resync"}""");
        await p.Gets("ch_a:7");
        p.Chat.Close();
        p.Say("ch_a", "8");
        await p.Gets();
    }

    [Fact]
    public async Task AMessagePastTheRetentionLeavesAGapAndStopsNothing()
    {
        var p = new Platform();
        p.Channels["ch_a"] = [];
        await p.Started();
        p.Say("ch_a", "1", false);
        p.Say("ch_a", "2", false);
        p.Channels["ch_a"][0] = null;
        p.Say("ch_a", "3");
        await p.Gets("ch_a:2", "ch_a:3");
        p.Chat.Close();
    }

    [Fact]
    public async Task ChannelsAreJoinedAndLeftByEventsByAMessageAndByCatchingUp()
    {
        var p = await new Platform().Started();
        p.Channels["ch_b"] = [];
        p.Event("chat.channel.joined", """{"channelId":"ch_b"}""");
        p.Event("chat.channel.joined", """{"channelId":"ch_b"}""");
        await Wait.Until(() => p.Got.Count > 0, "ch_b");
        p.Say("ch_b", "hello");
        p.Channels["ch_c"] = [];
        p.Say("ch_c", "sooner than its event");
        await p.Gets("+ch_b", "ch_b:1", "+ch_c", "ch_c:1");
        p.Event("chat.channel.left", """{"channelId":"ch_b"}""");
        p.Channels.Clear();
        p.Socket.Tell("""{"type":"resync"}""");
        await p.Gets("-ch_b", "-ch_c");
        p.Chat.Close();
    }

    private sealed class NoWait : LiveSystem
    {
        public override Task Delay(double ms, CancellationToken ct) => Task.CompletedTask;
    }

    [Fact]
    public async Task ASendWhoseAnswerWasLostGoesAgainWithTheSameId_ARefusalDoesNot()
    {
        var n = 0;
        var api = new FakeApi(_ => ++n switch
        {
            1 => throw new HttpRequestException("no network"),
            2 => (200, """{"message":{"channelId":"ch_a","seq":1,"text":"hi"}}"""),
            _ => (429, """{"code":"rate_limited"}"""),
        });
        var chat = new Chat(new ChatConfig { Api = "http://api.test", PlayerId = "p_1", Token = _ => Task.FromResult("t"), Http = api.Http, System = new NoWait() });
        Assert.Equal(1, (await chat.Send("ch_a", "hi")).Seq);
        Assert.Equal(api.Calls[0].Body["clientMessageId"].Text, api.Calls[1].Body["clientMessageId"].Text);
        Assert.Matches("^[0-9a-f]{32}$", api.Calls[0].Body["clientMessageId"].Text);
        Assert.Equal("rate_limited", (await Assert.ThrowsAsync<ArenaException>(() => chat.Send("ch_a", "hi"))).Code);
        Assert.Equal(3, api.Calls.Count);
    }

    [Fact]
    public async Task PollingStandsInForTheConnection()
    {
        var p = new Platform();
        p.Channels["ch_a"] = [];
        await p.Chat.Start();
        p.Say("ch_a", "1", false);
        await p.Time.Pass(3000);
        await p.Gets("ch_a:1");
        p.Chat.Close();
    }

    [Fact]
    public async Task TheTokenIsRenewedBeforeItEnds()
    {
        var p = await new Platform().Started(""","expiresAt":"2026-12-27T01:02:00Z" """);
        for (var i = 0; i < 6; i++)
        {
            Assert.Single(p.Socket.Sent);
            await p.Time.Pass(14_900);
            p.Socket.Tell("""{"type":"ping"}""");
        }
        await p.Time.Pass(600); // 90 s: 30 s before its end
        Assert.Equal(2, p.Socket.Sent.Count);
        Assert.NotEqual(p.Socket.Sent[0]["token"].Text, p.Socket.Sent[1]["token"].Text);
        Assert.Single(p.Time.Sockets);
        p.Chat.Close();
    }

    [Fact]
    public async Task TheConnectionComesBackByItsCloseCode()
    {
        var p = await new Platform().Started();
        // 4408: at once. Silence for three pings: another too.
        p.Socket.Ends(4408);
        await p.Time.Pass(0);
        Assert.Equal(2, p.Time.Sockets.Count);
        p.Socket.Opens();
        await p.Time.Pass(59_000);
        Assert.Equal(2, p.Time.Sockets.Count);
        await p.Time.Pass(1000);
        await p.Time.Pass(1000);
        Assert.Equal(3, p.Time.Sockets.Count);
        // Any other close: each wait twice as long.
        p.Socket.Ends(1006);
        await p.Time.Pass(1999);
        Assert.Equal(3, p.Time.Sockets.Count);
        await p.Time.Pass(1);
        Assert.Equal(4, p.Time.Sockets.Count);
        // Another device took over: for good.
        p.Socket.Opens();
        p.Socket.Ends(4409);
        await p.Time.Pass(100_000);
        Assert.Equal(4, p.Time.Sockets.Count);
        await p.Gets("replaced");
    }
}
