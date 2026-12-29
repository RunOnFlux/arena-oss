#nullable enable
using System;
using System.Collections.Generic;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;
using FluxArena;
using UnityEngine;

/// <summary>
/// The coins game (examples/coins) as a client in Unity: it signs in, finds a match, joins it and runs to each coin, and comes back
/// by itself when the connection is lost. Put it on an empty GameObject of an empty scene, start
/// `arena dev examples/coins --transport tcp-tls --bots 1 --bot-cmd "go run ./bot"`, and press Play. It draws with OnGUI, so it needs
/// no other assets.
/// </summary>
public sealed class CoinsSample : MonoBehaviour
{
    /// <summary>Where arena dev says how to reach the game. On your own site, a file {"api": "https://…", "clientKey": "ck_…", "queue": "default"}.</summary>
    public string gameJson = "http://localhost:8787/arena.json";

    public string Status { get; private set; } = "Signing in";
    public string PlayerId { get; private set; } = "";
    public string Winner { get; private set; } = "";
    public int ComeBacks { get; private set; }

    private Connection? connection;
    private JsonValue state = JsonValue.Parse("{}");

    private async void Start()
    {
        try
        {
            await Play(destroyCancellationToken);
        }
        catch (OperationCanceledException)
        {
            // the scene ended
        }
        catch (Exception e) // ArenaException and ConnectException have a Code; docs/errors.md says what each means
        {
            Status = e.Message;
            Debug.LogException(e);
        }
    }

    private void OnDestroy() => connection?.Close();

    private async Task Play(CancellationToken ct)
    {
        using var http = new HttpClient();
        var game = JsonValue.Parse(await http.GetStringAsync(gameJson));
        var api = game["api"].Text ?? "";

        var auth = new Auth(new AuthConfig { Api = api, ClientKey = game["clientKey"].Text ?? "", Storage = new PlayerPrefsStorage() });
        PlayerId = (await auth.SignIn(ct)).PlayerId;

        Status = "Waiting for another player";
        var matchmaking = new Matchmaking(new MatchmakingConfig { Api = api, PlayerId = PlayerId, Token = auth.Token });
        var ticket = await matchmaking.CreateTicket(game["queue"].Text ?? "default", ct);
        var assignment = (await matchmaking.Wait(ticket.TicketId, ct: ct)).Assignment!;

        var over = false;
        while (!over)
        {
            // The same assignment again is how a player comes back: the server kept their seat and their coins.
            connection = (await Connection.Join(assignment, PlayerId, ct: ct)).Connection;
            Status = "Run to the coin";
            var ended = new TaskCompletionSource<bool>();
            connection.OnMessage = text => over |= Got(JsonValue.Parse(text));
            connection.OnClose = _ => ended.TrySetResult(true);
            while (!ended.Task.IsCompleted)
            {
                // A server takes a player it hears nothing from for 10 seconds for gone.
                connection.Send("{\"type\":\"ping\"}");
                await Task.WhenAny(ended.Task, Task.Delay(2000, ct));
                ct.ThrowIfCancellationRequested();
            }
            if (!over) ComeBacks++;
        }
    }

    /// <summary>A message of the server's. True when the match is over.</summary>
    private bool Got(JsonValue m)
    {
        switch (m["type"].Text)
        {
            case "state":
                state = m;
                var coin = new Dictionary<string, object?> { ["type"] = "move", ["x"] = m["coin"]["x"], ["y"] = m["coin"]["y"] };
                connection!.Send(JsonValue.Write(coin));
                return false;
            case "ended":
                Winner = m["winner"].Text ?? "";
                Status = Winner == "" ? "The race is over" : Winner == PlayerId ? "You won" : "You lost";
                return true;
            default:
                return false;
        }
    }

    private void OnGUI()
    {
        var size = Mathf.Min(Screen.width, Screen.height) - 40f;
        GUI.Label(new Rect(20, 0, Screen.width, 20), Status);
        GUI.Box(new Rect(20, 20, size, size), "");
        foreach (var p in state["players"].Items) Draw(p["at"], (p["id"].Text == PlayerId ? "You" : "Other") + ": " + (p["coins"].Number ?? 0), size);
        if (state["coin"].Exists) Draw(state["coin"], "Coin", size);
    }

    private static void Draw(JsonValue at, string label, float size)
    {
        var x = 20 + (float)(at["x"].Number ?? 0) / 100 * size; // the field is 100 by 100
        var y = 20 + (float)(at["y"].Number ?? 0) / 100 * size;
        GUI.Box(new Rect(x - 35, y - 12, 70, 24), label);
    }
}
