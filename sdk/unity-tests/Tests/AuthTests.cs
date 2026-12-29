using System.Globalization;

namespace FluxArena.Tests;

/// <summary>The Web SDK's auth.test.mjs.</summary>
public class AuthTests
{
    /// <summary>Answers sign-ins and refreshes; a refresh token works once, as the platform's does.</summary>
    private sealed class Identity
    {
        private readonly HashSet<string> used = [];
        private int n;

        public TimeSpan Life = TimeSpan.FromHours(1);
        public Func<(int, string)>? Refresh;
        public readonly FakeApi Api;

        public Identity() => Api = new FakeApi(Answer) { Takes = TimeSpan.FromMilliseconds(5) };

        private (int, string) Answer(Call c)
        {
            if (c.Path.EndsWith("/refresh"))
            {
                if (Refresh != null) return Refresh();
                lock (used)
                {
                    if (!used.Add(c.Body["refreshToken"].Text!)) return (401, """{"code":"refresh_reused"}""");
                }
            }
            var i = Interlocked.Increment(ref n);
            string In(TimeSpan t) => (DateTimeOffset.UtcNow + t).ToString("yyyy-MM-ddTHH:mm:ss.fffffff", CultureInfo.InvariantCulture) + "89Z"; // Go writes nanoseconds
            return (200, $$"""{"tokens":{"playerId":"p_1","accessToken":"at_{{i}}","accessTokenExpiresAt":"{{In(Life)}}","refreshToken":"rt_{{i}}","refreshTokenExpiresAt":"{{In(TimeSpan.FromDays(11))}}"} }""");
        }

        public Auth Make(IStorage? storage = null, Action<PlayerTokens>? again = null) => new(new AuthConfig
        {
            Api = "http://api.test/", ClientKey = "ck_1", Http = Api.Http, Storage = storage, OnSignedInAgain = again, StorageKey = Guid.NewGuid().ToString(),
        });
    }

    [Fact]
    public async Task AGuestSignsInOnceAndTheSameDeviceIdComesBackAfterSignOut()
    {
        var id = new Identity();
        var storage = new MemoryStorage();
        Auth Make() => new(new AuthConfig { Api = "http://api.test/", ClientKey = "ck_1", Http = id.Api.Http, Storage = storage });
        var auth = Make();
        Assert.Equal("at_1", (await auth.SignIn()).AccessToken);
        Assert.Equal("at_1", await auth.Token());
        Assert.Equal("Bearer ck_1", Assert.Single(id.Api.Calls).Auth);
        Assert.Equal("/v1/auth/players/anonymous", id.Api.Calls[0].Path);
        string Device(int call) => id.Api.Calls[call].Body["deviceId"].Text!;
        Assert.Matches("^[0-9a-f]{32}$", Device(0));
        await auth.SignOut();
        await auth.SignIn();
        Assert.Equal(Device(0), Device(1));
        await auth.SignOut(forgetDevice: true);
        await auth.SignIn();
        Assert.NotEqual(Device(0), Device(2));
        Assert.Equal("at_3", await Make().Token()); // the game's next start finds the session
        Assert.Equal(3, id.Api.Calls.Count);
    }

    [Fact]
    public async Task OneRefreshRunsAtATime()
    {
        var id = new Identity { Life = TimeSpan.FromSeconds(1) }; // always about to end
        var auth = id.Make();
        await auth.SignIn();
        Assert.Equal(["at_2", "at_2", "at_2"], await Task.WhenAll(auth.Token(), auth.Token(), auth.Token()));
        Assert.Equal(["anonymous", "refresh"], id.Api.Calls.Select(c => c.Path.Split('/').Last()));
    }

    [Fact]
    public async Task TwoAuthsOfOneStorageTakeTurns()
    {
        var id = new Identity { Life = TimeSpan.FromSeconds(1) };
        var storage = new MemoryStorage();
        Auth Make() => new(new AuthConfig { Api = "http://api.test/", ClientKey = "ck_1", Http = id.Api.Http, Storage = storage, StorageKey = "two" });
        await Make().SignIn();
        await Task.WhenAll(Make().Token(), Make().Token(), Make().Token());
        Assert.Single(id.Api.Calls, c => c.Path.EndsWith("/anonymous")); // no refresh token was used twice
    }

    [Fact]
    public async Task ACancelledCallDoesNotLoseTheRefreshItBegan()
    {
        var id = new Identity { Life = TimeSpan.FromSeconds(1) };
        var auth = id.Make();
        await auth.SignIn();
        using var stop = new CancellationTokenSource();
        var held = new TaskCompletionSource();
        id.Api.Held = held.Task;
        id.Life = TimeSpan.FromHours(1);
        var token = auth.Token(stop.Token);
        await Wait.Until(() => id.Api.Calls.Count == 2, "the refresh"); // its refresh token is used up now
        stop.Cancel();
        await Assert.ThrowsAnyAsync<OperationCanceledException>(() => token);
        held.SetResult();
        Assert.Equal("at_2", await auth.Token());
        Assert.Single(id.Api.Calls, c => c.Path.EndsWith("/anonymous"));
    }

    [Fact]
    public async Task ARefusedRefreshSignsTheGuestInAgainAndSaysSo_AServerErrorKeepsTheSession()
    {
        var (again, status) = (0, 503);
        var id = new Identity { Life = TimeSpan.FromSeconds(1), Refresh = () => (status, """{"code":"nope"}""") };
        var auth = id.Make(again: _ => again++);
        await auth.SignIn();
        Assert.Equal(503, (await Assert.ThrowsAsync<ArenaException>(() => auth.Token())).Status);
        Assert.Equal(0, again);
        status = 401;
        Assert.Equal("at_2", await auth.Token());
        Assert.Equal(1, again);
        Assert.Equal(id.Api.Calls[0].Body["deviceId"].Text, id.Api.Calls[^1].Body["deviceId"].Text);
    }

    [Fact]
    public async Task AStorageThatHoldsNonsenseIsANewSignIn()
    {
        var id = new Identity();
        var storage = new MemoryStorage();
        await storage.Set("fluxarena.tokens", "{cut of");
        Assert.Equal("at_1", await new Auth(new AuthConfig { Api = "http://api.test", ClientKey = "ck_1", Http = id.Api.Http, Storage = storage }).Token());
    }
}
