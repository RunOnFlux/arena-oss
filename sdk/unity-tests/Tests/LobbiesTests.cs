namespace FluxArena.Tests;

/// <summary>The Web SDK's lobbies.test.mjs.</summary>
public class LobbiesTests
{
    private static Lobbies Make(FakeApi api) => new(new LobbiesConfig
    {
        Api = "http://api.test/", PlayerId = "p_1", Token = _ => Task.FromResult("tok"), Http = api.Http, Poll = TimeSpan.FromMilliseconds(1),
    });

    private static string Wire(string state = "OPEN", string owner = "p_1", string members = "p_1", string more = "") =>
        $$"""{"lobbyId":"lby_1","name":"Ann's","ownerPlayerId":"{{owner}}","access":"ACCESS_PUBLIC","state":"LOBBY_STATE_{{state}}","maxPlayers":4,"members":[{{string.Join(",", members.Split(' ').Select(m => $$"""{"playerId":"{{m}}","confirmed":true}"""))}}]{{more}}}""";

    private static (int, string) One(string wire) => (200, $$"""{"lobby":{{wire}}}""");

    [Fact]
    public async Task ALobbyOpensWithThePlatformsWordsAndIsListedWithAFilter()
    {
        var api = FakeApi.InOrder(One(Wire()), (200, $$"""{"lobbies":[{{Wire()}}],"nextPageToken":"n"}"""));
        var lobbies = Make(api);
        var l = await lobbies.Create(new NewLobby { Name = "Ann's", MaxPlayers = 4, Access = "password", Password = "x", Voice = "team" });
        Assert.Equal("""{"name":"Ann's","maxPlayers":4,"access":"ACCESS_PASSWORD","password":"x","comms":{"voice":"MATCH_REACH_TEAM","text":"MATCH_REACH_OFF"}}""", api.Calls[0].Body.ToString());
        Assert.Equal(("public", "open", false), (l.Access, l.State, l.Metadata.Exists));
        var p = await lobbies.List(mode: "duel", filter: new Dictionary<string, object> { ["map"] = "docks", ["ranked"] = true });
        Assert.Equal(("n", 1), (p.Next, p.Lobbies.Count));
        Assert.Equal("?mode=duel&filter=map%3Ddocks&filter=ranked%3Dtrue", api.Calls[1].Query);
    }

    [Fact]
    public async Task JoiningConfirmsTheSeatUnlessItIsOnlyReservedOrTheMatchAlreadyRuns()
    {
        var state = "OPEN";
        var api = new FakeApi(_ => One(Wire(state)));
        var lobbies = Make(api);
        await lobbies.Join("lby_1", new JoinLobby { Team = 1 });
        Assert.Equal(["/v1/lobbies/lby_1/join", "/v1/lobbies/lby_1/confirm"], api.Calls.Select(c => c.Path));
        Assert.Equal("""{"team":1}""", api.Calls[0].Body.ToString());
        await lobbies.Join("lby_1", new JoinLobby { Reserve = true });
        state = "STARTED";
        await lobbies.Join("lby_1");
        Assert.Equal(4, api.Calls.Count);
    }

    [Fact]
    public async Task WaitingKeepsTheOwnersLobbyOpenTellsEachChangeOnceAndOutlastsALostNetwork()
    {
        var reads = 0;
        var api = new FakeApi(c => c.Method == "POST" ? (200, "{}") : ++reads switch
        {
            1 or 2 => One(Wire()),
            3 => throw new HttpRequestException("no network"),
            4 => (503, """{"code":"unavailable"}"""),
            5 => One(Wire(more: ""","startError":"no_ready_server" """)),
            _ => One(Wire("STARTED", more: ""","assignment":{"matchId":"mat_1"}""")),
        });
        List<string> seen = [];
        var l = await Make(api).Wait("lby_1", x => seen.Add(x.StartError != "" ? x.StartError : x.State));
        Assert.Equal("mat_1", l.Assignment!.MatchId);
        Assert.Equal(["open", "no_ready_server", "started"], seen);
        Assert.Single(api.Calls, c => c.Path.EndsWith("/heartbeat"));
    }

    [Fact]
    public async Task WhoDoesNotOwnTheLobbySendsNoHeartbeat_AndWhatEndsTheWait()
    {
        var l = Wire("CLOSED", owner: "p_2", members: "p_1 p_2");
        var api = new FakeApi(_ => One(l));
        var lobbies = Make(api);
        Assert.Equal("lobby_closed", (await Assert.ThrowsAsync<ArenaException>(() => lobbies.Wait("lby_1"))).Code);
        l = Wire(owner: "p_2", members: "p_2");
        Assert.Equal("lobby_no_seat", (await Assert.ThrowsAsync<ArenaException>(() => lobbies.Wait("lby_1"))).Code);
        l = Wire(owner: "p_2");
        // The game's own error, even one that looks like a lost network, is not tried again.
        await Assert.ThrowsAsync<HttpRequestException>(() => lobbies.Wait("lby_1", _ => throw new HttpRequestException("the game's")));
        using var stop = new CancellationTokenSource();
        await Assert.ThrowsAnyAsync<OperationCanceledException>(() => lobbies.Wait("lby_1", _ => stop.CancelAfter(5), stop.Token));
        Assert.All(api.Calls, c => Assert.Equal("GET", c.Method));
    }
}
