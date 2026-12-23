// Command echo-game is FluxArena's example game server (arena plan P1.2 T07) and the console's sample server: package
// game, a Contract level 1 game in one file a studio can read from top to bottom, run on the image's fixed UDP ports
// 7001 to 7005 with the agent at AGENT_URL. Players speak the echo game's own protocol (package wire, README.md);
// client/ is its test client.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/runonflux/arena-oss/examples/echo-game/game"
)

// The game's container ports are part of the image, as any game's are: a build declares those it uses (Architecture ›
// Build settings), fleet maps each to a public port, and players learn the public one from their assignment.
const (
	firstPort = 7001
	portCount = 5 // 7001-7005, the most a build declares
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var ports []int
	for p := firstPort; p < firstPort+portCount; p++ {
		ports = append(ports, p)
	}
	code, err := game.Run(ctx, game.Config{AgentURL: os.Getenv("AGENT_URL"), Ports: ports, Matches: portCount, Log: log})
	stop()
	if err != nil {
		log.Error("echo-game stopped", "err", err)
	}
	os.Exit(code)
}
