namespace FluxArena.Tests;

/// <summary>The Web SDK's leaderboards.test.mjs.</summary>
public class LeaderboardsTests
{
    private static Leaderboards Make(FakeApi api) => new(new PlayerConfig { Api = "http://api.test/", PlayerId = "p_1", Token = _ => Task.FromResult("tok"), Http = api.Http });

    [Fact]
    public async Task BoardsAndScoresAreReadAsWordsAndNumbers()
    {
        var api = FakeApi.InOrder(
            (200, """{"leaderboards":[{"leaderboardId":"lb_1","name":"wins","order":"LEADERBOARD_ORDER_SUM","reset":"LEADERBOARD_RESET_WEEKLY","source":"LEADERBOARD_SOURCE_MATCH_WINS","season":3,"seasonEndsAt":"2026-12-28T00:00:00Z"}]}"""),
            (200, """{"scores":[{"rank":1,"playerId":"p_2","playerName":"Ann"}],"nextPageToken":"n+1","season":2}"""),
            (200, """{"season":3}"""));
        var boards = Make(api);
        var b = Assert.Single(await boards.List());
        Assert.Equal(("wins", "sum", "weekly", "match_wins", 3, 28), (b.Name, b.Order, b.Reset, b.Source, b.Season, b.SeasonEndsAt!.Value.Day));
        var page = await boards.Top("wins", season: 2, next: "a b");
        var first = Assert.Single(page.Scores);
        Assert.Equal((2, "n+1", 1L, "Ann", 0.0), (page.Season, page.Next, first.Place, first.PlayerName, first.Score)); // the API leaves out a 0
        var now = await boards.Top("wins");
        Assert.Empty(now.Scores);
        Assert.Null(now.Next);
        Assert.Equal(["/v1/leaderboards", "/v1/leaderboards/wins/scores?season=2&pageToken=a%20b", "/v1/leaderboards/wins/scores"], api.Calls.Select(c => c.Path + c.Query));
    }

    [Fact]
    public async Task OnesOwnRankScoreNameAndMatches()
    {
        const string me = """{"rank":4,"playerId":"p_1","playerName":"Player p_1","score":7}""";
        var api = FakeApi.InOrder(
            (200, $$"""{"score":{{me}},"around":[{{me}}],"season":1}"""),
            (404, """{"code":"not_found","message":"no score"}"""),
            (200, """{"season":1}"""),
            (403, """{"code":"leaderboard_source","message":"from match results only"}"""),
            (200, """{"player":{"playerId":"p_1","displayName":"Ann"}}"""),
            (200, """{"matches":[{"matchId":"mt_1","place":1,"endedAt":"2026-12-26T12:00:00Z"}]}"""));
        var boards = Make(api);
        var mine = await boards.Mine("wins");
        Assert.Equal((4L, 7.0, 1, 1), (mine!.Score.Place, mine.Score.Score, mine.Around.Count, mine.Season));
        Assert.Null(await boards.Mine("wins"));
        Assert.Equal(0, await boards.Submit("laps", 0));
        Assert.Equal("leaderboard_source", (await Assert.ThrowsAsync<ArenaException>(() => boards.Submit("wins", 5))).Code);
        await boards.SetName("Ann");
        var match = Assert.Single((await boards.Matches("n")).Matches);
        Assert.Equal(1, match.Place);
        Assert.Null(match.Score);
        Assert.Equal(
            [
                """POST /v1/leaderboards/laps/scores/p_1 {"score":0}""",
                """POST /v1/leaderboards/wins/scores/p_1 {"score":5}""",
                """PATCH /v1/players/p_1 {"displayName":"Ann"}""",
                "GET /v1/players/p_1/matches?pageToken=n null",
            ], api.Calls.Skip(2).Select(c => $"{c.Method} {c.Path}{c.Query} {c.Body}"));
    }
}
