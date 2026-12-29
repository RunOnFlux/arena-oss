#nullable enable
using System;
using System.Collections.Generic;
using System.Globalization;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>A player's session.</summary>
    public sealed class PlayerTokens
    {
        public string PlayerId { get; }
        public string AccessToken { get; }
        public DateTimeOffset AccessTokenExpiresAt { get; }
        public string RefreshToken { get; }
        public DateTimeOffset RefreshTokenExpiresAt { get; }
        public bool NewPlayer { get; }

        internal PlayerTokens(JsonValue v)
        {
            PlayerId = v.Str("playerId");
            AccessToken = v.Str("accessToken");
            AccessTokenExpiresAt = Api.Time(v["accessTokenExpiresAt"]) ?? DateTimeOffset.MinValue;
            RefreshToken = v.Str("refreshToken");
            RefreshTokenExpiresAt = Api.Time(v["refreshTokenExpiresAt"]) ?? DateTimeOffset.MinValue;
            NewPlayer = v["newPlayer"].IsTrue;
        }
    }

    /// <summary>Where the device ID and the tokens are kept. In Unity: PlayerPrefsStorage.</summary>
    public interface IStorage
    {
        /// <summary>What is kept under a key, or null.</summary>
        Task<string?> Get(string key);
        Task Set(string key, string value);
        Task Remove(string key);
    }

    /// <summary>Keeps nothing past the end of the program: each start is a new player.</summary>
    public sealed class MemoryStorage : IStorage
    {
        private readonly Dictionary<string, string> kept = new Dictionary<string, string>();

        public Task<string?> Get(string key)
        {
            lock (kept) return Task.FromResult(kept.TryGetValue(key, out var v) ? v : null);
        }

        public Task Set(string key, string value)
        {
            lock (kept) kept[key] = value;
            return Task.CompletedTask;
        }

        public Task Remove(string key)
        {
            lock (kept) kept.Remove(key);
            return Task.CompletedTask;
        }
    }

    public sealed class AuthConfig
    {
        /// <summary>The FluxArena API's URL.</summary>
        public string Api { get; set; } = "";

        /// <summary>The game's client key (ck_...): it may ship inside the game.</summary>
        public string ClientKey { get; set; } = "";

        /// <summary>MemoryStorage when left out: give it one that lasts, or each start is a new player.</summary>
        public IStorage? Storage { get; set; }

        /// <summary>The prefix of what is stored; change it to keep several players on one device.</summary>
        public string StorageKey { get; set; } = "fluxarena";

        /// <summary>How long before its end an access token is refreshed.</summary>
        public TimeSpan RefreshBefore { get; set; } = TimeSpan.FromSeconds(60);

        /// <summary>Told when the session could not be refreshed and the guest signed in again with the device ID.</summary>
        public Action<PlayerTokens>? OnSignedInAgain { get; set; }

        public System.Net.Http.HttpClient? Http { get; set; }
    }

    /// <summary>
    /// A player's sign-in (docs/player-flow.md, step 1): a guest by the device's ID, kept signed in with the refresh token. A
    /// refresh token works once and using it twice signs the player out everywhere, so one refresh runs at a time in this program,
    /// and cancelling a call never cancels it. Two running copies of a game must not share a StorageKey.
    /// </summary>
    public sealed class Auth
    {
        private static readonly Dictionary<string, SemaphoreSlim> Turns = new Dictionary<string, SemaphoreSlim>();

        private readonly AuthConfig cfg;
        private readonly IStorage storage;
        private readonly object gate = new object();
        private Task<PlayerTokens>? running;

        public Auth(AuthConfig cfg)
        {
            this.cfg = cfg;
            storage = cfg.Storage ?? new MemoryStorage();
        }

        /// <summary>Signs the player in: the session kept on this device when there is one, else as a guest by the device's ID.</summary>
        public async Task<PlayerTokens> SignIn(CancellationToken ct = default)
        {
            ct.ThrowIfCancellationRequested();
            var caller = new Caller();
            var kept = await Kept().ConfigureAwait(false);
            if (kept != null && Fresh(kept)) return kept;
            Task<PlayerTokens> renewal;
            lock (gate)
            {
                if (running == null || running.IsCompleted) running = Renew(caller);
                renewal = running;
            }
            return await Api.WaitFor(renewal, ct).ConfigureAwait(false);
        }

        /// <summary>The current access token, refreshed when it is about to end. Pass it on: <c>Token = auth.Token</c>.</summary>
        public async Task<string> Token(CancellationToken ct = default) => (await SignIn(ct).ConfigureAwait(false)).AccessToken;

        /// <summary>Forgets the session. The device ID stays, so the same guest comes back; forgetDevice drops it too: a new player.</summary>
        public async Task SignOut(bool forgetDevice = false)
        {
            await storage.Remove(cfg.StorageKey + ".tokens").ConfigureAwait(false);
            if (forgetDevice) await storage.Remove(cfg.StorageKey + ".device").ConfigureAwait(false);
        }

        private async Task<PlayerTokens> Renew(Caller caller)
        {
            SemaphoreSlim? turn;
            lock (Turns)
            {
                if (!Turns.TryGetValue(cfg.StorageKey, out turn)) Turns[cfg.StorageKey] = turn = new SemaphoreSlim(1, 1);
            }
            await turn.WaitAsync().ConfigureAwait(false);
            try
            {
                var kept = await Kept().ConfigureAwait(false); // another Auth may have refreshed while this one waited
                if (kept != null && Fresh(kept)) return kept;
                if (kept != null && kept.RefreshTokenExpiresAt > DateTimeOffset.UtcNow)
                {
                    try
                    {
                        return await Keep(await Post("/v1/auth/players/refresh", "refreshToken", kept.RefreshToken).ConfigureAwait(false)).ConfigureAwait(false);
                    }
                    catch (ArenaException e) when (e.Status >= 400 && e.Status < 500 && e.Status != 429)
                    {
                        // Only the API's own refusal ends the session; a lost network or a server error does not.
                    }
                }
                var tokens = await Keep(await Post("/v1/auth/players/anonymous", "deviceId", await DeviceId().ConfigureAwait(false)).ConfigureAwait(false)).ConfigureAwait(false);
                if (kept != null && cfg.OnSignedInAgain != null) caller.Call(() => cfg.OnSignedInAgain(tokens));
                return tokens;
            }
            finally
            {
                turn.Release();
            }
        }

        private bool Fresh(PlayerTokens t) => t.AccessTokenExpiresAt - DateTimeOffset.UtcNow > cfg.RefreshBefore;

        private async Task<PlayerTokens?> Kept()
        {
            var s = await storage.Get(cfg.StorageKey + ".tokens").ConfigureAwait(false);
            if (string.IsNullOrEmpty(s)) return null;
            try
            {
                var t = new PlayerTokens(JsonValue.Parse(s!));
                return t.AccessToken != "" && t.RefreshToken != "" ? t : null;
            }
            catch (FormatException)
            {
                return null; // not ours, or cut off: sign in again
            }
        }

        private async Task<PlayerTokens> Keep(JsonValue tokens)
        {
            await storage.Set(cfg.StorageKey + ".tokens", tokens.ToString()).ConfigureAwait(false);
            return new PlayerTokens(tokens);
        }

        private async Task<string> DeviceId()
        {
            var id = await storage.Get(cfg.StorageKey + ".device").ConfigureAwait(false);
            if (!string.IsNullOrEmpty(id)) return id!;
            id = RandomId();
            await storage.Set(cfg.StorageKey + ".device", id).ConfigureAwait(false);
            return id;
        }

        /// <summary>128 random bits in hex. A guest's device ID is their only credential, so nobody may guess it.</summary>
        internal static string RandomId()
        {
            var bytes = new byte[16];
            using (var random = RandomNumberGenerator.Create()) random.GetBytes(bytes);
            var hex = new StringBuilder();
            foreach (var b in bytes) hex.Append(b.ToString("x2", CultureInfo.InvariantCulture));
            return hex.ToString();
        }

        private async Task<JsonValue> Post(string path, string field, string value)
        {
            var r = await Api.Call(cfg.Http, cfg.Api, cfg.ClientKey, "POST", path, JsonValue.Object((field, value)), CancellationToken.None).ConfigureAwait(false);
            return r["tokens"].Exists ? r["tokens"] : throw new ArenaException(200, "200", $"POST {path}: the answer has no tokens");
        }
    }
}
