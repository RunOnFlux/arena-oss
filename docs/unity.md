# The Unity SDK (preview)

> **This is a preview: it has not been tried inside Unity.** Nobody has opened it in the editor or built a game with it yet. Its C#
> is built with what Unity 6 builds (C# 9, .NET Standard 2.1) and tested with .NET on Linux: against `arena dev`, a client plays the
> coins game beside other players. **Phones, IL2CPP and WebGL are unproven.** Tell us what breaks.

[`sdk/unity`](../sdk/unity) takes a player from your game to a running match: sign in, find a match, connect, join. It is plain C#
with no dependency and shows players nothing: your game draws. It has the names of the [Web SDK](web-sdk.md), and follows
[player-flow.md](player-flow.md), which explains each step. The game's server is not in Unity: write it in Go on our
[framework](framework.md), or bring your own.

## Which Unity

| Unity | Calls to FluxArena | Connecting to a match's server |
| --- | --- | --- |
| **6.7 LTS** or newer | Should work, not tried | Should work, not tried |
| 6.6 and older | Not supported | Not supported |
| WebGL, any | No: a browser gives C# no sockets | No |

Our framework's servers take TLS 1.3 only, and so does this SDK. Unity
[added it in 6.6](https://unity.com/releases/editor/alpha/6000.6.0a3), and
[did not bring it to 6.3 LTS](https://discussions.unity.com/t/unity-tls-1-3-websocket-handshake/1739288), so 6.7 is the first LTS
version that can connect. The SDK never falls back to an unchecked or older one.

## Install it

In Unity, **Window › Package Manager › + › Install package from git URL**, with the newest [version](https://github.com/RunOnFlux/arena-oss/tags),
v0.17.0 or later, for `<version>`:

```text
https://github.com/RunOnFlux/arena-oss.git?path=/sdk/unity#<version>
```

**Your build must offer `tcp-tls`.** On our framework it lists only the browsers' transports when nothing is said, so say all three:

```sh
bin/arena deploy --upload <folder> --project <prj_...> \
  --transport webtransport:/play --transport ws:/play --transport tcp-tls
```

A client without it gets `no_usable_transport`. For a build that is there already, *how players connect* in the console does the same.

## From sign-in to match

```csharp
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
```

- **Call the SDK from the main thread, with `await`.** Its answers and callbacks then come back to the main thread, because Unity
  [sends them there](https://docs.unity.com/en-us/engine/6000.3/manual/scripting/programming-distribute-work-threads/async-await-support/async-awaitable-continuations).
  Never block on it with `.Result` or `.Wait()`: the game would wait for itself.
- **Pass a `CancellationToken`**, such as `destroyCancellationToken`, or a wait goes on after the scene has ended. Cancelling
  `Matchmaking.Wait` leaves the ticket in the queue: call `CancelTicket` too.
- **A lost network** is an `HttpRequestException`; FluxArena's refusal is an `ArenaException` with a `Code` of [errors.md](errors.md).

`JsonValue` reads and writes JSON: a field that is missing is a value that does not `Exists`, so a chain of them never throws.
Your own messages may use any other JSON library.

## Signing in

`Auth` signs a guest in by an ID it makes for this device, and keeps both the ID and the session in the storage you give it.
`auth.Token` is what the other classes take: a token that works now, refreshed when it is about to end.

- **`PlayerPrefsStorage`** keeps them in Unity's PlayerPrefs, which are
  [not encrypted](https://docs.unity.com/en-us/engine/6000.3/script-reference/unityengine/playerprefs). The device ID is all that
  proves who a guest is: who reads it can play as them, and who deletes it is a new player. For another place, write an `IStorage`.
- Without a `Storage`, each start of the game is a new player.
- **Two copies of the game on one computer** must not share a session: a refresh token works once, and the second use signs the
  player out. Give the second another `StorageKey`.

## Connecting

`Connection.Join` needs a server that answers the join message, as our examples do. A game with its own protocol calls
`Connection.Connect` and says what it likes. Messages are text, one a line, so none may hold a line break: JSON never does.

**The server's certificate is checked by its hash.** It is self-signed and names no host; the assignment, which came from FluxArena,
says which one is right: `CertSha256`, or `NextCertSha256` around a [rotation](transports.md#rotation). Another certificate, or
one that has expired, is refused with `wrong_certificate`, and not tried again.

**To come back after a lost connection, `Join` again with the same assignment.** The seat is kept, and with our framework so is
what the server holds for the player:

```csharp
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
```

**Say something every few seconds**, such as a ping: a server drops a silent player. The client does the same: after 10 seconds without a
word from the server the connection counts as lost. If your server says less, set `ConnectOptions.Idle`.

If the match has more ports than one, `Join` and `Connect` use the first. For another, name it: `assignment.OnPort("query")`.

| `Code` | What to do |
| --- | --- |
| `expired` | The match is over: queue again |
| `no_usable_transport` | The build does not offer `tcp-tls`: see [Install it](#install-it) |
| `wrong_certificate` | What answered is not the match's server, or its certificate has expired by this device's clock. Queue again |
| `connect_failed`, `connection_lost` | Try again, then queue again. In a Unity older than 6.7: see [Which Unity](#which-unity) |
| `no_port` | The match has no port of that name: check the build's ports |
| `no_seat` | The assignment is another player's |
| Anything else | The server's reason for refusing, such as `bad_signature` |

**A game with its own UDP protocol** takes the address and the join token, and brings the rest itself:

```csharp
var udp = assignment.Find("udp") ?? throw new Exception("the build does not offer udp");
socket.Connect(udp.Host, udp.Port);
var seat = assignment.Seat(playerId); // show it to your server, which checks it
```

## Saves, leaderboards, lobbies and chat

They work as in the Web SDK, whose guide says what each is for and what it can be trusted with: [saves](web-sdk.md#saves),
[leaderboards](web-sdk.md#leaderboards), [lobbies](web-sdk.md#lobbies), [chat](web-sdk.md#chat). In C#:

```csharp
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
```

```csharp
var lobbies = new Lobbies(new LobbiesConfig { Api = api, PlayerId = playerId, Token = auth.Token });
var open = (await lobbies.List(mode: "duel")).Lobbies;
var lobby = open.Count > 0
    ? await lobbies.Join(open[0].LobbyId)
    : await lobbies.Create(new NewLobby { Name = "Ann's game", MaxPlayers = 4, Mode = "duel" });

// The owner's button: await lobbies.Start(lobby.LobbyId);
// Everyone waits here, the owner too: it keeps the lobby open, and ends when the match runs.
var started = await lobbies.Wait(lobby.LobbyId, l => Debug.Log($"{l.Members.Count} players"), destroyCancellationToken);
var joined = await Connection.Join(started.Assignment!, playerId);
```

```csharp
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
```

**Names and messages are written by players.** Show them with rich text turned off, or a player can change how your interface looks.

## Try it on your own computer

The package's sample, **Coins**, is one script. In a checkout of this repository, start the game and an opponent:

```sh
bin/arena dev examples/coins --transport tcp-tls --bots 1 --bot-cmd "go run ./bot"
```

In Unity, import the sample from the package's page in the Package Manager, put `CoinsSample` on an empty object of an empty scene and
press Play. It signs in, finds the match and runs to each coin. There is no scene to open: one that Unity never saved could be
wrong in ways we cannot see here.

## What is not here

Voice and text inside a match, netcode helpers, `udp` beyond its address, WebGL, and Unity as the game's server.

## How it is tested

`make test MOD=sdk/unity`, with .NET 10: the Web SDK's own cases for each class, against a stand-in of the API; the certificate
check against a TLS server, with a wrong, a rotated and an expired certificate; and on `arena dev` a race of coins, a lost connection, a
lobby, chat and a save. The Unity layer and the sample are compiled and run there against hand-written stand-ins of the few engine
types they use, which proves their logic and nothing about Unity.
