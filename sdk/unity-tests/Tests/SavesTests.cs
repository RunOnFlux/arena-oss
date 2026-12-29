using System.Text;

namespace FluxArena.Tests;

/// <summary>The Web SDK's saves.test.mjs.</summary>
public class SavesTests
{
    private const string At = "\"updatedAt\":\"2026-12-26T12:00:00Z\"";

    private static Saves Make(FakeApi api) => new(new PlayerConfig { Api = "http://api.test/", PlayerId = "p_1", Token = _ => Task.FromResult("tok"), Http = api.Http });

    [Fact]
    public async Task ASaveGoesOutAsBase64AndComesBackAsTheSameBytes()
    {
        var bytes = Enumerable.Range(0, 100_000).Select(i => (byte)i).ToArray();
        var level = Convert.ToBase64String(Encoding.UTF8.GetBytes("level 1"));
        var api = FakeApi.InOrder(
            (200, $$$"""{"save":{"playerId":"p_1","slot":"main","version":1,"size":100000,{{{At}}}}}"""),
            (200, $$$"""{"save":{"playerId":"p_1","slot":"main","version":1,"size":7,{{{At}}},"blob":"{{{level}}}"}}"""));
        var saves = Make(api);
        var wrote = await saves.Put("main", bytes, Replaces.Version(0));
        Assert.Equal(("main", 1L, 100_000L, new DateTimeOffset(2026, 12, 26, 12, 0, 0, TimeSpan.Zero)), (wrote.Slot, wrote.Version, wrote.Size, wrote.UpdatedAt!.Value));
        var put = api.Calls[0];
        Assert.Equal(("PUT", "/v1/players/p_1/saves/main", "Bearer tok"), (put.Method, put.Path, put.Auth));
        Assert.Equal(0, put.Body["expectedVersion"].Number);
        Assert.Equal(bytes, Convert.FromBase64String(put.Body["blob"].Text!));
        var read = await saves.Get("main");
        Assert.Equal(("level 1", 1L), (read!.Text, read.Version));
    }

    [Fact]
    public async Task ASlotWithNoSaveIsNull_AListIsEmpty_AnEmptySaveHasNoBytes()
    {
        var saves = Make(FakeApi.InOrder(
            (404, """{"code":"not_found","message":"the slot holds no save"}"""),
            (200, "{}"),
            (200, $$$"""{"save":{"playerId":"p_1","slot":"main","version":3,{{{At}}}}}""")));
        Assert.Null(await saves.Get("main"));
        Assert.Empty(await saves.List());
        var empty = await saves.Get("main");
        Assert.Equal((0L, ""), (empty!.Size, empty.Text));
    }

    [Fact]
    public async Task AConflictAndALimitAreArenaExceptionsWithThePlatformsCode()
    {
        var api = FakeApi.InOrder((409, """{"code":"version_conflict"}"""), (429, """{"code":"saves_max_bytes"}"""));
        var saves = Make(api);
        Assert.Equal("version_conflict", (await Assert.ThrowsAsync<ArenaException>(() => saves.Put("main", "{}", Replaces.Version(1)))).Code);
        Assert.Equal("saves_max_bytes", (await Assert.ThrowsAsync<ArenaException>(() => saves.Put("main", "{}", Replaces.Whatever))).Code);
        Assert.True(api.Calls[1].Body["overwrite"].IsTrue);
        Assert.False(api.Calls[1].Body["expectedVersion"].Exists);
    }

    [Fact]
    public async Task ADeletionSaysWhatItDeletes()
    {
        var api = FakeApi.InOrder((204, ""), (204, ""));
        var saves = Make(api);
        await saves.Delete("main", Replaces.Version(2));
        await saves.Delete("main", Replaces.Whatever);
        Assert.Equal(["DELETE /v1/players/p_1/saves/main?expectedVersion=2", "DELETE /v1/players/p_1/saves/main?overwrite=true"], api.Calls.Select(c => $"{c.Method} {c.Path}{c.Query}"));
    }
}
