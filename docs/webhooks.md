# Webhooks: your backend hears what happens

FluxArena tells your own backend when a match starts, ends or is lost, and what its result was, by a signed request to an address
you choose. Use it to give rewards, write your own history, or tell your team, without asking our API again and again.

It is for your server, never for a game client: checking a request needs a secret. Related: [errors.md](errors.md#webhooks),
[own-servers.md](own-servers.md).

## Set it up

1. Make an HTTPS address on your backend that takes a `POST` and answers `200` once it has the event.
2. In the console, open **Developers › Webhooks** and press **Add webhook**. Give the address, and choose the events and environments.
3. Copy the signing secret, which we show you once, into your backend's settings.
4. Press **Send test event**. The page shows what we sent and what your backend answered.

The address has to be on the public internet and have a valid certificate: we connect to no private address, follow no redirect, and
never skip the certificate. A game has 5 webhooks at most. Owners, admins and developers add and change them; an AI agent can't, because
the address decides where your players' match data goes.

## The request

```text
POST /your/path
Content-Type: application/json
X-Arena-Signature: t=1798740245,v1=5f1c...
X-Arena-Event-Id: m_01KDT7B4M0E8ZV6Q2X9N5R3T1C:ended
X-Arena-Event-Type: match.ended
X-Arena-Delivery-Id: whd_01KDT7B4Q3W5E7R9T1Y3V5J7P9
X-Arena-Attempt: 1
```

Every body has the same frame, and the event's own part in `data`:

```json
{
  "id": "m_01KDT7B4M0E8ZV6Q2X9N5R3T1C:ended",
  "type": "match.ended",
  "version": 1,
  "occurredAt": "2026-12-31T18:04:05.120Z",
  "projectId": "prj_01KDA3Y7R2F6ZS4M8K1W9P5V0B",
  "env": "production",
  "data": {}
}
```

`test` is `true` in a sample that **Send test event** sent, and absent otherwise. We may add fields and events at any time, so leave
out what you do not know. A change that would break your code gets a new `version`, and you choose when to move to it.

## Two rules for your code

- **An event can come twice.** Keep the `id` of each event you handled, and leave out one you have. `id` is the same however often we
  send it.
- **Events can come in another order.** A match's result often comes before its end. `occurredAt` says what happened first.

Answer first and work after: we wait 10 seconds, and then count the request as failed.

## Check that it is us

The secret signs every request. Give the check the body exactly as it came, before anything parses it. It refuses a request that is
more than 5 minutes old, so your server's clock has to be right.

In Go, with [`sdk/go/webhooks`](../sdk/go/webhooks):

```go
func fluxArena(w http.ResponseWriter, r *http.Request) {
	event, err := webhooks.Read(r, os.Getenv("WEBHOOK_SECRET"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch event.Type {
	case webhooks.MatchEnded:
		var ended webhooks.Match
		if err := event.Into(&ended); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("%s ended after %d s: %s", ended.MatchID, ended.DurationSeconds, ended.Reason)
	}
}
```

In JavaScript or TypeScript, with the Web SDK's module for servers (Node 20 or newer, Deno, Bun):

```ts compile
import { readWebhook, WebhookError, type MatchData } from "@fluxarena/sdk/webhooks";

export async function fluxArena(request: Request, secret: string): Promise<Response> {
  try {
    const event = await readWebhook(request.headers.get("X-Arena-Signature"), await request.text(), secret);
    if (event.type === "match.ended") {
      const match = event.data as unknown as MatchData;
      console.log(match.matchId, "ended after", match.durationSeconds, "s:", match.reason);
    }
    return new Response("ok");
  } catch (e) {
    if (e instanceof WebhookError) return new Response(e.message, { status: 400 });
    throw e;
  }
}
```

In another language: `X-Arena-Signature` is `t=<Unix seconds>`, then `v1=<signature>` once for each secret in force, separated by commas.
A signature is the HMAC-SHA256, in hex, of the time, a dot and the body, made with your secret, `whsec_` and all. Take the request
when one of them is yours, and leave out entries you do not know. [`webhooks.json`](../sdk/testdata/webhooks.json) has signed requests to test your code with.

**To change the secret,** press **Rotate secret** on the webhook's page. For 24 hours, or as long as you choose, we sign with both.
If the secret leaked, choose to stop the old one at once.

## The events

### match.started

A match began on our servers.

```json
{
  "matchId": "m_01KDT7B4M0E8ZV6Q2X9N5R3T1C",
  "region": "eu-central",
  "source": "matchmaker",
  "mode": "duel",
  "map": "harbour",
  "maxPlayers": 2,
  "players": [
    { "playerId": "p_01KDA3YB6T8W2C4F6H8K0M2P4R", "partyId": "", "team": 0 },
    { "playerId": "p_01KDA3YC7V9X3D5G7J9M1N3Q5S", "partyId": "", "team": 1 }
  ],
  "startedAt": "2026-12-31T17:56:23.120Z"
}
```

`source` is what asked for the match: `matchmaker`, `lobby`, `api` or `test`. `team` is absent in a match without teams. Players who join
late are in the match's later events.

### match.ended

The match ended. It has the fields of `match.started`, and:

```json
{ "endedAt": "2026-12-31T18:04:05.120Z", "durationSeconds": 462, "reason": "completed" }
```

`reason` is what your game gave, or [why it ended otherwise](errors.md#why-a-match-ended).

### match.lost

The server was lost under the match, so it has no end and no result. It has the fields of `match.ended`, with `cause` in place of `reason`:
`unheld` (its server no longer had the match), `slot_failed` (the server failed) or `slot_ended` (the server was gone).

### match.result

What your game sent as the match's result, once.

```json
{
  "matchId": "m_01KDT7B4M0E8ZV6Q2X9N5R3T1C",
  "receivedAt": "2026-12-31T18:04:05.480Z",
  "result": { "players": [ { "playerId": "p_01KDA3YB6T8W2C4F6H8K0M2P4R", "place": 1, "score": 1250 } ] }
}
```

Matches on [your own servers](own-servers.md) send no events: your servers know of them first.

## When your backend does not answer

Any answer but a 2xx is a failure, a redirect too. We try again after about 10 seconds, 30 seconds, 2, 10 and 30 minutes, 1, 2 and 4 hours, and
twice after 8 hours: a day in all. If you answer `429` or `503` with `Retry-After`, we wait that long, up to an hour. After that the event is
**failed**: we keep it for 30 days, and you can send it again.

- **The webhook's page** lists every event with what we sent, what came back and how long it took. **Send again** sends one, or all that failed.
- **After 5 failures in a row** we send one request every 30 seconds until one works. Then everything that waited follows.
- **After a day without a success** we email your owners, admins and developers. **After three days** the webhook is switched off.
  New events are held until you turn it on again, and you choose then whether they are sent.
- **At most 10,000 events are held** for one webhook. The page says how many came after that and are lost.

In rare cases an event is never sent: when our own message system is away in the moment a match starts or ends. If you count on every
match, compare with the API's list of matches now and then.

## Your players' data

A webhook gets the players' IDs and what your game wrote into its result, nothing else: no address, no latency, no attribute.
**For a game that keeps its data in the EU,** choose an address where that data may go: we send it wherever you say.

When you have a player's data deleted, we take the player out of the events we still keep. What your backend got already is yours to delete.
