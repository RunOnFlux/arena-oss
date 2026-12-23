// Command agent is the FluxArena agent, the entrypoint of the agent container that runs beside every game server
// (Architecture › The agent; package agent). Without arguments it runs the slot from its environment: SLOT_ID,
// BOOTSTRAP_TOKEN, NATS_URLS, GAME_HOST, GAME_PORTS, PUBLIC_PORTS, and FLUX_NODE_HOST_IP, which FluxOS sets;
// AGENT_STATE_DIR moves its state folder from /var/lib/agent and AGENT_GAME_DIR the game's volume from /game.
// NATS_CA_SHA256, the SHA-256 of a CA certificate in hex, makes every NATS connection TLS verified against that CA
// alone, which the server presents in its chain (arena plan P1.2 D33); without it a tls:// URL is checked with the
// system's roots, or, in the image, which has none, with Mozilla's roots built in (arena plan P1.3 D71).
//
// For the conformance suite (arena plan P1.2 T04) it also runs the commands of the suite's mock agent:
//
//	agent serve [-slot ID] [-data DIR] [-state DIR] [-heartbeat-ms N] [-game-uid N] [-game-gid N] [-agent ADDR]
//	            [-driver ADDR] [-bundle FILE]
//	agent pipe ADDR
//	agent listening
//
// serve is the driver mode: the agent's game side without NATS, steered through the driver API on loopback, with
// the game's host and ports from GAME_HOST, GAME_PORTS and PUBLIC_PORTS (default: the container ports). With -bundle
// it also serves a runtime image's launcher that code bundle, which calls with LAUNCHER_KEY (arena plan P2.8 D39).
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	_ "golang.org/x/crypto/x509roots/fallback" // roots for an image with none (arena plan P1.3 D71)

	"github.com/runonflux/arena-oss/agent"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if len(os.Args) > 1 {
		err = command(ctx, os.Args[1], os.Args[2:], log)
	} else {
		err = run(ctx, log)
	}
	// ErrNoConnection exits with code 0: FluxOS starts a cleanly exited container again at once (arena plan P1.3 D94).
	if err != nil && ctx.Err() == nil && !errors.Is(err, agent.ErrNoConnection) {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := agent.FromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("the slot's environment: %w", err)
	}
	cfg.Version, cfg.Log = version, log
	a, err := agent.New(cfg)
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

func command(ctx context.Context, name string, args []string, log *slog.Logger) error {
	switch name {
	case "serve":
		return serve(ctx, args, log)
	case "pipe":
		if len(args) != 1 {
			return errors.New("usage: agent pipe <addr>")
		}
		return mockagent.Pipe(args[0], os.Stdin, os.Stdout)
	case "listening":
		s, err := mockagent.Listening("/proc/net")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(s)
	}
	return fmt.Errorf("unknown command %q (none, serve, pipe or listening)", name)
}

func serve(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	c := agent.DriverConfig{GameHost: os.Getenv("GAME_HOST"), Log: log}
	fs.StringVar(&c.APIAddr, "agent", ":7070", "agent API address (plan P1.2 D1: 7070, not published)")
	fs.StringVar(&c.DriverAddr, "driver", "127.0.0.1:7090", "driver API address, on loopback")
	fs.StringVar(&c.GameDir, "data", "/game", "the game's volume as the agent sees it")
	fs.StringVar(&c.StateDir, "state", "/var/lib/agent", "where the agent keeps the matches it holds across a restart (empty: nowhere)")
	fs.StringVar(&c.SlotID, "slot", "slot-driver", "slot ID")
	fs.IntVar(&c.HeartbeatMs, "heartbeat-ms", 0, "heartbeat interval asked for in the hello reply (default 5000)")
	fs.IntVar(&c.GameUID, "game-uid", 0, "the game's user, who owns .arena/")
	fs.IntVar(&c.GameGID, "game-gid", -1, "the game's group (default: the game's user)")
	fs.StringVar(&c.Bundle, "bundle", "", "a code bundle to serve a runtime image's launcher, with LAUNCHER_KEY (arena plan P2.8 D39)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if c.Bundle != "" {
		key, err := hex.DecodeString(os.Getenv("LAUNCHER_KEY"))
		if err != nil || len(key) == 0 {
			return errors.New("-bundle needs LAUNCHER_KEY, the launcher's key in hex, as the game's container has it")
		}
		c.LauncherKey = key
	}
	if c.GameGID < 0 {
		c.GameGID = c.GameUID
	}
	container, err := agent.ParsePorts(os.Getenv("GAME_PORTS"))
	if err != nil {
		return fmt.Errorf("GAME_PORTS: %w", err)
	}
	public := container
	if v := os.Getenv("PUBLIC_PORTS"); v != "" {
		if public, err = agent.ParsePorts(v); err != nil {
			return fmt.Errorf("PUBLIC_PORTS: %w", err)
		}
	}
	if len(container) == 0 || len(public) != len(container) {
		return errors.New("GAME_PORTS (and PUBLIC_PORTS, when set) must list the same number of ports")
	}
	for i := range container {
		c.Ports = append(c.Ports, gameapi.Port{Public: public[i], Container: container[i]})
	}
	if v := os.Getenv("PORTS_PER_MATCH"); v != "" { // from the suite, in the environment: an agent before it ignores it
		if c.PortsPerMatch, err = strconv.Atoi(v); err != nil || c.PortsPerMatch < 1 {
			return fmt.Errorf("PORTS_PER_MATCH %q: 1 or more", v)
		}
	}
	return agent.ServeDriver(ctx, c)
}
