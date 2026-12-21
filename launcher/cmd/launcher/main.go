// Command launcher is the first process of FluxArena's runtime images (arena plan P2.8 D10–D12, T04, T05): it runs as
// root, takes its desired state from the slot's agent at AGENT_URL/launcher/v1/ with LAUNCHER_KEY, and runs the
// studio's code under the sandbox (package launcher). Its own events go to stderr, which is Docker's log; the game's
// output goes to the agent only (D19).
//
//	launcher [-data /data]
//
// Without a key, or without AGENT_URL, it runs no code at all: it says why once and waits for SIGTERM, so FluxOS does
// not restart it in a loop.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/runonflux/arena-oss/launcher"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/sandbox"
)

// version is set at build time (-X main.version).
var version = "dev"

func main() {
	sandbox.Init() // the sandbox's second stage, when this process is one: first, before anything else
	os.Exit(run(os.Args[1:], os.Getenv))
}

func run(args []string, env func(string) string) int {
	fs := flag.NewFlagSet("launcher", flag.ContinueOnError)
	data := fs.String("data", "/data", "the game's volume")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	c, err := client(env)
	if err != nil {
		log.Error("the launcher runs no code", "version", version, "err", err)
		<-ctx.Done()
		return 1
	}
	log.Info("launcher started", "version", version, "agent", c.URL, "data", *data)
	if err := launcher.New(c, *data).Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("launcher stopped", "err", err)
		return 1
	}
	return 0
}

// client is the agent's launcher API from the environment the slot's spec gives the image.
func client(env func(string) string) (*launcherapi.Client, error) {
	key, url := env(launcherapi.KeyEnv), env("AGENT_URL")
	if b, err := hex.DecodeString(key); err != nil || len(b) != launcherapi.KeyBytes {
		return nil, fmt.Errorf("%s is not %d bytes in hex", launcherapi.KeyEnv, launcherapi.KeyBytes)
	}
	if url == "" {
		return nil, errors.New("AGENT_URL is not set")
	}
	return &launcherapi.Client{URL: url, Key: key, AppName: env("FLUX_APP_NAME")}, nil
}
