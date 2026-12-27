// A game server in C# at Arena Contract level 1 (arena plan P2.8 container lending T15), on the contract's generated client
// (contract/csharp). It is examples/echo-game in another language, to copy from:
//
//  1. listen on ARENA_PORTS, on every interface;
//  2. say hello to the agent at AGENT_URL, then send heartbeats and report ready;
//  3. wait for a match, confirm it, and admit each player whose seat the agent accepts;
//  4. echo every datagram an admitted player sends;
//  5. end the match when every player has left, or at maxDurationS, and do what the agent answers: take the next match, or
//     exit with code 0.
//
// It holds one match on each port.
using System.Net;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using EchoServer;
using FluxArena.Contract.Agent;
using FluxArena.Contract.Agent.Models;
using Microsoft.Kiota.Abstractions.Authentication;
using Microsoft.Kiota.Abstractions.Serialization;
using Microsoft.Kiota.Http.HttpClientLibrary;

const string Contract = "1.4";
const int AllocationWait = 30; // seconds of each long-poll, as in the contract's examples
var idleAfter = TimeSpan.FromSeconds(10); // a player silent this long has left: UDP has no hang-up
var retryEvery = TimeSpan.FromSeconds(1); // while the agent is not reachable: its container may restart while the game plays

var url = Environment.GetEnvironmentVariable("AGENT_URL") ?? throw new InvalidOperationException("AGENT_URL is not set: the server runs beside FluxArena's agent");
var ports = (Environment.GetEnvironmentVariable("ARENA_PORTS") ?? "7001").Split(',').Select(int.Parse).ToArray();
using var http = new HttpClient { Timeout = TimeSpan.FromSeconds(2 * AllocationWait) };
var agent = new AgentClient(new HttpClientRequestAdapter(new AnonymousAuthenticationProvider(), httpClient: http) { BaseUrl = url.TrimEnd('/') + "/v1" });

var gate = new object(); // guards the four below
var matches = new Dictionary<string, Running>();
var players = new Dictionary<IPEndPoint, Seated>();
var draining = false;
var room = new SemaphoreSlim(ports.Length); // one for each match it may still take
using var leaving = new CancellationTokenSource(); // take no more matches: those held are played to their ends

using var term = PosixSignalRegistration.Create(PosixSignal.SIGTERM, _ => Environment.Exit(0));

// 1. Every interface, never 127.0.0.1: players come from outside.
foreach (var port in ports)
{
    var socket = new UdpClient(new IPEndPoint(IPAddress.Any, port));
    _ = Serve(socket, port);
}

// 2. The agent may start after the game: ask until it answers.
var hello = await Reach(() => agent.Hello.PostAsync(new Hello { Contract = Contract, Level = 1, Sdk = "dotnet-server/" + Contract, Matches = ports.Length }));
_ = Heartbeats(TimeSpan.FromMilliseconds(hello!.HeartbeatMs ?? 5000));
_ = Sweep();
await Done(() => agent.Ready.PostAsync(new Ready()));
Log($"ready on {string.Join(",", ports)} at level {hello.Level}");

// 3-5. Matches, until the agent says to exit.
var playing = new List<Task>();
while (await Free())
{
    MatchContext? match = null;
    try { match = await agent.Allocation.GetAsync(r => r.QueryParameters.Wait = AllocationWait, leaving.Token); }
    catch (OperationCanceledException) { }
    catch (HttpRequestException) { await Task.Delay(retryEvery); }
    if (match is null) { room.Release(); continue; }
    playing.Add(Play(match));
}
await Task.WhenAll(playing);
return 0;

async Task<bool> Free()
{
    try { await room.WaitAsync(leaving.Token); return true; }
    catch (OperationCanceledException) { return false; }
}

async Task Play(MatchContext context)
{
    var id = context.MatchId!;
    var match = new Running(id, context.ContainerPort ?? ports[0]);
    lock (gate) matches[id] = match;
    await Done(() => agent.Ready.PostAsync(new Ready { MatchId = id }));
    Log($"match {id} with {context.Players?.Count ?? 0} players");

    // The contract's rule: a match ends no later than maxDurationS after allocatedAt.
    var left = context.AllocatedAt!.Value.AddSeconds(context.MaxDurationS!.Value) - DateTimeOffset.UtcNow;
    var over = await Task.WhenAny(match.Everyone.Task, Task.Delay(left > TimeSpan.Zero ? left : TimeSpan.Zero));
    var reason = over == match.Everyone.Task ? "completed" : "max_duration";

    int atEnd;
    lock (gate)
    {
        atEnd = match.Players;
        match.Over = true;
        foreach (var (at, p) in players.Where(p => p.Value.Match == match).ToList())
        {
            new Message("ended", id).Send(p.Socket, at);
            players.Remove(at);
        }
        match.Players = 0;
    }
    var results = new MatchEnded_results();
    results.AdditionalData["data"] = new UntypedObject(new Dictionary<string, UntypedNode> { ["playersAtEnd"] = new UntypedInteger(atEnd) });
    var reply = await Reach(() => agent.Match.Ended.PostAsync(new MatchEnded
    {
        MatchId = id, Reason = reason, Results = results, DurationS = (int)(DateTimeOffset.UtcNow - context.AllocatedAt.Value).TotalSeconds,
    }));
    lock (gate) matches.Remove(id); // listed in the heartbeats until the end was answered
    Log($"match {id} ended: {reason}, next {reply?.Next}");
    if (reply?.Next != MatchEndedReply_next.Reset) leaving.Cancel();
    room.Release();
}

// The matches and their players, every interval; the answer says whether the server drains or must restart.
async Task Heartbeats(TimeSpan every)
{
    using var timer = new PeriodicTimer(every);
    while (await timer.WaitForNextTickAsync())
    {
        var beat = new Heartbeat();
        lock (gate) beat.Matches = matches.Values.Select(m => new MatchLoad { MatchId = m.Id, Players = m.Players }).ToList();
        try
        {
            var flags = await agent.Heartbeat.PostAsync(beat);
            lock (gate) draining = flags?.Drain ?? false;
            if (flags?.Restart ?? false) leaving.Cancel();
        }
        catch (Exception e) when (e is HttpRequestException or OperationCanceledException) { Log("heartbeat: " + e.Message); } // the next goes out on time
    }
}

async Task Serve(UdpClient socket, int port)
{
    while (true)
    {
        var got = await socket.ReceiveAsync();
        var from = got.RemoteEndPoint;
        switch (Message.Decode(got.Buffer))
        {
            case { Type: "join" } join:
                _ = Join(socket, port, from, join);
                break;
            case { Type: "echo" } echo:
                Seated? player;
                lock (gate) if (players.TryGetValue(from, out player)) player.Seen = DateTime.UtcNow;
                (player is null ? new Message("refused", Reason: "not_joined") : echo).Send(socket, from);
                break;
            case { Type: "leave" }:
                _ = Leave(from, "quit");
                break;
        }
    }
}

// The agent says whether a seat is good; the game never checks it itself.
async Task Join(UdpClient socket, int port, IPEndPoint from, Message join)
{
    Running? match;
    lock (gate)
    {
        if (!matches.TryGetValue(join.MatchId ?? "", out match) || match.Port != port || match.Over)
        {
            new Message("refused", join.MatchId, Reason: "no_match").Send(socket, from);
            return;
        }
        if (players.ContainsKey(from)) { new Message("joined", match.Id).Send(socket, from); return; } // sent again before our answer came
        if (!match.Checking.Add(from)) return;
    }
    JoinVerdict? verdict = null;
    try { verdict = await agent.Players.Joined.PostAsync(new PlayerJoined { MatchId = match.Id, PlayerId = join.PlayerId, Seat = join.Seat }); }
    catch (HttpRequestException) { }
    lock (gate)
    {
        match.Checking.Remove(from);
        if (verdict?.Ok != true || match.Over)
        {
            new Message("refused", match.Id, Reason: match.Over ? "no_match" : verdict?.Reason ?? "agent_unavailable").Send(socket, from);
            return;
        }
        players[from] = new Seated(join.PlayerId ?? "", match, socket);
        match.Players++;
    }
    Log($"player {join.PlayerId} joined");
    new Message("joined", match.Id).Send(socket, from);
}

async Task Leave(IPEndPoint from, string why)
{
    Seated? player;
    lock (gate)
    {
        if (!players.Remove(from, out player)) return;
        player.Match.Players--;
    }
    await Done(() => agent.Players.Left.PostAsync(new PlayerLeft { MatchId = player.Match.Id, PlayerId = player.Id, Reason = why }));
    lock (gate) if (player.Match.Players == 0) player.Match.Everyone.TrySetResult(); // after players/left, so the agent hears it first
}

async Task Sweep()
{
    using var timer = new PeriodicTimer(idleAfter / 4);
    while (await timer.WaitForNextTickAsync())
    {
        List<IPEndPoint> gone;
        lock (gate) gone = players.Where(p => DateTime.UtcNow - p.Value.Seen > idleAfter).Select(p => p.Key).ToList();
        foreach (var from in gone) await Leave(from, "disconnected");
    }
}

// A call that did not reach the agent is made again until it is answered (contract 1.1, Agent restarts).
async Task<T> Reach<T>(Func<Task<T>> call)
{
    while (true)
    {
        try { return await call(); }
        catch (HttpRequestException) { await Task.Delay(retryEvery); }
    }
}

Task Done(Func<Task> call) => Reach(async () => { await call(); return true; });

static void Log(string line) => Console.Error.WriteLine(line);

namespace EchoServer
{
    /// <summary>One match being played.</summary>
    sealed class Running(string id, int port)
    {
        public string Id => id;
        public int Port => port;
        public int Players;
        public bool Over;
        public readonly HashSet<IPEndPoint> Checking = [];
        public readonly TaskCompletionSource Everyone = new(TaskCreationOptions.RunContinuationsAsynchronously);
    }

    /// <summary>A player the agent admitted.</summary>
    sealed class Seated(string id, Running match, UdpClient socket)
    {
        public string Id => id;
        public Running Match => match;
        public UdpClient Socket => socket;
        public DateTime Seen = DateTime.UtcNow;
    }
}
