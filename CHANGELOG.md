# Changelog

What each tagged version of `github.com/runonflux/arena-oss` changes for the games, clients and tools that use it.
Earlier versions are described by their tags' commits.

## Unreleased

Server code on runtimes (arena plan P2.8): a studio pushes its Go server as a code bundle, and FluxArena runs it in
its own runtime image, with no image per game. Additive: nothing of contract 1.2 changes.

- **Code bundles** (`launcher/bundle`): the `.arenabundle` format (a gzip tar, manifest first, plain files only, named
  by its SHA-256), its writer and capped reader; `launcher/bundle/schema`, the manifest's JSON Schema, for services
  that check a declared manifest without opening a bundle.
- **`arena build`** for Go: a static linux/amd64 binary in a bundle, reproducible.
- **The launcher's API** (`launcher/api/launcher.yaml`, package `launcherapi`): the agent's private paths under
  `/launcher/v1/` with `LAUNCHER_KEY`, which the runtime images' launcher calls for its desired state and to report.
- **The launcher** (`launcher`, `launcher/sandbox`): the process contract and the sandbox code runs under (an
  unprivileged user per game, no capabilities, no new privileges, a call filter, limits, Landlock where present).
- **The probe 0.2.0** (`images/probe`): what a node gives a container, as JSON.

## v0.5.0 (2026-12-21)

Arena Contract 1.2 and the agent 0.8.0 (arena plan P2.3 T06, Q16). Additive: a game that speaks contract 1.0 or 1.1
keeps working unchanged, and an agent before 0.8.0 keeps working with an Arena that gives seats after a match starts
(its game is not told of them, but admits the players by their seats).

- **The sample web game's image is `webgame-0.2.0`** (and `webgame-client-0.2.0`): late joiners, rejoins, the mode picker
  and the map vote below. Image tags are never moved, so 0.1.0 stays as it was.

- **Contract 1.2, seats after the start.** `GET /v1/match/seats?matchId&after&wait` long-polls the seats given in a
  running match: a late joiner (a queue with late join, backfill) or a player who left and rejoins (a queue with a
  rejoin window, `rejoin: true`), each with the player's `team`, `partyId` and `attrs`. `MatchSeats`, `SeatNotice`
  are new schemas; `match.json` is unchanged. `POST /v1/players/left` now also starts the rejoin window.
- **Conformance item 11** (advice, like item 10: no level depends on it): the game reads a seat given during its
  match. `mockgame` reads them and simulates the late player's join; `Misbehaviour.IgnoreSeats` fails item 11.
- **Agent 0.8.0** answers `slot.<id>.seats` (`AddSeatsRequest`, `AddSeatsReply`), keeps the seats with its match
  across its own restart, serves them to the game, and reports a player's leave as `MatchEvent.left`.
- **Web game example:** speaks contract 1.2: it reads the seats given during its match and tells its players who is
  joining late or coming back (the players' protocol's `seat` message), gives a rejoining player their dot back, and
  its page says when a ticket joined a match in progress (`joined: late_join`) or gave the seat back (`rejoin`). The
  echo game stays at contract 1.1, as a game unaware of 1.2.
- **Web SDK, first part** (`sdk/web`, `@fluxarena/sdk` 0.1.0, unpublished): `Matchmaking` with `queueOptions`,
  `createTicket` (a player's option choices), `getTicket`, `cancelTicket`, `vote`, and `wait` (through `VOTING` with
  the tally, to `HOST_ASSIGNED`); `joined`, `tally`, `byChooser`; `ArenaError`. TypeScript, no runtime dependency;
  `make test MOD=sdk/web`. The web game's page uses it for a mode picker and a map vote (shown only when the queue has
  such options), and `make gen` copies its module into the page.
- **Testkit:** `mockagent.Agent.AddSeats`, the driver's `POST /seats` and `Remote.AddSeats`, and
  `Observations.SeatReads`.
