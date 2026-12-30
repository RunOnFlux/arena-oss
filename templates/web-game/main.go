// Command web-game is the game's server: FluxArena runs one for its players, and `arena dev` runs it on your own computer.
// The game is in game/, what its players and it say to each other in wire/, and its page in web/ (README.md).
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/runonflux/arena-oss/examples/web-game/game"
	"github.com/runonflux/arena-oss/framework/slot"
)

// ports are for a server without FluxArena's runtime, which gives it its own. One for each match at once.
var ports = []int{7001, 7002, 7003, 7004, 7005}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	env := slot.Env()
	code, err := game.Run(ctx, game.Config{AgentURL: env.AgentURL, Ports: env.Ports(ports...),
		TLSDir: filepath.Join(env.Volume, ".arena", "tls"), Log: log})
	stop()
	if err != nil {
		log.Error("the server stopped", "err", err)
	}
	os.Exit(code)
}
