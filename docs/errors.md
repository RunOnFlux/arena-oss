# Every error code, its cause and its fix

Search this page for the code you got. Each table is one place an error comes from, in the order you meet them: building,
the API and the MCP tools, the build's check, a running server, a player's join.

An API error is `{"code", "message", "requestId"}`; a tool's adds `next`, what to do now. **Branch on `code`, read `message`**:
it names the value that was wrong. The same code can appear in two tables, with another cause.

Related: [ai-agents.md](ai-agents.md), [arena-dev.md](arena-dev.md), [deploy.md](deploy.md), [game-server.md](game-server.md).

## The `arena` CLI

It exits 0 when all went well, 1 when the work failed, and 2 when it was called wrongly or could not start.

| Message | Cause | Fix |
| --- | --- | --- |
| *the Go toolchain (go) is not on PATH* | `arena build` compiles with your Go | Install Go, then open a new shell |
| *is not a main package* | The folder is a library | Point it at the folder with your `func main` |
| *is not a Go package* | `arena dev` builds Go | Start another language's server with `--cmd "<command>"` |
| *the server has not said hello* | `arena dev` started the server, and it did not call the agent | Call `POST <AGENT_URL>/v1/hello` ([game-server.md](game-server.md)), or use [the framework](framework.md). A level 0 server plays on staging only |
| *it did not confirm match …* | The server took a match and never answered `ready` with its `matchId` | Send it as soon as the match can be joined |
| *port … is taken: the page is on …* | Another program, often another `arena dev`, has the port | Use the printed one, or `--port <n>` |
| *arena dev plays no …*, *no such operation in arena dev* | The stand-in plays simple matches only | [What only staging plays](arena-dev.md#matches) |
| *it needs cgo* | A package in the server uses C code | Use pure Go packages, compile it yourself and send it with [`--runtime native`](deploy.md#a-native-linux-server), or send an image ([deploy.md](deploy.md#the-image)) |
| *not a Linux program (ELF)*, *not a linux/amd64 executable* | `arena build --runtime native` takes a linux/amd64 program | Build the server for linux/amd64, and point `--entry` at the program itself |
| *needs GLIBC_…, and the runtime has …* | The server was built on a newer system than the runtime | Build it on Debian 13, Ubuntu 24.04 or an older system |
| *…, which is not in the runtime: put it in the bundle* | It needs a library the runtime does not have | Copy the library beside the server's program |
| *current directory is contained in a module that is not one of the workspace modules* | A `go.work` in a parent folder | Set `GOWORK=off`, or `go work use .` |
| *its server is not executable* | A bundle made on Windows by a CLI of v0.9.1 or before | Update the CLI and build again |
| *is not a bundle arena build would write: bad bundle: …* | The file is damaged, or something else wrote it | Build again. The [rules](#a-bundles-rules) say which one it broke |
| *ARENA_TOKEN is not set* | `arena deploy` and `arena release` act as you or your agent | Put the token in `ARENA_TOKEN` |
| *which game?* | No game was named | `--project <prj_...>`, `ARENA_PROJECT`, or `project` in [`arena.toml`](deploy.md#keep-the-settings-in-arenatoml) |
| *arena.toml, line …* | A key it does not know, or a wrong value, on that line | Correct it. The [keys](deploy.md#keep-the-settings-in-arenatoml) are the names of the flags |
| *arena.toml: it is saved as UTF-16* | An older PowerShell's `>` writes UTF-16 | Save it as UTF-8 |
| *an image's port is* `<number>…` | An image names its ports' numbers; code does not, since its runtime numbers them | `--port 7001/udp:game` with `--image`, `--port udp:game` with `--upload` |
| *stopped waiting*, *had not ended after …* | `--wait` was stopped, or its time ran out. The check or the release goes on | Run the same command again to follow it, with a longer `--wait-timeout` if need be |
| *The release may have started* | The connection broke before FluxArena answered | Run the same command again: it starts no second release |
| *the studio wants a member to confirm this release* | An agent's release to production | Have a member confirm it in the console, **Developers › AI agents**, then run the command it printed |
| *--upload-only adds no build* | It was given `--wait` or a build's setting | Leave them out, and give them when you add the build |
| *there is no docker command*, *Docker … does not answer* | `arena check` runs your server in Docker | Install or start Docker, or skip the check: FluxArena runs it before a release |
| *Docker runs Windows ones here* | Docker Desktop is in Windows container mode | Switch it to Linux containers |
| *the image … is not on this machine, and this arena is no release* | An `arena` built from a commit between releases | `make image-agent image-runtime-go` (`image-runtime` for a native server) in that checkout, or install a release |

### A bundle's rules

`arena build` never breaks these. You see one when another tool wrote the bundle or the file was damaged, from the CLI, or
as `bad_bundle` from a server. The fix is always to build again with `arena build`.

| Rule | What was found |
| --- | --- |
| `gzip` | Not one valid gzip file |
| `tar` | The archive is damaged or cut off |
| `manifest-first` | `arena-bundle.json` is not the first entry |
| `manifest-size` | The manifest is over 64 KiB |
| `manifest` | A field of the manifest is missing, unknown or wrong |
| `link` | A symbolic or hard link |
| `special` | A device, a pipe, or anything that is neither file nor folder |
| `sparse` | A sparse file |
| `absolute` | A name that starts with `/` |
| `dot-dot` | A name with `..` in it |
| `name` | A name with a backslash or a control character, or that is not clean |
| `component-too-long` | A file or folder name over 255 bytes |
| `path-too-long` | A path over 4,096 bytes |
| `duplicate` | The same name twice |
| `no-parent` | A file before its folder |
| `dir-size` | A folder with bytes of its own |
| `too-many-files` | More entries than the manifest says |
| `too-many-bytes` | More bytes than the manifest says |
| `count-mismatch` | Fewer entries or bytes than the manifest says |
| `entry-missing` | The manifest's `entry` is not a file of the bundle |
| `trailing-data` | Something follows the archive |
| `cap-files` | More files than a server takes |
| `cap-bytes` | More unpacked bytes than a server takes |

## The API and the MCP tools

### Who you are and what you may do

| Code | Cause | Fix |
| --- | --- | --- |
| `unauthenticated` | The token is missing, unknown, revoked or expired. From an MCP client: HTTP 401 | Ask a member for a new agent token. Put it in the client's settings and restart the client |
| `player_banned` | The studio, or FluxArena, banned this player from the game's environment. The answer's `until` is when the ban ends; without it, it has no end | Tell the player, and until when; don't sign them in again. A member lifts a ban in the console, Players › Bans |
| `not_banned` | The player has no ban to lift: it ended, or somebody lifted it | Nothing |
| `player_deleting` | The player's data is being deleted, so they can't sign in or call | Tell the player. Once it is deleted, signing in again makes them a new player |
| `player_deleted` | Your backend wrote for a player whose data was deleted. `until` is how long that is refused | Stop writing for them. A player of your own who comes back before `until` needs a new ID |
| `privacy_request_off` | A player asked for their data, or for its deletion, in a game that doesn't take such requests from players | Point the player to you: a member or your backend can ask. Or turn it on in the console |
| `export_not_ready` | The export is still being gathered | Read the request until it is done, then the export |
| `permission_denied` | The token's role lacks the right, or an agent may never make this call | Ask a member to do it, or to connect the agent with a higher role |
| `agent_not_allowed` | An agent asked for a server key, or an agent limited to some games for a new game | A member does it in the console |
| `module_not_enabled` | The game has the feature off, such as hosting or matchmaking | `enable_module`, or the console |
| `confirmation_required` | The studio wants a member to confirm this call | Tell the user the confirmation's ID. Once they confirmed, make the same call with `confirmation_id`, or `arena release` with `--confirmation` |
| `confirmation_invalid` | The confirmation is pending, declined, expired or used, or the arguments changed | `get_confirmation` says which. Pending: wait for the member. Used: the call was made, so look at what it did. Declined, expired or other arguments: make the call without `confirmation_id` to ask for a new one |
| `two_step_required` | A member's own session needs a fresh two-step code | The member enters one |
| `two_step_setup_required` | The studio asks for a two-step code and this member has none | They set one up under **Your account › Security**. Declining needs none |
| `provider_off` | The game does not sign players in this way | Use another sign-in, or have a member switch it on |

### Any call

| Code | Cause | Fix |
| --- | --- | --- |
| `invalid_argument` | A field is missing, unknown or wrong; `message` names it | Correct it. Field names are lowerCamel in the API and snake_case in the tools |
| `not_found` | No such thing, or it is in a game your token does not see | Check the ID, then `list_games` |
| `not_available` | This kind of alert has no figures yet, so its rule cannot be set | Use a kind `list_alerts` shows with `available` true |
| `already_exists` | It is there already | Read the one that exists |
| `failed_precondition` | The state does not allow it now; `message` says why | Do what it says first |
| `out_of_range` | A value past what is allowed | Give one inside the range |
| `aborted` | Something else changed it at the same time | Read it again, then repeat the call |
| `rate_limited` | Too many calls in a short time | Wait as long as the `Retry-After` header says |
| `resource_exhausted` | A limit is reached; `message` names it | Remove what you don't need, or ask FluxArena to raise it |
| `request_too_large` | The body is too large | Send less. A bundle goes to its upload links, never in a call |
| `deadline_exceeded` | The call took too long. **It may still have worked** | Read before you repeat it |
| `unavailable` | A part of FluxArena does not answer | Try again in a minute |
| `cancelled` | Your side hung up | Call again |
| `unimplemented` | It is not available yet | Do without it |
| `internal`, `unknown`, `data_loss` | A fault of ours | Try once more, then send FluxArena the `requestId` |

| Code | Cause | Fix |
| --- | --- | --- |
| `plan_required` | The tool changes something important and had no dry run | Call it with `dry_run: true`, then again with the `plan` it answered |
| `plan_stale` | The arguments or the state changed since the dry run | Do the dry run again |

### Uploading code

| Code | Cause | Fix |
| --- | --- | --- |
| `bad_manifest` | The `manifest` given is not the bundle's `arena-bundle.json` | Copy it whole: `tar -xzOf <bundle> arena-bundle.json`. `arena deploy` does it for you |
| `bad_sha256` | `sha256` is not 64 lower-case hex digits | `sha256sum <bundle>`; in PowerShell `(Get-FileHash <bundle>).Hash.ToLower()` |
| `bad_size` | `bytes` is not the file's size | Give the size of the `.arenabundle` file |
| `too_large` | The bundle, its files or a part is over the limit in `message` | Make the bundle smaller, or ask for a higher limit |
| `storage_full` | The game's stored code is at its limit | Delete code versions no build needs |
| `uploads_off` | Uploads are switched off for this game | Ask FluxArena |
| `too_many_uploads` | The day's uploads are used up | Wait until tomorrow (UTC). A bundle that is stored already is still taken |
| `parts_missing` | The upload was completed before every part arrived | `upload_code` with `upload_id` gives fresh links for the missing ones |
| `hash_mismatch` | The bytes that arrived are not the ones declared | Start again. Send with `--data-binary`, never `-d`, and through no PowerShell pipe before version 7.4, which changes bytes |
| `size_mismatch` | A part has fewer bytes than its size | Send that part whole again |
| `expired` | The upload has ended | Start another |
| `bad_token` | The upload link is wrong or too old | Ask for fresh links with `upload_id` |
| `wrong_address` | A download link used by another machine | Not yours to use |
| `range_not_satisfiable` | A download asked for bytes past the end | Not yours to use |
| `store_unavailable` | The code store does not answer | Try again; what was sent is kept |
| `code_unavailable` | The code version is blocked or deleted | Upload the bundle again; if it is blocked, ask FluxArena |
| `code_not_found` | No such code version in this game | Use the ID the upload answered, with the same game |
| `in_use` | An environment runs this code version, or it is pinned | Release another build first |

### Uploading a browser game

The codes above, and these for what is in the ZIP. `message` names the file.

| Code | Cause | Fix |
| --- | --- | --- |
| `web_zip` | It is not a valid ZIP, or a file in it is damaged | Make the ZIP again, or let `arena deploy --web` make it |
| `web_index_html` | There is no `index.html` at the top | Zip what is in your build folder, not the folder itself |
| `web_name` | A file's name is absolute, has `..` or a backslash, or cannot be in a link | Rename it. Some old Windows tools write backslashes: use `arena deploy --web` |
| `web_special` | A link, a device or an encrypted file | Put the file itself in, without a password |
| `web_duplicate` | Two files differ only in upper and lower case, or one is there twice | Rename or remove one |
| `web_files_max`, `web_bytes_max` | More files, or more bytes once unpacked, than the limit | Leave out what players do not load, such as source maps |
| `web_held` | FluxArena took the game off its links; `message` says why | Ask FluxArena |

### Adding a build

| Code | Cause | Fix |
| --- | --- | --- |
| `bad_settings` | Two settings don't go together, or one is out of range | `message` names it. Leave out what you are not sure of |
| `mutable_tag` | The image's tag moves, such as `latest` | Push a tag of its own for every version, and deploy that |
| `not_amd64` | The image has no `linux/amd64` | `docker buildx build --platform linux/amd64 … --push` |
| `image_unreadable` | The registry gives no such image without a login | Check the name and tag, and make the image public, or have a member give the game its registry's login |
| `unknown_runtime` | The bundle's runtime is not offered | The message lists those that are. Send an image for another |
| `too_large_for_size` | The bundle needs more room than this server size has | `--size m` or `l`, or a smaller bundle |

### Releasing

| Code | Cause | Fix |
| --- | --- | --- |
| `check_failed` | The build failed its check; `message` says at what | See [the check](#a-builds-check). Fix the server, then add a **new** build |
| `release_in_progress` | Another release is moving servers | `get_release` with `wait_seconds`, or roll back to the build it moves from |
| `already_current` | The environment runs this build | Nothing to do |
| `releases_per_day` | The day's releases are used up. A failed one and a roll back don't count | Wait, or use the other environment |
| `moves_per_month` | The month's server moves are used up | Release with the mode `at_renewal`: `--mode at-renewal --compatible` with the CLI |
| `now_not_offered` | The mode `now` ends matches, and your plan does not have it | Leave `mode` out |
| `at_renewal_not_offered` | Only the code changes, so there is nothing to wait for | Leave `mode` out |
| `compatible_required` | At renewal, both builds take matches for a while | Set `compatible` if the new build plays with old clients; else another mode |
| `no_regions` | The environment has no region on | `set_region`, or the console |
| `needs_reserved_servers` | The build runs only on servers reserved for the game, and the game has none here | Ask FluxArena to reserve servers, or upload the server's code in size S, M or L |
| `reservation_limit` | The request is for more servers than one reservation may have, or reserving is not open for your game yet | Ask for fewer servers, or ask FluxArena |
| `reservation_differs` | The build needs more than the servers reserved for the game have | Ask for the reservation again with this build. The one in force stays until the new one is approved |
| `region_reserved` | Servers are reserved, or asked for, in the region you want to switch off | End the reservation or withdraw the request first |
| `price_changed` | The price is no longer the one you were shown | Read the reservation again, then confirm it |
| `over_spend_cap` | The game's reserved servers alone would cost as much as the spending cap, so no match could start | Set a higher cap, or reserve fewer servers |
| `first_build_failed` | The environment's first build failed, and its test server is kept | Ask FluxArena |
| `no_previous_build` | There is nothing to roll back to | `release` any build |
| `tag_moved` | The older build's image tag now points elsewhere | Tell the user first. Then `rollback` with `allow_moved_tag` |

### Paying

| Code | Cause | Fix |
| --- | --- | --- |
| `out_of_credit` | The studio's balance is used up, so no new match of any of its games starts and no servers can be reserved. Running matches play on. Reserving servers is refused with this code also while a payment is disputed with your bank | Have a member who manages billing top up in Billing › Payment. For a disputed payment, ask FluxArena. More in [billing.md](billing.md) |
| `billing_off` | FluxArena doesn't charge yet, so there is no balance to read or to top up | Nothing. Your games run as before |
| `payments_unavailable` | No payment can be made at the moment. Nothing was charged | Try again later. The balance you have still counts |

### Queues, tickets and matches

| Code | Cause | Fix |
| --- | --- | --- |
| `invalid_queue_config` | The config breaks its schema; `message` says where | `queue_format` has the schema and presets that work |
| `invalid_queue_name` | Names are lower-case words with dashes | Such as `ranked-duel` |
| `queues_max` | The environment has as many queues as it may | `delete_queue` one |
| `queue_built_in` | The built-in `default` can't be deleted | Save a queue under that name to replace it |
| `simulation_busy` | Another simulation runs | Try again in a moment |
| `no_recorded_tickets` | The queue had no tickets to replay | Name a `scenario` |
| `test_match_too_large` | The queue's match is too large for bots | Test with a queue of smaller matches |
| `tickets_max_per_player` | The player has a ticket open already | Cancel that one, or go on waiting for it |
| `tickets_max_per_project` | The environment has too many open tickets | Wait; cancel tickets nobody waits for |
| `tickets_in_flight` | FluxArena has too many open tickets | Try again shortly |
| `missing_attribute` | The queue reads something the player's ticket lacks | Send the attribute or the latencies `message` names |
| `option_not_allowed` | The queue has no such option or value for players | Read the queue's options first |
| `vote_closed` | The vote is over, or there is none | Go on reading the ticket |
| `vote_not_allowed` | That value is not in the vote | Vote for one of `vote.options` |
| `no_ready_server` | No free server for the match yet. One may be on its way | Ask again after a few seconds. Matchmaking does so by itself. If it goes on, `status` shows regions that have no server for your build |
| `spend_cap_reached` | The game has spent as much as its daily or monthly cap allows, so no new match starts. Running matches play on | Wait until the day or month (UTC) is over, or have a member who manages billing raise the cap in Billing › Usage |
| `matches_max_platform`, `players_max_platform` | FluxArena runs as many matches, or has as many players in them, as it takes now. Running matches play on | Ask again after a while. Matchmaking does so by itself |
| `matches_max_region`, `players_max_region` | The same, in every region you asked for | Ask again after a while, or for another region |
| `match_ended` | The match is over | Queue again |
| `match_full` | No free seat | Queue for another match |
| `match_not_alone` | The game can't end one match, and its server has others that ending it would stop too | End it from the game, wait until it is the server's only match, or [let your game end one match](game-server.md#matches-ended-from-outside): with our Go framework, build again with its newest version |
| `already_seated` | The player has a seat in that match | Use the seat they have |
| `not_seated` | The player has no seat to come back to, or none to be kicked from | Queue as a new player. For a kick: read the match's players again |
| `kicked` | The player was kicked from that match, and does not come back to it | Tell the player. They may queue for another match |
| `not_hosted_here` | The match runs on a server of your own, which FluxArena cannot reach | Remove the player there |
| `rejoin_window_passed` | They left too long ago | Queue again |

A ticket that ends without a match gives its `reason`:

| Reason | Cause | Fix |
| --- | --- | --- |
| `expired` | Nobody to play with in time | Queue again. Alone in a test, use a queue whose match takes one player |
| `no_regions` | The game has no region on | `set_region` |
| `player_banned` | The player, or one of their party, was banned while they waited | The others may queue again |
| `queue_deleted` | The queue was deleted | Queue in another |
| `player_left_vote` | Someone left during the vote | The others are queued again by themselves |
| `vote_lost` | The vote could not be read | The players are queued again by themselves |
| `placement_lost` | FluxArena stopped looking for a server halfway | The players are queued again by themselves |
| `webhook_failed` | Your own server address gave no server for the match, three times | The players are queued again by themselves. See that it answers [as it should](own-servers.md#the-answer) |
| `webhook_address_private` | Your own server address is not on the public internet | Give your game an address that is, then queue again |

### Webhooks

Of the calls on your game's [webhooks](webhooks.md). What went wrong with a request to your backend stands in words on the webhook's page.

| Code | Cause | Fix |
| --- | --- | --- |
| `webhook_address_refused` | We can't send to that address: it is not `https://`, holds a password or a `#`, is too long, or is an IP address that is not on the public internet. `message` says which | Give another address |
| `webhooks_max_per_game` | The game has as many webhooks as it may | Delete one, or send several events to one address |
| `webhook_not_on` | Events can't be sent again to a webhook that is paused or switched off | Turn it on first |
| `webhook_event_gone` | The event is no longer kept, so it can't be sent again | Read the match from the API |
| `rate_limited` | More test events in a minute than we send | Wait a little |

### Chat and the live connection

| Code | Cause | Fix |
| --- | --- | --- |
| `chat_message_max_bytes` | The message is longer than the game allows; `message` says how long it may be | Shorten it |
| `chat_message_refused` | The game's word filter refuses the message | Let the player write it another way |
| `chat_messages_per_day` | The game's channels took as many messages today (UTC) as they may | Ask us for more, if that is what your game needs |
| `chat_channel_max_members` | The channel has as many players as it may | Make another channel |
| `chat_player_max_channels` | The player is in as many channels as they may | Leave one first |
| `replaced` | The live connection ended because the player opened too many: another tab or device took its place | Tell the player where they are playing now; `start` a new `Chat` when they come back to this one |
| `player_banned` | The live connection ended because the player was banned (close code 4405) | Tell the player. Don't connect again |
| `bad_message` | The live connection did not understand its client | Use a newer SDK, or in your own client send only `auth` |
| `upgrade_required` | `/v1/realtime` was called as an ordinary request | Open it as a WebSocket |

### Voice and text in a match

| Code | Cause | Fix |
| --- | --- | --- |
| `comms_off` | The match has neither voice nor text: its queue or lobby says nothing of `comms`, the game server turned both off, or Voice and Chat are not enabled | Enable the module in the console, and set the queue on its Voice page, or add `comms` to the queue's config |
| `comms_unavailable` | The match's server cannot carry voice, or did not answer | Play on without it. A server started before voice existed gets it with its next release |
| `comms_full` | As many players are connected as one match may have | Players only watching need no connection |
| `match_ended` | The match is over | Nothing: voice ends with it |
| `connect_failed` | The player's network blocks UDP | Play on without voice |
| `comms_unsupported` | The browser cannot encrypt voices | Use a current browser. Voice is tested in Chrome, and not yet in Firefox or Safari |
| `bad_offer` | The WebRTC offer is not one the server can answer | With a client of your own: one audio line to send, more to hear, a data channel named `chat` |
| `off` | Text is off in this match: `say` was refused | As `comms_off` |
| `invalid`, `too_long`, `rate_limited`, `filtered` | `say` was refused: the message is empty or not text, too long, one too many in a short time, or has a word or link your filter refuses | Show the player why |

### Leaderboards

What each means for a game, and how to use leaderboards: [web-sdk.md](web-sdk.md#leaderboards). A score counts as a write of the
player's data too: `writes_per_player` and `storage_max_bytes` are under [saves](#players-saves).

| Code | Cause | Fix |
| --- | --- | --- |
| `leaderboard_source` | The leaderboard takes its scores from somewhere else: match results, your backend's server key, or the player's own device | Send them from there, or make a leaderboard with the source you want |
| `score_out_of_bounds` | The score is outside the leaderboard's limits, or the player's total would be past 2^53 | Check how the score is worked out; the limits are on the leaderboard's page in the console |
| `leaderboards_max_per_environment` | The environment has as many leaderboards as it may | Delete one that nobody reads |

### Lobbies

| Code | Cause | Fix |
| --- | --- | --- |
| `lobby_full` | Every seat is taken | Join another lobby, or wait until someone leaves |
| `lobby_closed` | The lobby has ended: it was closed, or everyone left | Open or join another |
| `lobby_starting` | The lobby is getting its server just now, and does not change meanwhile | Try again in a moment |
| `lobby_no_seat` | The player has no seat in the lobby, or did not confirm it in time | Join it again |
| `lobby_empty` | Nobody has a confirmed seat, so there is no match to start | Let the players join and confirm, then start |
| `lobby_not_invited` | The lobby is private and the player was not invited | Its owner invites them |
| `lobby_not_private` | An invite to a lobby that anyone may join | Give the player the lobby's ID, and its password if it has one |
| `lobby_password_wrong` | The lobby has a password, and it was missing or wrong | Ask the player for it again |
| `lobby_password_tries` | Too many wrong passwords for this lobby | Wait, then try again |
| `lobby_invites_max` | The lobby has invited as many players as it may; `message` says how many | Open a lobby without invites, with a password |
| `lobby_own_hosts` | The game runs its matches on its own servers, which lobbies cannot start | Use queues for that game, or run its servers with us |
| `lobby_start_interrupted` | The start stopped before a server was found | Start again: no match was made |
| `lobbies_max_per_player` | The player has a seat in as many lobbies as they may | Leave one first |
| `lobbies_max_per_project` | The game has as many lobbies open as it may; `message` says how many | Close the ones nobody uses |

### Players' saves

What each means for a game, and how to use saves: [web-sdk.md](web-sdk.md#saves). [Keys](web-sdk.md#keys) share the last three. The
limits on keys and on the live config answer `resource_exhausted`, whose `message` names the limit.

| Code | Cause | Fix |
| --- | --- | --- |
| `version_conflict` | The save is not the version you named: another device wrote or deleted it since, or your own write arrived and its answer was lost. Of a [live config](web-sdk.md#live-config): someone else published or rolled back since you read it | Read the save. Let the game or the player decide what to keep, then write with the version you read. The same for a live config |
| `saves_max_bytes` | The save is larger than the game may keep; `message` has both sizes | Save less, or split it over slots |
| `saves_max_per_player` | Every slot this player may fill holds a save | Delete one, or write over one |
| `saves_max_slots` | The player used too many different slot names, deleted saves included | Use the same few names again |
| `writes_per_player` | This player's data was written too often in a minute | Save at a checkpoint or every half minute, not at every change |
| `storage_max_bytes` | All players' data of the game together is at its limit. Reading and deleting still work | Delete saves nobody needs, or ask FluxArena to raise it |
| `storage_full` | FluxArena takes no more player data for the moment (503). Reading and deleting still work | Keep the progress on the device and try again later |

### Restarting a server

| Code | Cause | Fix |
| --- | --- | --- |
| `server_starting` | The server isn't running yet | Try again once it runs |
| `server_stopping` | The server is stopping | Nothing. Its matches end first, and new ones start on other servers |
| `server_failed` | The server stopped answering, or FluxArena stopped it | Wait: FluxArena replaces one that doesn't come back. One that FluxArena's staff stopped stays stopped until they start it; ask FluxArena |
| `server_moving` | The server is changing to another build or machine | Ask again when it runs |
| `server_testing` | A new build is being checked on this server | Wait until the check is over |
| `rate_limited` | The game's servers were restarted too often in the last hour | Wait. If the game keeps hanging, read its logs or roll back |

### Logs

| Code | Cause | Fix |
| --- | --- | --- |
| `output_in_logs` | You asked for a server's output, but it runs uploaded code, whose output is in the logs already | Read the logs |
| `logs_unavailable` | The logs can't be read now; none are lost | Try again in a few minutes |
| `range_too_wide` | The query reads too much | Narrow the time, or name a server or a match |

## A build's check

A failed check names an item. `arena check` runs the same suite on your machine.

| Item | It wants | When it fails |
| --- | --- | --- |
| 1, 9 | Every port open on `0.0.0.0` within 60 s | Listen on the ports in `ARENA_PORTS` (`slot.Env().Ports`), never on `127.0.0.1`, before anything slow. A port on `both` needs TCP **and** UDP |
| 2 | A valid hello, and every declared capability served | Declare only what you serve |
| 3 | A match confirmed in 30 s, and steady heartbeats | Keep heartbeats on a goroutine of their own |
| 4 | A player with a bad seat is kept out | Admit a player only after `Slot.Join` says yes. *Not run* means that no player joined |
| 5 | The control API refuses calls without its secret | Check the secret on each call |
| 8 | The next match after `reset`, in the same process | Don't exit after a match; end it by its longest time |
| 10, 11, 13 | Advice only | They fail no build. 13: [remove kicked players](game-server.md#kicked-players), or the console says that your game can't |
| 12 | Several matches at once, kept apart | Keep a match's state in its own value ([framework.md](framework.md#several-matches-at-once)) |

## A server that does not start or stops

Shown as a release's or a server's reason.

| Reason | Cause | Fix |
| --- | --- | --- |
| `bad_entry` | The server's file is missing, not executable, or no static `linux/amd64` program | Build again with a CLI after v0.9.1. Don't pack a program yourself |
| `crash_loop` | The program ends again and again | `get_logs`. Often a port that is not one of `ARENA_PORTS`, or a file outside `ARENA_DATA_DIR` |
| `bad_bundle` | The bundle breaks [a rule](#a-bundles-rules) | Build again |
| `hash_mismatch` | The bytes a server got are not the version's | It tries again by itself; if it stays, ask FluxArena |
| `too_large` | The bundle is larger than it said | Build and upload again |
| `cache_full` | No room for the code on this server size | `--size m` or `l`, or a smaller bundle |
| `no_link` | The server got no download link yet | It tries again by itself |
| `download` | The download stopped | It tries again by itself |
| `sandbox` | The machine can't give the sandbox your code runs in | Ask FluxArena |
| `volume` | The server's disk can't be written | Ask FluxArena |
| `kill` | Some of your processes outlived the stop | Exit on SIGTERM; start no processes that stay |
| `bad_state` | FluxArena asked for something its launcher refuses | Ask FluxArena |
| `launcher_lost` | The launcher stopped answering the agent | It tries again by itself; if it stays, ask FluxArena |
| `no_key` | The server has no key between agent and launcher | Ask FluxArena |
| `bad_key` | The agent and the launcher have different keys | Ask FluxArena |

## A player's join

Your server tells the player why. `Slot.Join` gives the reason, the SDKs pass it on.

| Reason | Cause | Fix |
| --- | --- | --- |
| `no_match` | The match has not reached the server yet, or is over | Try again for ten seconds (the SDKs do), then queue again |
| `agent_unavailable` | The seat can't be checked now | As above. Never let the player in unchecked |
| `bad_signature` | The seat is not a join token of FluxArena | Send `joinToken` from the ticket's assignment, unchanged |
| `expired` | The match, and the seat with it, is over | Queue again |
| `wrong_match` | The seat is for another match | Send the `matchId` of the same assignment |
| `wrong_player` | The seat is another player's | Send the `playerId` beside the token |
| `unknown_key` | The seat was signed with a key the server does not have | Queue again; if it stays, ask FluxArena |

The Web SDK's `ConnectError` and the [Unity SDK](unity.md)'s `ConnectException` add these. The Go SDK has them as the errors
`ErrExpired`, `ErrNoTransport`, `ErrNoSeat` and `ErrNoPort`, and `transport.ErrPin` for `wrong_certificate`.

| Code | Cause | Fix |
| --- | --- | --- |
| `no_seat` | The assignment is not this player's | Use the ticket of the player who joins |
| `no_port` | The match has no port of that name | Use a name from the assignment's `ports` |
| `no_usable_transport` | This page can use none of the server's transports | An `https://` page can't open `ws://`. Offer `webtransport:/play` first ([transports.md](transports.md)). Unity: offer `tcp-tls` too |
| `wrong_certificate` | Unity: what answered is not the match's server, or its certificate has expired by the device's clock | Queue again. If it stays, check the device's date |
| `connect_failed` | No transport connected | A firewall, or a match that is over. Queue again |
| `connection_lost` | The connection ended before the answer | The SDK tries again |

## Why a match ended

| Reason | Cause |
| --- | --- |
| `completed` | The game ended it and gave no reason of its own |
| `max_duration` | It reached the build's longest match. Raise `--max-match` if that is too short |
| `server_shutdown` | The server was stopped |
| `crashed` | The game panicked in this match. `get_logs` with the match has the stack |
| `not_confirmed` | The game did not take the match in 30 s |
| `game_restarted` | The game's process ended during the match |
| `agent_restarted` | The game no longer listed the match after the agent restarted |
| `ended_file` | A level 0 game ended it with its file |
| `exited` | A level 0 game on a runtime exited, which is how it ends its match. If its match was not over, its log says why it stopped |
| `empty` | Nobody was in it for 5 minutes, by the players your heartbeats count or the seats you checked and did not report as left. If somebody was, count them ([guide](game-server.md#the-arena-contract)) |
| `ended_by_request` | It was ended from outside: in the console, with `end_match`, or by your backend. The game's results so far are kept if it [ended the match itself](game-server.md#matches-ended-from-outside) |
| `lost` | The server was lost during the match |

## The agent's API, for a server without our framework

| Code | Cause | Fix |
| --- | --- | --- |
| `unsupported_contract` | Your hello names a contract the agent does not speak | Send a `1.x` version |
| `bad_log_line` | A line of `POST /v1/logs` is not valid | See `message`; send lines of the schema |
| `rate_limited` | Too many events | Send fewer, or several in one call |
| `bad_request` | A call between our own parts was wrong | Ask FluxArena |

A server refuses a match for these reasons. FluxArena then places it elsewhere; you see them only with the agent on your
own machine.

| Reason | Cause |
| --- | --- |
| `not_ready` | The game has not said ready |
| `draining` | The server takes no more matches |
| `port_busy` | The port has a match |
| `full` | It plays as many matches as it may |
| `no_config` | The agent has no settings yet |
| `duplicate` | It has this match already |
| `term_ending` | The server's term ends before the match could |
| `cancelling` | The server is being given back |
