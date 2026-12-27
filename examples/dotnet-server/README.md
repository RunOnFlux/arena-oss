# A game server in C#

The [echo game](../echo-game) in C#, at Arena Contract level 1, on the contract's C# client ([`contract/csharp`](../../contract/csharp)).
It listens on its ports, tells the agent it is ready, takes matches, one on each port, admits the players whose seats the agent
accepts, answers them, and ends each match. Copy it to start a server of your own.

| File | What |
| --- | --- |
| [`Program.cs`](Program.cs) | The server, in the order it does things |
| [`Wire.cs`](Wire.cs) | What it and its players say to each other, over UDP: the echo game's |
| [`dotnet-server.csproj`](dotnet-server.csproj) | How it is published: with its .NET, for linux-x64, without ICU |

Build it with the .NET SDK, on Linux, macOS or Windows, and pack it as code ([guide](../../docs/deploy.md#a-native-linux-server)):

```sh
dotnet publish examples/dotnet-server -c Release -p:PublishDir="$PWD/out/"
bin/arena build out --runtime native --entry server
bin/arena check server.arenabundle        # needs Docker
```

`TestRuntimeImage/dotnet-passes-level-1` ([`images/runtime`](../../images/runtime)) runs it through the conformance suite.
