#nullable enable
using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>
    /// FluxArena's refusal: the HTTP status and the error code (option_not_allowed, vote_closed, ...; docs/errors.md). A Status of 0
    /// is no HTTP answer: a ticket that failed or a lobby that closed. A lost network is an HttpRequestException.
    /// </summary>
    public sealed class ArenaException : Exception
    {
        public int Status { get; }
        public string Code { get; }

        public ArenaException(int status, string code, string message) : base(message)
        {
            Status = status;
            Code = code;
        }
    }

    /// <summary>Which player makes the calls.</summary>
    public class PlayerConfig
    {
        /// <summary>The FluxArena API's URL.</summary>
        public string Api { get; set; } = "";

        /// <summary>The player, as Auth.SignIn answers it.</summary>
        public string PlayerId { get; set; } = "";

        /// <summary>Answers the player's current access token: <c>auth.Token</c>.</summary>
        public Func<CancellationToken, Task<string>>? Token { get; set; }

        /// <summary>What makes the calls; one shared by the whole SDK when left out.</summary>
        public HttpClient? Http { get; set; }
    }

    /// <summary>The calls of the public API.</summary>
    internal static class Api
    {
        private static readonly HttpClient Shared = new HttpClient();
        private static readonly HttpMethod Patch = new HttpMethod("PATCH");

        public static async Task<JsonValue> Call(PlayerConfig cfg, string method, string at, object? body, CancellationToken ct)
        {
            var token = await TokenOf(cfg, ct).ConfigureAwait(false);
            return await Call(cfg.Http, cfg.Api, token, method, at, body, ct).ConfigureAwait(false);
        }

        public static Task<string> TokenOf(PlayerConfig cfg, CancellationToken ct) =>
            (cfg.Token ?? throw new ArgumentException("Token is not set: give it auth.Token"))(ct);

        public static async Task<JsonValue> Call(HttpClient? http, string api, string bearer, string method, string at, object? body, CancellationToken ct)
        {
            using var request = new HttpRequestMessage(method == "PATCH" ? Patch : new HttpMethod(method), api.TrimEnd('/') + at);
            request.Headers.Authorization = new AuthenticationHeaderValue("Bearer", bearer);
            if (body != null) request.Content = new StringContent(JsonValue.Write(body), Encoding.UTF8, "application/json");
            int status;
            string text;
            bool ok;
            try
            {
                using var answer = await (http ?? Shared).SendAsync(request, ct).ConfigureAwait(false);
                status = (int)answer.StatusCode;
                ok = answer.IsSuccessStatusCode;
                text = answer.Content == null ? "" : await answer.Content.ReadAsStringAsync().ConfigureAwait(false);
            }
            catch (OperationCanceledException e) when (!ct.IsCancellationRequested)
            {
                throw new HttpRequestException($"{method} {at}: no answer in time", e);
            }
            catch (IOException e)
            {
                throw new HttpRequestException($"{method} {at}: {e.Message}", e);
            }
            var json = Read(text);
            if (!ok)
            {
                throw new ArenaException(status, json["code"].Text ?? status.ToString(CultureInfo.InvariantCulture), json["message"].Text ?? $"{method} {at}: {status}");
            }
            return json;
        }

        /// <summary>An answer that is not JSON has no fields: its status says enough.</summary>
        private static JsonValue Read(string text)
        {
            try
            {
                return JsonValue.Parse(text);
            }
            catch (FormatException)
            {
                return JsonValue.Parse("{}");
            }
        }

        /// <summary>Whether the same call may work a moment later: the network, or the platform for now.</summary>
        public static bool Passing(Exception e) => e is HttpRequestException || (e is ArenaException a && (a.Status >= 500 || a.Status == 429));

        public static string Escape(string s) => Uri.EscapeDataString(s);

        /// <summary>A query of the fields that are set.</summary>
        public static string Query(params (string name, string? value)[] fields)
        {
            var q = new StringBuilder();
            foreach (var (name, value) in fields)
            {
                if (string.IsNullOrEmpty(value)) continue;
                q.Append(q.Length == 0 ? '?' : '&').Append(Escape(name)).Append('=').Append(Escape(value!));
            }
            return q.ToString();
        }

        public static string? Number(long? n) => n?.ToString(CultureInfo.InvariantCulture);

        /// <summary>The API's enums as words: LOBBY_STATE_OPEN is "open".</summary>
        public static string Word(string name, string prefix) =>
            (name.StartsWith(prefix, StringComparison.Ordinal) ? name.Substring(prefix.Length) : name).ToLowerInvariant();

        /// <summary>A time of the API, or null for none or one that cannot be read.</summary>
        public static DateTimeOffset? Time(JsonValue v) =>
            DateTimeOffset.TryParse(v.Text, CultureInfo.InvariantCulture, DateTimeStyles.AssumeUniversal, out var t) ? t.ToUniversalTime() : (DateTimeOffset?)null;

        public static List<T> List<T>(JsonValue items, Func<JsonValue, T> read)
        {
            var list = new List<T>();
            foreach (var item in items.Items) list.Add(read(item));
            return list;
        }

        /// <summary>Waits for a task, or until ct is cancelled; the task itself goes on.</summary>
        public static async Task<T> WaitFor<T>(Task<T> task, CancellationToken ct)
        {
            if (!task.IsCompleted && ct.CanBeCanceled)
            {
                var stop = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
                using (ct.Register(() => stop.TrySetResult(true)))
                {
                    if (await Task.WhenAny(task, stop.Task).ConfigureAwait(false) != task)
                    {
                        Forget(task);
                        throw new OperationCanceledException(ct);
                    }
                }
            }
            return await task.ConfigureAwait(false);
        }

        /// <summary>A failure of a task nobody waits for any more is nobody's.</summary>
        public static void Forget(Task task) =>
            task.ContinueWith(t => t.Exception, CancellationToken.None, TaskContinuationOptions.OnlyOnFaulted | TaskContinuationOptions.ExecuteSynchronously, TaskScheduler.Default);
    }
}
