namespace FluxArena.Tests;

/// <summary>The Web SDK's matchmaking.test.mjs.</summary>
public class MatchmakingTests
{
    private static Matchmaking Make(FakeApi api, Func<CancellationToken, Task<string>>? token = null) => new(new MatchmakingConfig
    {
        Api = "http://api.test/", PlayerId = "p1", Token = token ?? (_ => Task.FromResult("pt_1")), Http = api.Http, Poll = TimeSpan.FromMilliseconds(1),
    });

    private static string Ticket(string fields) => $$"""{"ticket":{"ticketId":"tkt_1",{{fields}} } }""";

    [Fact]
    public async Task QueueOptionsListsTheOptions_EmptyWhenTheStudioAllowsNone()
    {
        var api = FakeApi.InOrder(
            (200, """{"options":[{"name":"mode","chosenBy":"player","values":["coop","pvp"],"default":"coop"},{"name":"map","chosenBy":"vote","values":["dunes"]}]}"""),
            (200, "{}"));
        var mm = Make(api);
        var options = await mm.QueueOptions("default");
        Assert.Equal(("mode", "player", "coop"), (options[0].Name, options[0].ChosenBy, options[0].Default));
        Assert.Equal(["coop", "pvp"], options[0].Values);
        Assert.Equal("vote", options[1].ChosenBy);
        Assert.Equal(("/v1/matchmaking/queues/default/options", "Bearer pt_1"), (api.Calls[0].Path, api.Calls[0].Auth));
        Assert.Empty(await mm.QueueOptions("default"));
    }

    [Fact]
    public async Task CreateTicketSendsThePlayersChoices_OptionNotAllowedIsAnArenaException()
    {
        var api = FakeApi.InOrder((200, Ticket("\"state\":\"TICKET_STATE_SEARCHING\"")), (400, """{"code":"option_not_allowed","message":"mode secret is not allowed"}"""), (200, Ticket("\"state\":\"x\"")));
        var mm = Make(api);
        TicketPlayer[] Picks(string mode) => [new("p1") { Options = new Dictionary<string, IReadOnlyList<string>> { ["mode"] = [mode] } }];
        Assert.Equal("tkt_1", (await mm.CreateTicket("default", Picks("pvp"))).TicketId);
        Assert.Equal("""{"queue":"default","players":[{"playerId":"p1","options":{"mode":{"values":["pvp"]}}}]}""", api.Calls[0].Body.ToString());
        var e = await Assert.ThrowsAsync<ArenaException>(() => mm.CreateTicket("default", Picks("secret")));
        Assert.Equal((400, "option_not_allowed", "mode secret is not allowed"), (e.Status, e.Code, e.Message));
        await mm.CreateTicket("default");
        Assert.Equal("""{"queue":"default","players":[{"playerId":"p1"}]}""", api.Calls[2].Body.ToString());
    }

    [Fact]
    public async Task WaitGoesThroughVotingShowsTheTallyAndEndsAtHostAssigned()
    {
        static string Voting(int voted, int dunes, int harbor) => Ticket(
            $$$"""
            "state":"TICKET_STATE_VOTING","vote":{"closesAt":"2026-12-20T12:00:10Z","voters":2,"voted":{{{voted}}},"options":[{"name":"map","counts":[{"value":"harbor","votes":{{{harbor}}}},{"value":"dunes","votes":{{{dunes}}}}]}]}
            """);
        string[] reads =
        [
            Ticket("\"state\":\"TICKET_STATE_SEARCHING\""), Voting(0, 0, 0), Voting(2, 1, 1), Voting(2, 1, 3),
            Ticket("\"state\":\"TICKET_STATE_MATCH_FOUND\",\"options\":{\"map\":\"harbor\"}"),
            Ticket("\"state\":\"TICKET_STATE_HOST_ASSIGNED\",\"options\":{\"map\":\"harbor\"},\"assignment\":{\"matchId\":\"m_1\",\"seats\":[{\"playerId\":\"p1\",\"joinToken\":\"jt\"}]}"),
        ];
        var n = 0;
        var api = new FakeApi(c => (200, c.Method == "POST" ? Voting(1, 0, 1) : reads[n++]));
        var mm = Make(api);
        List<string> states = [], tallies = [];
        Task? vote = null;
        var t = await mm.Wait("tkt_1", x => states.Add(x.State), (v, x) =>
        {
            tallies.Add(string.Join(" ", v.Of("map").Select(c => c.Value + c.Votes)));
            Assert.Empty(v.Of("mode"));
            if (v.Voted == 0) vote = mm.Vote(x.TicketId, "map", "harbor");
        });
        await vote!;
        Assert.Equal([TicketState.Searching, TicketState.Voting, TicketState.MatchFound, TicketState.HostAssigned], states);
        Assert.Equal(["dunes0 harbor0", "dunes1 harbor1", "harbor3 dunes1"], tallies);
        Assert.Equal(("m_1", "jt", "harbor", "new"), (t.Assignment!.MatchId, t.Assignment.Seat("p1"), t.Options["map"], t.Joined));
        Assert.Null(t.Assignment.Seat("p2"));
        Assert.Equal("""{"option":"map","value":"harbor"}""", api.Calls.Single(c => c.Method == "POST").Body.ToString());
    }

    [Fact]
    public async Task VoteClosedIsAnArenaException()
    {
        var mm = Make(FakeApi.InOrder((409, """{"code":"vote_closed","message":"the vote has closed"}""")));
        var e = await Assert.ThrowsAsync<ArenaException>(() => mm.Vote("tkt_1", "map", "dunes"));
        Assert.Equal((409, "vote_closed"), (e.Status, e.Code));
    }

    [Theory]
    [InlineData("late_join", "late_join")]
    [InlineData("rejoin", "rejoin")]
    [InlineData("", "new")]
    public async Task ALateJoinAndARejoinSaySo(string how, string want)
    {
        var mm = Make(FakeApi.InOrder((200, Ticket($"\"state\":\"TICKET_STATE_HOST_ASSIGNED\",\"joined\":\"{how}\",\"assignment\":{{\"matchId\":\"m_1\"}}"))));
        Assert.Equal(want, (await mm.Wait("tkt_1")).Joined);
    }

    [Fact]
    public async Task AFailedTicketThrowsItsReason()
    {
        var mm = Make(FakeApi.InOrder((200, Ticket("\"state\":\"TICKET_STATE_FAILED\",\"reason\":\"expired\""))));
        Assert.Equal("expired", (await Assert.ThrowsAsync<ArenaException>(() => mm.Wait("tkt_1"))).Code);
    }

    [Fact]
    public async Task ATokenIsAskedForAtEachCall_AWaitStopsWhenCancelled_CancelTicketDeletes()
    {
        var k = 0;
        var api = new FakeApi(_ => (200, Ticket("\"state\":\"TICKET_STATE_SEARCHING\"")));
        var mm = Make(api, _ => Task.FromResult($"pt_{++k}"));
        using var stop = new CancellationTokenSource(30);
        await Assert.ThrowsAnyAsync<OperationCanceledException>(() => mm.Wait("tkt_1", ct: stop.Token));
        await mm.CancelTicket("tkt_1");
        Assert.True(api.Calls.Count >= 3);
        Assert.NotEqual(api.Calls[0].Auth, api.Calls[1].Auth);
        Assert.Equal("DELETE", api.Calls[^1].Method);
    }
}
