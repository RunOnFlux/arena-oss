package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"time"
)

// The page (web/) is static files in the binary, so the image that runs the game also serves its page: web-game
// -page <address> serves web/ and arena.json, which the page reads first, made from the flags -api, -client-key,
// -queue and -regions. The page then talks to the FluxArena API and to the game servers; nothing reaches back here.

//go:embed web
var web embed.FS

// readHeader bounds reading a request's headers.
const readHeader = 10 * time.Second

// pageConfig is arena.json, and config.json, its name before.
type pageConfig struct {
	// API is the FluxArena API's URL, or ":<port>" for the page's own host on that port.
	API string `json:"api"`
	// ClientKey is the game's client key (ck_...): a key made to be shipped in game clients.
	ClientKey string `json:"clientKey"`
	// Queue is the matchmaking queue the page's tickets go to.
	Queue string `json:"queue"`
	// Regions, if any, are offered to the player as a choice.
	Regions []string `json:"regions,omitempty"`
}

// pageHandler serves web/ and arena.json.
func pageHandler(cfg pageConfig) http.Handler {
	files, err := fs.Sub(web, "web")
	if err != nil {
		panic(err) // web/ is embedded at build time
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		panic(err) // strings only
	}
	mux := http.NewServeMux()
	for _, name := range []string{"arena.json", "config.json"} {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(body)
		})
	}
	mux.Handle("GET /", http.FileServerFS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

// servePage serves the page on addr until ctx ends.
func servePage(ctx context.Context, addr string, cfg pageConfig) error {
	srv := &http.Server{Addr: addr, Handler: pageHandler(cfg), ReadHeaderTimeout: readHeader}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}
