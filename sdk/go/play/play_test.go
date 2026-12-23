package play_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

// server answers each join with what serve says; UDP is off and there is no certificate, so only ws works.
func server(t *testing.T, serve func(n int, join map[string]string) string) *transport.Listener {
	t.Helper()
	l, err := transport.Listen(transport.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	go func() {
		for n := 1; ; n++ {
			c, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			m, err := c.Receive(context.Background())
			if err != nil {
				continue
			}
			var join map[string]string
			_ = json.Unmarshal(m.Data, &join)
			_ = c.Send([]byte(serve(n, join)))
		}
	}()
	return l
}

func assignment(l *transport.Listener) *play.Assignment {
	at := fmt.Sprintf("127.0.0.1:%d/play", l.Port())
	return &play.Assignment{MatchID: "m1", Seats: []play.Seat{{PlayerID: "p1", JoinToken: "seat1"}}, Transports: []play.Transport{
		{Type: "future", URL: "x:"},
		{Type: transport.WebTransport, URL: "https://" + at, CertSHA256: strings.Repeat("0", 64)}, // nothing listens on UDP
		{Type: transport.WebSocket, URL: "ws://" + at},
	}}
}

var quick = play.Options{Timeout: 500 * time.Millisecond, Retry: time.Millisecond}

// TestNamedPort (arena plan P2.11 T24, D23): a match's other port is reached by its name only: a game port that does not
// answer is an error, not a connection to the query port.
func TestNamedPort(t *testing.T) {
	t.Parallel()
	l := server(t, func(int, map[string]string) string { return "from query" })
	up := []play.Transport{{Type: transport.WebSocket, URL: fmt.Sprintf("ws://127.0.0.1:%d/play", l.Port())}}
	down := []play.Transport{{Type: transport.WebSocket, URL: "ws://127.0.0.1:1/play"}}
	a := &play.Assignment{MatchID: "m1", Transports: down, Ports: []play.Port{{Name: "game", Port: 1, Transports: down},
		{Name: "query", Host: "127.0.0.1", Port: l.Port(), Protocol: "ws", Transports: up}}}
	if _, err := play.Dial(t.Context(), a, quick); err == nil {
		t.Error("the game's port does not answer, and Dial went elsewhere")
	}
	q, err := a.For("query")
	if err != nil {
		t.Fatal(err)
	}
	c, err := play.Dial(t.Context(), q, quick)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := a.For("voice"); !errors.Is(err, play.ErrNoPort) {
		t.Errorf("a port it does not have: %v", err)
	}
}

func TestGoClient(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("join", func(t *testing.T) { // falls back to ws, and tries again until the match is there
		t.Parallel()
		l := server(t, func(n int, join map[string]string) string {
			if join["matchId"] != "m1" || join["playerId"] != "p1" || join["seat"] != "seat1" {
				t.Errorf("join %v", join)
			}
			if n < 3 {
				return `{"type":"refused","reason":"no_match"}`
			}
			return `{"type":"joined","width":800}`
		})
		c, joined, err := play.Join(ctx, assignment(l), "p1", quick)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if c.Transport() != transport.WebSocket || !strings.Contains(string(joined), "800") {
			t.Errorf("%s, %s", c.Transport(), joined)
		}
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		var tries atomic.Int32
		l := server(t, func(int, map[string]string) string {
			tries.Add(1)
			return `{"type":"refused","reason":"bad_signature"}`
		})
		_, _, err := play.Join(ctx, assignment(l), "p1", quick)
		r := (*play.Refused)(nil)
		if !errors.As(err, &r) || r.Reason != "bad_signature" || tries.Load() != 1 {
			t.Errorf("%v after %d tries", err, tries.Load())
		}
		if _, _, err := play.Join(ctx, assignment(l), "p2", quick); !errors.Is(err, play.ErrNoSeat) {
			t.Errorf("another player: %v", err)
		}
	})
	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		if _, err := play.Dial(ctx, &play.Assignment{ExpiresAt: time.Now().Add(-time.Second)}, quick); !errors.Is(err, play.ErrExpired) {
			t.Errorf("expired: %v", err)
		}
		if _, err := play.Dial(ctx, &play.Assignment{Transports: []play.Transport{{Type: "future"}}}, quick); !errors.Is(err, play.ErrNoTransport) {
			t.Errorf("no transport: %v", err)
		}
	})
	t.Run("api", func(t *testing.T) {
		t.Parallel()
		var refreshes, reads atomic.Int32
		life := time.Hour
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokens := func(n string) {
				_ = json.NewEncoder(w).Encode(map[string]any{"tokens": api.Tokens{PlayerID: "p1", AccessToken: "at" + n, RefreshToken: "rt" + n,
					AccessTokenExpiresAt: time.Now().Add(life), RefreshTokenExpiresAt: time.Now().Add(time.Hour)}})
			}
			auth := r.Header.Get("Authorization")
			switch {
			case strings.HasSuffix(r.URL.Path, "/anonymous") && auth == "Bearer ck_1":
				life = time.Second // so the next call refreshes
				tokens("1")
				life = time.Hour
			case strings.HasSuffix(r.URL.Path, "/refresh"):
				refreshes.Add(1)
				tokens("2")
			case auth != "Bearer at2":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"unauthenticated"}`))
			case r.Method == http.MethodPost:
				_, _ = w.Write([]byte(`{"ticket":{"ticketId":"t1","state":"TICKET_STATE_SEARCHING"}}`))
			case strings.HasSuffix(r.URL.Path, "/gone"):
				_, _ = w.Write([]byte(`{"ticket":{"ticketId":"gone","state":"TICKET_STATE_FAILED","reason":"no_capacity"}}`))
			case reads.Add(1) < 3:
				_, _ = w.Write([]byte(`{"ticket":{"ticketId":"t1","state":"TICKET_STATE_SEARCHING"}}`))
			default:
				_, _ = w.Write([]byte(`{"ticket":{"ticketId":"t1","state":"TICKET_STATE_HOST_ASSIGNED","assignment":{"matchId":"m1","seats":[{"playerId":"p1","joinToken":"s"}],"expiresAt":"2030-01-01T00:00:00Z"}}}`))
			}
		}))
		defer srv.Close()
		c := api.New(api.Options{URL: srv.URL + "/", ClientKey: "ck_1", DeviceID: "d1", Poll: time.Millisecond})
		if _, err := c.SignIn(ctx); err != nil {
			t.Fatal(err)
		}
		tk, err := c.CreateTicket(ctx, "ranked")
		if err != nil {
			t.Fatal(err)
		}
		var states []string
		if tk, err = c.Wait(ctx, tk.TicketID, func(t *api.Ticket) { states = append(states, t.State) }); err != nil {
			t.Fatal(err)
		}
		if tk.Assignment.Seat("p1") != "s" || len(states) != 2 || refreshes.Load() != 1 {
			t.Errorf("assignment %+v, states %v, %d refreshes", tk.Assignment, states, refreshes.Load())
		}
		e := (*api.Error)(nil)
		if _, err := c.Wait(ctx, "gone", nil); !errors.As(err, &e) || e.Code != "no_capacity" {
			t.Errorf("a failed ticket: %v", err)
		}
	})
}
