using System.Net.Sockets;
using UnityEngine;

namespace FluxArena.Tests.Guide;

// The code of docs/unity.md, which GuideTests compares with it.

public sealed class Game : MonoBehaviour
{
    private const string Api = "https://api.example.com";
    private Connection? connection;

    private async void Start()
    {
        var ct = destroyCancellationToken; // Unity wants it read before the object is destroyed
        try
        {
            var auth = new Auth(new AuthConfig { Api = Api, ClientKey = "ck_...", Storage = new PlayerPrefsStorage() });
            var playerId = (await auth.SignIn(ct)).PlayerId;

            var matchmaking = new Matchmaking(new MatchmakingConfig { Api = Api, PlayerId = playerId, Token = auth.Token });
            var ticket = await matchmaking.CreateTicket("default", ct);
            var match = await matchmaking.Wait(ticket.TicketId, onState: t => Debug.Log(t.State), ct: ct);

            var joined = await Connection.Join(match.Assignment!, playerId, ct: ct);
            connection = joined.Connection;
            connection.OnMessage = text => Debug.Log(JsonValue.Parse(text)["type"].Text);
            connection.OnClose = e => Debug.Log("disconnected: " + e.Message);
            connection.Send("{\"type\":\"ping\"}");
        }
        catch (ConnectException e)
        {
            Debug.Log(e.Code); // see Connecting
        }
        catch (ArenaException e)
        {
            Debug.Log(e.Code); // see errors.md
        }
    }

    private void OnDestroy() => connection?.Close();
}

public sealed class Others(Assignment assignment, string playerId, string api, Auth auth, CancellationToken ct) : MonoBehaviour
{
    private Connection? connection;

    public void Back(JoinedMatch first)
    {
        void Play(JoinedMatch joined)
        {
            connection = joined.Connection;
            connection.OnMessage = text => Debug.Log(text);
            connection.OnClose = async _ =>
            {
                try
                {
                    Play(await Connection.Join(assignment, playerId, ct: ct));
                }
                catch (Exception e)
                {
                    Debug.Log(e.Message); // `expired` or a refusal: the match is over
                }
            };
        }
        Play(first);
    }

    public void Udp(UdpClient socket)
    {
        var udp = assignment.Find("udp") ?? throw new Exception("the build does not offer udp");
        socket.Connect(udp.Host, udp.Port);
        var seat = assignment.Seat(playerId); // show it to your server, which checks it
    }

    public async Task SavesAndLeaderboards()
    {
        var player = new PlayerConfig { Api = api, PlayerId = playerId, Token = auth.Token };

        var saves = new Saves(player);
        var kept = await saves.Get("progress"); // null: no save yet
        try
        {
            await saves.Put("progress", "{\"level\":2}", Replaces.Version(kept?.Version ?? 0));
        }
        catch (ArenaException e) when (e.Code == "version_conflict")
        {
            // another device saved meanwhile: Get it, and decide which progress to keep
        }

        var boards = new Leaderboards(player);
        await boards.SetName("Ann");
        foreach (var rank in (await boards.Top("wins")).Scores) Debug.Log($"{rank.Place}. {rank.PlayerName}: {rank.Score}");
        var mine = await boards.Mine("wins"); // null without a score
    }

    public async Task Rooms()
    {
        var lobbies = new Lobbies(new LobbiesConfig { Api = api, PlayerId = playerId, Token = auth.Token });
        var open = (await lobbies.List(mode: "duel")).Lobbies;
        var lobby = open.Count > 0
            ? await lobbies.Join(open[0].LobbyId)
            : await lobbies.Create(new NewLobby { Name = "Ann's game", MaxPlayers = 4, Mode = "duel" });

        // The owner's button: await lobbies.Start(lobby.LobbyId);
        // Everyone waits here, the owner too: it keeps the lobby open, and ends when the match runs.
        var started = await lobbies.Wait(lobby.LobbyId, l => Debug.Log($"{l.Members.Count} players"), destroyCancellationToken);
        var joined = await Connection.Join(started.Assignment!, playerId);
    }

    public async Task Friends()
    {
        var chat = new Chat(new ChatConfig
        {
            Api = api, PlayerId = playerId, Token = auth.Token,
            OnMessage = m => Debug.Log($"{m.SenderId}: {m.Text}"),
            OnClose = e => Debug.Log("no more messages: " + e.Code), // `replaced`: another device took over
        });
        await chat.Start();
        var party = await chat.CreateParty(new[] { "p_ben" });
        await chat.Send(party.ChannelId, "ready?");
        // When the player leaves: chat.Close();
    }
}
