// Command web-game is FluxArena's sample web game (arena plan P2.G T11-T13, T16): players move dots in a shared field
// from a browser, connected straight to the game server by WebTransport or WebSocket (or TLS, from native clients).
// Package game is the server, a Contract level 1 game; wire is the players' protocol; web/ is the page (README.md).
//
// In a slot it runs with no flags: the agent at AGENT_URL, the container port 7001 (TCP and UDP), the slot
// certificate in /data/.arena/tls, as user 65532. With -page it serves the page instead, and runs no game:
//
//	web-game -page :8080 -api https://api.example.com -client-key ck_... [-queue default] [-regions eu,na]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/runonflux/arena-oss/examples/web-game/game"
	"github.com/runonflux/arena-oss/examples/web-game/nodereport"
)

// The game's container port is part of the image, as any game's is: the build declares it (Architecture › Build
// settings), fleet maps it to a public port, and players learn that one from their assignment.
const port = 7001

// data is the game's volume, where the agent writes .arena/ (fleet's setting spec.gameData; no variable names it).
const data = "/data"

func main() {
	if len(os.Args) > 1 && os.Args[1] == nodereport.ExitArg {
		os.Exit(0) // the child of the report's user-namespace trial
	}
	defPort, defData := runtimeDefaults(os.Getenv)
	fs := flag.NewFlagSet("web-game", flag.ExitOnError)
	gamePort := fs.Int("port", defPort, "the container port the game serves, on TCP (WebSocket, TLS) and UDP (WebTransport)")
	dataDir := fs.String("data", defData, "the game's volume; the slot certificate is in its .arena/tls")
	page := fs.String("page", "", "serve the page on this address (such as :8080) instead of running the game")
	api := fs.String("api", "", "with -page: the FluxArena API's URL, or :<port> for the page's own host on that port")
	clientKey := fs.String("client-key", "", "with -page: the game's client key (ck_...)")
	queue := fs.String("queue", "default", "with -page: the matchmaking queue")
	regions := fs.String("regions", "", "with -page: regions the player may choose, comma-separated (none: no choice)")
	_ = fs.Parse(os.Args[1:])

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var (
		code int
		err  error
	)
	if *page != "" {
		cfg := pageConfig{API: *api, ClientKey: *clientKey, Queue: *queue}
		if *regions != "" {
			cfg.Regions = strings.Split(*regions, ",")
		}
		if cfg.API == "" || cfg.ClientKey == "" {
			err = errors.New("-page needs -api and -client-key")
		} else {
			log.Info("serving the page", "addr", *page, "api", cfg.API, "queue", cfg.Queue)
			err = servePage(ctx, *page, cfg)
		}
		if err != nil {
			code = 1
		}
	} else {
		// One-off (arena plan P2.8 T02): what this node gives its container, served at /report beside the game.
		rep, rerr := json.Marshal(nodereport.Measure("/", *dataDir))
		if rerr != nil {
			log.Error("node report", "err", rerr)
		}
		game.NodeReport = rep
		code, err = game.Run(ctx, game.Config{AgentURL: os.Getenv("AGENT_URL"), Port: *gamePort,
			TLSDir: filepath.Join(*dataDir, ".arena", "tls"), Log: log})
	}
	stop()
	if err != nil {
		log.Error("web-game stopped", "err", err)
	}
	os.Exit(code)
}

// runtimeDefaults are the port and volume when the game runs as server code on a FluxArena runtime (arena plan P2.8
// D10): the first of ARENA_PORTS, and the volume above ARENA_DATA_DIR (<volume>/home), where the agent writes
// .arena/. As an image, neither is set and the game's own port and /data hold.
func runtimeDefaults(env func(string) string) (int, string) {
	p, d := port, data
	if first, _, _ := strings.Cut(env("ARENA_PORTS"), ","); first != "" {
		if n, err := strconv.Atoi(first); err == nil {
			p = n
		}
	}
	if dir := env("ARENA_DATA_DIR"); dir != "" {
		d = filepath.Dir(dir)
	}
	return p, d
}
