package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/coder/websocket"
)

// The live connection (GET /v1/realtime): a WebSocket on which a player's client hears its events, chat's, as the platform's
// gateway serves it: signed in by the first message, renewed by later ones, and closed with the same codes.

const (
	closeBadMessage = websocket.StatusCode(4400)
	closeToken      = websocket.StatusCode(4401)
	closeSlow       = websocket.StatusCode(4408)
	closeReplaced   = websocket.StatusCode(4409)

	authTimeout      = 10 * time.Second
	pingEvery        = 25 * time.Second
	writeTimeout     = 10 * time.Second
	socketQueue      = 256
	socketMessage    = 8 << 10
	socketsPerPlayer = 5
)

// socket is one open connection of a player.
type socket struct {
	out chan any
	end context.CancelCauseFunc // with a closing
}

// closing is why the platform ends a connection.
type closing struct {
	code websocket.StatusCode
	why  string
}

func (c closing) Error() string { return c.why }

type liveFrame struct {
	Type         string    `json:"type"`
	ConnectionID string    `json:"connectionId,omitzero"`
	PlayerID     string    `json:"playerId,omitzero"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
	PingSeconds  float64   `json:"pingSeconds,omitzero"`
	Event        string    `json:"event,omitzero"`
	Data         any       `json:"data,omitempty"`
}

// send queues a frame; a client that does not read is cut off.
func (s *socket) send(f liveFrame) {
	select {
	case s.out <- f:
	default:
		s.end(closing{closeSlow, "the client reads too slowly"})
	}
}

// tell sends an event to a player's sockets. With p.mu held.
func (p *Platform) tell(player, event string, data any) {
	for _, s := range p.chat.sockets[player] {
		s.send(liveFrame{Type: "event", Event: event, Data: data})
	}
}

func (p *Platform) realtime(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.RawQuery != "":
		answer(w, 0, nil, invalid("the live connection takes no query: the token is its first message"))
		return
	case r.Header.Get("Origin") != "" && !LocalOrigin(r.Header.Get("Origin")):
		answer(w, 0, nil, refuse(http.StatusForbidden, "permission_denied", "this origin may not open the live connection"))
		return
	case r.Header.Get("Upgrade") == "":
		w.Header().Set("Upgrade", "websocket")
		answer(w, 0, nil, refuse(http.StatusUpgradeRequired, "upgrade_required", "the live connection is a WebSocket"))
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // the origin was checked
	if err != nil {
		return // it answered
	}
	c.SetReadLimit(socketMessage)
	ctx, end := context.WithCancelCause(context.Background())
	defer end(nil)
	s := &socket{out: make(chan any, socketQueue), end: end}
	// No read or write takes ctx: the library cuts a connection whose call was cancelled, and its close code would be lost.
	late := time.AfterFunc(authTimeout, func() { _ = c.Close(closeToken, "no token came") })
	player, expires, no := p.auth(c)
	late.Stop()
	if no != nil {
		_ = c.Close(no.code, no.why)
		return
	}
	p.mu.Lock()
	s.send(liveFrame{Type: "ready", ConnectionID: newID("con"), PlayerID: player, ExpiresAt: expires, PingSeconds: pingEvery.Seconds()})
	open := append(p.chat.sockets[player], s)
	if len(open) > socketsPerPlayer {
		open[0].end(closing{closeReplaced, "another connection of the player took its place"})
		open = open[1:]
	}
	p.chat.sockets[player] = open
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.chat.sockets[player] = slices.DeleteFunc(p.chat.sockets[player], func(x *socket) bool { return x == s }); len(p.chat.sockets[player]) == 0 {
			delete(p.chat.sockets, player)
		}
	}()

	renewed := make(chan time.Time)
	go func() { // the client's messages: only auth
		for {
			who, until, no := p.auth(c)
			switch {
			case no != nil:
				end(*no)
				return
			case who != player:
				end(closing{closeToken, "the token is another player's"})
				return
			}
			select {
			case renewed <- until:
			case <-ctx.Done():
				return
			}
		}
	}()
	expiry, ping := time.NewTimer(time.Until(expires)), time.NewTicker(pingEvery)
	defer expiry.Stop()
	defer ping.Stop()
	for {
		var f any
		select {
		case <-ctx.Done():
			why := closing{websocket.StatusNormalClosure, ""}
			if x, ok := context.Cause(ctx).(closing); ok { //nolint:errorlint // set by end as it is
				why = x
			}
			_ = c.Close(why.code, why.why)
			return
		case <-p.done:
			_ = c.Close(websocket.StatusGoingAway, "arena dev stops")
			return
		case <-expiry.C:
			_ = c.Close(closeToken, "the token has ended")
			return
		case until := <-renewed:
			expiry.Reset(time.Until(until))
			f = liveFrame{Type: "renewed", ExpiresAt: until}
		case <-ping.C:
			f = liveFrame{Type: "ping"}
		case f = <-s.out:
		}
		b, err := json.Marshal(f)
		if err != nil {
			continue // our own frames marshal
		}
		wctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		err = c.Write(wctx, websocket.MessageText, b)
		cancel()
		if err != nil {
			_ = c.CloseNow()
			return
		}
	}
}

// auth reads one message of the client's: {"type":"auth","token":"..."}.
func (p *Platform) auth(c *websocket.Conn) (string, time.Time, *closing) {
	typ, b, err := c.Read(context.Background())
	if err != nil {
		return "", time.Time{}, &closing{websocket.StatusNormalClosure, ""} // it is gone, or closed for what it sent
	}
	var in struct{ Type, Token string }
	if typ != websocket.MessageText || json.Unmarshal(b, &in) != nil || in.Type != "auth" {
		return "", time.Time{}, &closing{closeBadMessage, "the client sends only auth, with its token"}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	player, expires := p.sessions.playerUntil(in.Token, time.Now())
	if player == "" {
		return "", time.Time{}, &closing{closeToken, "the player token is not valid"}
	}
	return player, expires, nil
}
