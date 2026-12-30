# Matches on your own servers

FluxArena can match your players and leave the servers to you. When a match forms, we ask your address for a server and send the
players there.

It is for a studio that runs its servers already. FluxArena does not start, watch or end such a match: there is no agent beside the
game, so results, late joiners, coming back to a match, voice, server logs and ending a match from outside are yours to make.

## Set it up

1. Make an HTTPS address that answers the request below. It has to be on the public internet: a private address is refused, and we
   follow no redirect.
2. Give us the address when you create your studio, under **Matchmaking for my own servers**, or later in your game's settings.
3. Keep the signing secret we show you once on your server. It never belongs in a game client.

## The request

We send a `POST` with one match:

```json
{
  "matchId": "m_01MB4R8M1T9X5V7K2C3D4E5F6G",
  "queue": "duel",
  "region": "eu-west",
  "config": { "arena": { "queue": "duel", "version": 3, "options": { "map": "harbour" }, "policy": {} } },
  "players": [
    { "playerId": "p_01MB4R7Q2W3E4R5T6Y7V8J9K0M", "team": 0, "attrs": { "skill": 1200 } },
    { "playerId": "p_01MB4R7X8C9V0B1N2M3K4J5H6G", "team": 1, "attrs": { "skill": 1180 } }
  ]
}
```

`region` is the one nearest the players. `config` names the queue and its version, the options its players chose, and
the queue's rules for the match in `policy`, which is shortened here. A field that has no
value is left out: `partyId` for one who plays alone, `team` in a match without teams.

**We ask again after an error**, with the same `matchId`. Answer the same server for a `matchId` you have seen, or you start two.

## Check that it is us

The header `X-Arena-Signature` is `t=<Unix seconds>,v1=<signature>`. The signature is the HMAC-SHA256, in hex, of the time, a dot
and the body exactly as it came, made with your secret. Refuse a request whose signature is wrong or whose time is more than a few
minutes off.

```go
func fromFluxArena(secret, header string, body []byte, now time.Time) bool {
	t, sig, ok := strings.Cut(strings.TrimPrefix(header, "t="), ",v1=")
	sent, err := strconv.ParseInt(t, 10, 64)
	if !ok || err != nil || now.Sub(time.Unix(sent, 0)).Abs() > 5*time.Minute {
		return false
	}
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(t + "."))
	h.Write(body)
	return hmac.Equal([]byte(sig), []byte(hex.EncodeToString(h.Sum(nil))))
}
```

## The answer

Answer `200` within 5 seconds, with at most 16 KiB:

```json
{ "host": "game7.example.com", "port": 7777, "connectToken": "anything your server checks", "extra": { "map": "harbour" } }
```

`host` is a name or an IP address, without a scheme or a port. `host` and `port` are required. Everybody in the match gets the same
`connectToken` and `extra`, so tell players apart by a check of your own.

Any other status, a late answer or one we can't read counts as an error. We ask twice more, then the players go back to the front of
the queue with the reason `webhook_failed`. An address that is not on the public internet fails their tickets with
`webhook_address_private`.

## What the players get

The ticket is assigned as usual. Its assignment has one transport:

```json
{ "type": "custom", "host": "game7.example.com", "port": 7777, "connectToken": "anything your server checks", "extra": { "map": "harbour" } }
```

There is no join token, since our agent does not guard your server. Our SDKs' `connect` can't use this transport: read it from the
assignment and connect with your own network code.

Lobbies can't start on your own servers yet.
