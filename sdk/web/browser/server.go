// Command browser serves TestWebSDKBrowser (sdk/web/browser/run.mjs): the SDK's compiled modules on a blank page, a
// stand-in of the API's player sign-in whose refresh tokens work once, and a game on framework/transport that admits the
// seat "good". It prints one line of JSON with its ports and certificate, and runs until its input closes.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	quiet := slog.New(slog.DiscardHandler)
	dir, err := os.MkdirTemp("", "web-sdk-browser")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	hash, err := mockwire.WriteSlotCert(dir)
	if err != nil {
		return err
	}
	certs := slotcert.New(slotcert.Options{Dir: dir, Log: quiet})
	go certs.Watch(context.Background())
	game, err := transport.Listen(transport.Options{Certs: certs, Log: quiet})
	if err != nil {
		return err
	}
	defer game.Close()
	go serve(game)

	web, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /sdk/", http.StripPrefix("/sdk/", http.FileServer(http.Dir(os.Args[1]))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><title>sdk</title><script type="module">window.voice = await import("/sdk/voice.js"); window.sdk = await import("/sdk/index.js");</script>`)
	})
	auth := &auth{used: map[string]bool{}}
	mux.HandleFunc("POST /v1/auth/players/{how}", auth.tokens)
	mux.HandleFunc("GET /calls", func(w http.ResponseWriter, _ *http.Request) {
		auth.mu.Lock()
		defer auth.mu.Unlock()
		_ = json.NewEncoder(w).Encode(auth.calls)
	})
	v, err := newVoice()
	if err != nil {
		return err
	}
	mux.HandleFunc("POST /v1/matches/{match}/voice", v.join)
	mux.HandleFunc("POST /v1/matches/{match}/voice/renew", v.renew)
	mux.HandleFunc("POST /voice/{what}", v.told)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(web) }()
	for certs.Hashes() == nil {
		time.Sleep(time.Millisecond)
	}
	fmt.Printf("{\"web\":%d,\"game\":%d,\"hash\":%q}\n", web.Addr().(*net.TCPAddr).Port, game.Port(), hash)
	_, _ = io.Copy(io.Discard, os.Stdin)
	return nil
}

// serve admits a good seat, and echoes what an admitted player says.
func serve(l *transport.Listener) {
	ctx := context.Background()
	for {
		c, err := l.Accept(ctx)
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			m, err := c.Receive(ctx)
			if err != nil {
				return
			}
			var join struct{ MatchID, PlayerID, Seat string }
			if json.Unmarshal(m.Data, &join) != nil || join.Seat != "good" {
				_ = c.Send([]byte(`{"type":"refused","reason":"bad_signature"}`))
				return
			}
			c.Admit()
			_ = c.Send(fmt.Appendf(nil, `{"type":"joined","playerId":%q}`, join.PlayerID))
			for {
				m, err := c.Receive(ctx)
				if err != nil {
					return
				}
				_ = c.Send(m.Data)
			}
		}()
	}
}

type auth struct {
	mu    sync.Mutex
	n     int
	used  map[string]bool
	calls []string
}

// tokens answers a sign-in with tokens about to end, and a refresh with ones that last.
func (a *auth) tokens(w http.ResponseWriter, r *http.Request) {
	var body struct{ RefreshToken string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	time.Sleep(100 * time.Millisecond) // long enough for another tab to ask at the same time
	a.mu.Lock()
	defer a.mu.Unlock()
	how := r.PathValue("how")
	a.calls = append(a.calls, how)
	life := time.Second
	if how == "refresh" {
		if a.used[body.RefreshToken] {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"refresh_reused"}`)
			return
		}
		a.used[body.RefreshToken] = true
		life = time.Hour
	}
	a.n++
	_ = json.NewEncoder(w).Encode(map[string]any{"tokens": map[string]any{"playerId": "p1",
		"accessToken": fmt.Sprint("at", a.n), "accessTokenExpiresAt": time.Now().Add(life),
		"refreshToken": fmt.Sprint("rt", a.n), "refreshTokenExpiresAt": time.Now().Add(time.Hour)}})
}
