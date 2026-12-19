// Command web-game is FluxArena's sample web game (arena plan P2.G T11-T13): players move dots in a shared field from
// a browser, connected straight to the game server by WebTransport or WebSocket. Package game is the server, a
// Contract level 1 game; wire is the players' protocol (README.md).
//
// In a slot it runs with no flags: the agent at AGENT_URL, the container port 7001 (TCP and UDP), the slot
// certificate in /data/.arena/tls, as user 65532.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/runonflux/arena-oss/examples/web-game/game"
)

// The game's container port is part of the image, as any game's is: the build declares it (Architecture › Build
// settings), fleet maps it to a public port, and players learn that one from their assignment.
const port = 7001

// data is the game's volume, where the agent writes .arena/ (fleet's setting spec.gameData; no variable names it).
const data = "/data"

func main() {
	fs := flag.NewFlagSet("web-game", flag.ExitOnError)
	gamePort := fs.Int("port", port, "the container port the game serves, on TCP (WebSocket) and UDP (WebTransport)")
	dataDir := fs.String("data", data, "the game's volume; the slot certificate is in its .arena/tls")
	_ = fs.Parse(os.Args[1:])

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := game.Run(ctx, game.Config{AgentURL: os.Getenv("AGENT_URL"), Port: *gamePort,
		TLSDir: filepath.Join(*dataDir, ".arena", "tls"), Log: log})
	stop()
	if err != nil {
		log.Error("web-game stopped", "err", err)
	}
	os.Exit(code)
}
