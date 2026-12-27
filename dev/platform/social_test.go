package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// want checks a call's status and error code, and answers its body.
func (b *bed) want(status int, code, method, path string, g guest, body string) map[string]any {
	b.t.Helper()
	got, out, _ := b.call(method, path, g.token, body)
	if c, _ := out["code"].(string); got != status || c != code {
		b.t.Fatalf("%s %s %s: %d %v, want %d %s", method, path, body, got, out, status, code)
	}
	return out
}

func lobbyIn(out map[string]any) map[string]any { l, _ := out["lobby"].(map[string]any); return l }

func (b *bed) lobby(g guest, fields string) string {
	b.t.Helper()
	return "/v1/lobbies/" + lobbyIn(b.want(200, "", "POST", "/v1/lobbies", g, `{"name":"n",`+fields+`}`))["lobbyId"].(string)
}

// TestLobbies (arena plan P2.3 T16): lobbies here answer as the platform's do.
func TestLobbies(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob, cy, di := b.guest("ann"), b.guest("bob"), b.guest("cy"), b.guest("di")

	b.want(400, "invalid_argument", "POST", "/v1/lobbies", ann, `{"access":"ACCESS_PASSWORD","maxPlayers":2}`)
	l := b.lobby(ann, `"access":"ACCESS_PUBLIC","maxPlayers":3,"mode":"duel","metadata":{"map":"docks","level":3,"ranked":true},"latenciesMs":{"local":9}`)
	for filter, n := range map[string]int{"": 1, "mode=duel": 1, "mode=other": 0, "filter=map%3Ddocks&filter=level%3D3.0&filter=ranked%3Dtrue": 1, "filter=level%3D4": 0} {
		found, _ := b.want(200, "", "GET", "/v1/lobbies?"+filter, bob, "")["lobbies"].([]any)
		if len(found) != n {
			t.Errorf("%s lists %d, want %d", filter, len(found), n)
		}
	}
	b.want(400, "invalid_argument", "GET", "/v1/lobbies?filter=x", bob, "")

	// The owner starts without a server, and the lobby stays open.
	b.want(409, "no_ready_server", "POST", l+"/start", ann, "{}")
	if x := lobbyIn(b.want(200, "", "GET", l, ann, "")); x["state"] != lobbyOpen || x["startError"] != "no_ready_server" {
		t.Errorf("after a start without a server: %v", x)
	}
	g := b.game(ServerConfig{})
	b.event("ready", func(e Event) bool { return e.Type == Ready })

	b.want(400, "lobby_no_seat", "POST", l+"/confirm", bob, "{}")
	x := lobbyIn(b.want(200, "", "POST", l+"/join", bob, `{"team":1,"attrs":{"ship":"red"}}`))
	if m := x["members"].([]any); len(m) != 2 || m[0].(map[string]any)["latenciesMs"] != nil || m[1].(map[string]any)["confirmed"] == true {
		t.Errorf("bob sees %v", m)
	}
	b.want(200, "", "POST", l+"/confirm", bob, "{}")
	b.want(200, "", "POST", l+"/join", cy, "{}") // not confirmed: not in the match
	b.want(400, "lobby_full", "POST", l+"/join", di, "{}")
	b.want(403, "permission_denied", "POST", l+"/start", bob, "{}")
	x = lobbyIn(b.want(200, "", "POST", l+"/start", ann, `{"config":{"rounds":3}}`))
	a, _ := x["assignment"].(map[string]any)
	if x["state"] != lobbyStarted || a == nil || len(a["seats"].([]any)) != 1 {
		t.Fatalf("started: %v", x)
	}
	id := a["matchId"].(string)
	x = lobbyIn(b.want(200, "", "GET", l, bob, ""))
	seat := x["assignment"].(map[string]any)["seats"].([]any)[0].(map[string]any)
	m, err := g.Join(t.Context(), id, bob.id, seat["joinToken"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode == nil || *m.Mode != "duel" || m.Config == nil || (*m.Config)["rounds"] != 3.0 || len(m.MatchContext.Players) != 2 || *m.MatchContext.Players[1].Team != 1 || (*m.MatchContext.Players[1].Attrs)["ship"] != "red" {
		t.Errorf("the game is told %+v", m)
	}
	if x = lobbyIn(b.want(200, "", "GET", l, cy, "")); x["assignment"] != nil {
		t.Errorf("without a seat cy sees %v", x["assignment"])
	}
	// cy confirms late, and gets a seat in the match that runs.
	if x = lobbyIn(b.want(200, "", "POST", l+"/confirm", cy, "{}")); x["assignment"] == nil {
		t.Errorf("a late seat: %v", x)
	}
	b.event("cy late", func(e Event) bool { return e.How == lateJoin && e.Players[0] == cy.id })
	b.want(400, "lobby_full", "POST", l+"/join", di, "{}")
	b.want(200, "", "POST", l+"/join", bob, "{}")
	b.event("bob again", func(e Event) bool { return e.How == rejoin && e.Players[0] == bob.id })
	m.End("done", nil)
	until(t, "the lobby closes with its match", func() bool { return lobbyIn(b.want(200, "", "GET", l, ann, ""))["state"] == lobbyClosed })
	b.want(400, "lobby_closed", "POST", l+"/heartbeat", ann, "{}")
}

func TestLobbyAccess(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob := b.guest("ann"), b.guest("bob")
	secret := b.lobby(ann, `"access":"ACCESS_PASSWORD","password":"pw","maxPlayers":4`)
	b.want(403, "lobby_password_wrong", "POST", secret+"/join", bob, "{}")
	for range lobbyTries {
		b.want(403, "lobby_password_wrong", "POST", secret+"/join", bob, `{"password":"no"}`)
	}
	b.want(429, "lobby_password_tries", "POST", secret+"/join", bob, `{"password":"pw"}`)
	b.want(400, "lobby_not_private", "POST", secret+"/invites", ann, `{"playerIds":["p_x"]}`)
	private := b.lobby(ann, `"access":"ACCESS_PRIVATE","maxPlayers":4`)
	b.want(404, "not_found", "GET", private, bob, "")
	b.want(403, "lobby_not_invited", "POST", private+"/join", bob, "{}")
	if status, _, _ := b.call("POST", private+"/invites", ann.token, `{"playerIds":["`+bob.id+`"]}`); status != 204 {
		t.Errorf("an invite: %d", status)
	}
	if x := lobbyIn(b.want(200, "", "POST", private+"/join", bob, "{}")); x["invited"] != nil {
		t.Errorf("bob sees who is invited: %v", x)
	}
	b.lobby(ann, `"access":"ACCESS_PUBLIC","maxPlayers":4`)
	b.want(429, "lobbies_max_per_player", "POST", "/v1/lobbies", ann, `{"access":"ACCESS_PUBLIC","maxPlayers":4}`)
	b.want(204, "", "POST", private+"/leave", ann, "{}")
	b.want(400, "lobby_closed", "POST", private+"/confirm", bob, "{}")

	// Nobody hears of its owner any more, and a seat is not confirmed.
	open := b.lobby(ann, `"access":"ACCESS_PUBLIC","maxPlayers":4`)
	b.want(200, "", "POST", open+"/join", bob, "{}")
	b.p.tick(time.Now().Add(seatReserved + time.Second))
	if x := lobbyIn(b.want(200, "", "GET", open, ann, "")); len(x["members"].([]any)) != 1 {
		t.Errorf("a reservation stays: %v", x["members"])
	}
	b.p.tick(time.Now().Add(lobbyTTL + time.Second))
	b.want(404, "not_found", "GET", open, ann, "")
}

// ear is a player's live connection.
type ear struct {
	t *testing.T
	c *websocket.Conn
}

func (b *bed) listen(token string) ear {
	b.t.Helper()
	c, resp, err := websocket.Dial(b.t.Context(), "ws"+strings.TrimPrefix(b.url, "http")+"/v1/realtime", nil)
	if err != nil {
		b.t.Fatal(err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	b.t.Cleanup(func() { _ = c.CloseNow() })
	e := ear{b.t, c}
	e.say(`{"type":"auth","token":"` + token + `"}`)
	return e
}

func (e ear) say(text string) {
	e.t.Helper()
	if err := e.c.Write(e.t.Context(), websocket.MessageText, []byte(text)); err != nil {
		e.t.Fatal(err)
	}
}

// next is the next frame, or the code of the close.
func (e ear) next() (map[string]any, websocket.StatusCode) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), testWait)
	defer cancel()
	_, raw, err := e.c.Read(ctx)
	if err != nil {
		return nil, websocket.CloseStatus(err)
	}
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		e.t.Fatal(err)
	}
	return f, 0
}

func (e ear) event(name string) map[string]any {
	e.t.Helper()
	f, code := e.next()
	if f["event"] != name {
		e.t.Fatalf("heard %v (%d), want %s", f, code, name)
	}
	return f["data"].(map[string]any)
}

// TestChat (arena plan P2.4 T20-T24, P2.1 D56-D60): parties, direct channels and the live connection answer as the platform's.
func TestChat(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob, cy := b.guest("ann"), b.guest("bob"), b.guest("cy")
	hears := b.listen(bob.token)
	if f, _ := hears.next(); f["type"] != "ready" || f["playerId"] != bob.id || f["pingSeconds"] != 25.0 {
		t.Fatalf("ready: %v", f)
	}
	made := b.want(200, "", "POST", "/v1/chat/channels", ann, `{"kind":"CHANNEL_KIND_PARTY","playerIds":["`+bob.id+`"]}`)["channel"].(map[string]any)
	party := "/v1/chat/channels/" + made["channelId"].(string)
	if d := hears.event("chat.channel.joined"); d["channelId"] != made["channelId"] || made["ownerId"] != ann.id || made["memberCount"] != 2.0 {
		t.Errorf("joined %v of %v", d, made)
	}
	first := b.want(200, "", "POST", party+"/messages", ann, `{"text":"hi","clientMessageId":"a"}`)["message"].(map[string]any)
	if again := b.want(200, "", "POST", party+"/messages", ann, `{"text":"hi","clientMessageId":"a"}`)["message"].(map[string]any); again["messageId"] != first["messageId"] {
		t.Errorf("sent twice: %v, %v", first, again)
	}
	if d := hears.event("chat.message"); d["seq"] != 1.0 || d["text"] != "hi" || d["senderId"] != ann.id || d["messageId"] != first["messageId"] {
		t.Errorf("heard %v", d)
	}
	b.want(400, "invalid_argument", "POST", party+"/messages", ann, `{"text":" "}`)
	b.want(429, "chat_message_max_bytes", "POST", party+"/messages", ann, `{"text":"`+strings.Repeat("x", messageBytes+1)+`"}`)
	for i := 2; i < chatRate; i++ {
		b.want(200, "", "POST", party+"/messages", ann, fmt.Sprintf(`{"text":"%d"}`, i))
		hears.event("chat.message")
	}
	b.want(429, "rate_limited", "POST", party+"/messages", ann, `{"text":"too fast"}`)
	page := b.want(200, "", "GET", party+"/messages?afterSeq=1&limit=1", bob, "")
	if ms := page["messages"].([]any); len(ms) != 1 || ms[0].(map[string]any)["seq"] != 2.0 || page["more"] != true {
		t.Errorf("after the first: %v", page)
	}
	page = b.want(200, "", "GET", party+"/messages?limit=1", bob, "")
	if ms := page["messages"].([]any); ms[0].(map[string]any)["seq"] != 4.0 || page["more"] != true {
		t.Errorf("the newest: %v", page)
	}
	b.want(404, "not_found", "GET", party, cy, "")
	b.want(200, "", "POST", "/v1/chat/reports", bob, `{"channelId":"`+made["channelId"].(string)+`","seq":1,"reason":"rude"}`)

	b.want(403, "permission_denied", "POST", party+"/members", bob, `{"playerIds":["`+cy.id+`"]}`)
	b.want(200, "", "POST", party+"/members", ann, `{"playerIds":["`+cy.id+`"]}`)
	b.want(204, "", "DELETE", party+"/members/"+ann.id, ann, "")
	b.want(204, "", "DELETE", party+"/members/"+ann.id, ann, "") // twice is harmless
	b.want(204, "", "DELETE", party+"/members/"+cy.id, bob, "")  // bob owns it now
	b.want(204, "", "DELETE", party+"/members/"+bob.id, bob, "")
	hears.event("chat.channel.left")

	b.want(400, "invalid_argument", "POST", "/v1/chat/channels", ann, `{"kind":"CHANNEL_KIND_DIRECT"}`)
	one := b.want(200, "", "POST", "/v1/chat/channels", ann, `{"kind":"CHANNEL_KIND_DIRECT","playerIds":["`+bob.id+`"]}`)["channel"].(map[string]any)
	two := b.want(200, "", "POST", "/v1/chat/channels", bob, `{"kind":"CHANNEL_KIND_DIRECT","playerIds":["`+ann.id+`"]}`)["channel"].(map[string]any)
	if one["channelId"] != two["channelId"] {
		t.Errorf("two direct channels: %v, %v", one, two)
	}
	b.want(403, "permission_denied", "POST", "/v1/chat/channels", ann, `{"kind":"CHANNEL_KIND_WORLD"}`)
}

func TestRealtimeCloses(t *testing.T) {
	b := newBed(t, Config{})
	ann, bob := b.guest("ann"), b.guest("bob")
	b.want(426, "upgrade_required", "GET", "/v1/realtime", ann, "")
	b.want(400, "invalid_argument", "GET", "/v1/realtime?token=x", ann, "")
	closes := func(what string, e ear, want websocket.StatusCode) {
		t.Helper()
		for {
			f, code := e.next()
			if f != nil {
				continue
			}
			if code != want {
				t.Errorf("%s closes with %d, want %d", what, code, want)
			}
			return
		}
	}
	closes("a bad token", b.listen("eyJ.x.y"), closeToken)
	e := b.listen(ann.token)
	e.say(`{"type":"auth","token":"` + ann.token + `"}`)
	if f, _ := e.next(); f["type"] != "ready" {
		t.Errorf("first: %v", f)
	}
	if f, _ := e.next(); f["type"] != "renewed" || f["expiresAt"] == nil {
		t.Errorf("a new token: %v", f)
	}
	e.say(`{"type":"auth","token":"` + bob.token + `"}`)
	closes("another player's token", e, closeToken)
	e = b.listen(ann.token)
	e.say(`{"type":"hello"}`)
	closes("another message", e, closeBadMessage)
	oldest := b.listen(bob.token)
	if f, _ := oldest.next(); f["type"] != "ready" {
		t.Fatal(f)
	}
	for range socketsPerPlayer {
		b.listen(bob.token)
	}
	closes("one too many", oldest, closeReplaced)
}
