using System.Net;
using System.Text;

namespace FluxArena.Tests;

/// <summary>A call the SDK made.</summary>
public sealed record Call(string Method, string Path, string Query, string Auth, JsonValue Body);

/// <summary>A stand-in of the public API: answers each call with what answer says, and records it.</summary>
public sealed class FakeApi(Func<Call, (int Status, string Body)> answer) : HttpMessageHandler
{
    public List<Call> Calls { get; } = [];
    public HttpClient Http => new(this);

    /// <summary>What a call takes; none by default, so a test's steps follow each other at once.</summary>
    public TimeSpan Takes { get; init; }

    /// <summary>When set, an answer is held until this is done.</summary>
    public Task? Held { get; set; }

    /// <summary>Answers calls with these, in this order.</summary>
    public static FakeApi InOrder(params (int, string)[] answers)
    {
        var next = 0;
        return new FakeApi(_ => answers[next++]);
    }

    protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken ct)
    {
        var body = request.Content == null ? "null" : await request.Content.ReadAsStringAsync(ct).ConfigureAwait(false);
        var call = new Call(request.Method.Method, request.RequestUri!.AbsolutePath, request.RequestUri.Query, request.Headers.Authorization!.ToString(), JsonValue.Parse(body));
        lock (Calls) Calls.Add(call);
        var (status, text) = answer(call); // done, whether or not the answer still finds the client
        if (Takes > TimeSpan.Zero) await Task.Delay(Takes, ct).ConfigureAwait(false);
        if (Held is { } held) await held.WaitAsync(ct).ConfigureAwait(false);
        return new HttpResponseMessage((HttpStatusCode)status) { Content = new StringContent(text, Encoding.UTF8, "application/json") };
    }
}

public static class Wait
{
    /// <summary>Waits for a condition, 15 s at most.</summary>
    public static async Task Until(Func<bool> condition, string what)
    {
        for (var end = DateTime.UtcNow.AddSeconds(15); !condition(); await Task.Delay(5))
        {
            Assert.True(DateTime.UtcNow < end, "never: " + what);
        }
    }

    /// <summary>Time for something that must not happen to happen.</summary>
    public static Task Settle() => Task.Delay(60);
}
