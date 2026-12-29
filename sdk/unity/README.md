# FluxArena SDK for Unity (preview)

> **This is a preview: it has not been tried inside Unity.** Its C# is built for .NET Standard 2.1 and tested with .NET, outside
> Unity. **Phones, IL2CPP and WebGL are unproven.** Connecting to a match's server needs TLS 1.3, which Unity has from 6.6 on;
> Unity 6.3 has not. Please tell us what breaks.

C# for a game's client: sign a player in (`Auth`), find a match (`Matchmaking`) or a lobby (`Lobbies`), connect and join
(`Connection`), keep their progress (`Saves`), show who is best (`Leaderboards`), and write to friends (`Chat`). No dependency. The
guide is [docs/unity.md](https://github.com/RunOnFlux/arena-oss/blob/main/docs/unity.md).

| Folder | What |
| --- | --- |
| `Runtime/Client` | The SDK, plain C# without the engine |
| `Runtime/Unity` | What needs the engine: keeping the session in PlayerPrefs |
| `Samples~/Coins` | A script that plays the coins example |

Its tests are in [`sdk/unity-tests`](https://github.com/RunOnFlux/arena-oss/tree/main/sdk/unity-tests), outside the package:
`make test MOD=sdk/unity` runs them with .NET against stand-ins of the API and on `arena dev`, and compiles the Unity layer against
hand-written stand-ins of the engine's types. **Each file and folder here needs its `.meta` file**: Unity leaves out one without.
