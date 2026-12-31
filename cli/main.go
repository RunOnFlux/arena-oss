// Command arena is the FluxArena CLI (Project Structure › arena-oss). It has seven commands so far:
//
//	arena init <template> <folder> [--module <path>]
//
// makes a new game's folder from a template, ready to play with arena dev (arena plan P2.10 T26; init.go).
//
//	arena build [dir] [--runtime go] [-o file]
//
// builds a Go server package for Flux (linux/amd64, no cgo) and packs it into a code bundle (arena plan P2.8 T12; build.go).
//
//	arena build <dir> --runtime native --entry <file> [--arg <argument>]... [-o file]
//
// checks a Linux server built by other tools (C, C++, .NET, Godot and other engines) against the runtime image, and packs its
// folder into a code bundle (arena plan P2.8 container lending T13; native.go).
//
//	arena deploy --upload <bundle or folder> --project <prj_...> [--api <url>] [build settings] [--wait] [--json]
//	arena deploy --image <repository:tag> --project <prj_...> [--api <url>] [build settings] [--wait] [--json]
//	arena deploy --web <folder or .zip> --project <prj_...> [--api <url>] [--web-env staging|production|none] [--json]
//
// uploads a code bundle (a folder is built first) through the public API and adds it as a code build, as the
// member or AI agent whose token is in ARENA_TOKEN (arena plan P2.8 T13; deploy.go). --image adds an image in a registry
// instead (arena plan P2.2 T14). The folder's arena.toml gives what the flags leave out (settings.go).
//
//	arena release <bld_...> --env staging|production --project <prj_...> [--api <url>] [--mode as-matches-end|now|at-renewal] [--wait] [--json]
//
// releases a build, or goes back to one, as the same member or agent (arena plan P2.2 T15; release.go).
//
//	arena check [bundle or folder]
//
// runs the suite below on server code with this release's runtime and agent images (arena plan P2.10 T33; check.go).
//
//	arena dev [folder] [--page <folder>] [--players <n>] ...
//
// runs a game's server on this computer with a stand-in for FluxArena, and opens players in browser tabs (arena plan
// P2.5-arena-dev; dev.go).
//
//	arena contract test --image <ref> --agent-image <ref> [--agent-binary <path>] [--ports 7001/udp,7002/tcp] [--env KEY=VALUE]...
//	                    [--client-image <ref> [--client-env KEY=VALUE]...] [--bundle <file>] [--matches <n>] [--ports-per-match <n>] [--json]
//
// runs the Arena Contract's conformance suite, levels 0 and 1 (contract/conformance, arena plan P1.2 T02), against a
// game image on this machine's Docker and prints the report. --ports are the build's container ports with their
// protocol (udp, tcp or both; default 7001/udp). --agent-image is the mock agent image (images/mockagent);
// ARENA_MOCKAGENT_IMAGE sets it too. With the agent's own image (images/agent) and --agent-binary /agent, the suite
// runs the real agent in its driver mode instead (arena plan P1.2 T04). --client-image is the build's test client, which joins the game as a player
// (plan P1.2 D14): without it, a game that only admits players who connect cannot pass level 1. --bundle checks a
// code bundle (`arena build`'s .arenabundle) on a runtime image given as --image (images/runtime, images/runtime-go): the agent's own
// image serves it to the image's launcher as on a runtime slot (arena plan P2.8 D39). --matches is the build's matches per server:
// above 1, the suite gives the game that many at once, one on each port (item 12; arena plan P2.11). It exits 0 when the
// game passes, 1 when a check fails or could not run, and 2 when the suite itself cannot run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/runonflux/arena-oss/contract/conformance"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

const usage = "usage: arena contract test --image <ref> --agent-image <ref> [--agent-binary <path>] [--ports 7001/udp,7002/tcp] [--env KEY=VALUE]...\n" +
	"                           [--client-image <ref> [--client-env KEY=VALUE]...] [--bundle <file>] [--matches <n>] [--ports-per-match <n>] [--json]"

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) >= 1 && args[0] == "init" {
		return runInit(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "build" {
		return runBuild(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "check" {
		return runCheck(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "deploy" {
		return runDeploy(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "release" {
		return runRelease(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "dev" {
		return runDev(ctx, args[1:], stdout, stderr)
	}
	if len(args) < 2 || args[0] != "contract" || args[1] != "test" {
		_, _ = fmt.Fprintln(stderr, usage)
		_, _ = fmt.Fprintln(stderr, initUsage)
		_, _ = fmt.Fprintln(stderr, buildUsage)
		_, _ = fmt.Fprintln(stderr, checkUsage)
		_, _ = fmt.Fprintln(stderr, deployUsage)
		_, _ = fmt.Fprintln(stderr, releaseUsage)
		_, _ = fmt.Fprintln(stderr, devUsage)
		return 2
	}
	o, asJSON, err := parse(args[2:], stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "arena: %v\n%s\n", err, usage)
		return 2
	}
	o.Log = stderr
	r, err := conformance.Run(ctx, o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "arena:", err)
		return 2
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r)
	} else {
		_, _ = fmt.Fprint(stdout, r.String())
	}
	if !r.Passed() {
		return 1
	}
	return 0
}

// envList is the repeatable --env flag.
type envList []string

func (e *envList) String() string { return strings.Join(*e, ",") }

func (e *envList) Set(v string) error {
	if !strings.Contains(v, "=") {
		return fmt.Errorf("--env %q is not KEY=VALUE", v)
	}
	*e = append(*e, v)
	return nil
}

func parse(args []string, stderr io.Writer) (conformance.Options, bool, error) {
	fs := flag.NewFlagSet("arena contract test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o conformance.Options
	var env, clientEnv envList
	ports := fs.String("ports", "", "the build's container ports, each with its protocol (udp, tcp, both) and name, comma-separated, such as 7001/udp:game (default 7001/udp)")
	fs.StringVar(&o.ClientImage, "client-image", "", "the build's test client, which joins the game as a player")
	fs.Var(&clientEnv, "client-env", "an environment variable of the test client, KEY=VALUE (repeatable)")
	fs.StringVar(&o.Image, "image", "", "the game image to check")
	fs.StringVar(&o.AgentImage, "agent-image", os.Getenv("ARENA_MOCKAGENT_IMAGE"), "the mock agent image (images/mockagent)")
	fs.StringVar(&o.AgentBinary, "agent-binary", "", "the command in the agent image (default /mockagent; /agent in the agent's own image)")
	fs.Var(&env, "env", "an environment variable of the build, KEY=VALUE (repeatable)")
	fs.StringVar(&o.Bundle, "bundle", "", "a code bundle to run on the runtime image given as --image (needs the agent's own image)")
	fs.IntVar(&o.Matches, "matches", 1, "the build's matches per server: above 1, that many are played at once, each on ports of its own")
	fs.IntVar(&o.PortsPerMatch, "ports-per-match", 1, "the build's ports per match: --ports, in their order, that many to each match")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return o, false, err
	}
	if fs.NArg() > 0 {
		return o, false, fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	if o.Image == "" {
		return o, false, errors.New("--image is required")
	}
	if o.AgentImage == "" {
		return o, false, errors.New("--agent-image (or ARENA_MOCKAGENT_IMAGE) is required until the images have a public home (arena plan P1.2 D11)")
	}
	if *ports != "" {
		for p := range strings.SplitSeq(*ports, ",") {
			port, err := conformance.ParsePort(p)
			if err != nil {
				return o, false, fmt.Errorf("--ports: %w", err)
			}
			o.Ports = append(o.Ports, port)
		}
	}
	n := max(len(o.Ports), 1)
	if o.PortsPerMatch < 1 || n%o.PortsPerMatch != 0 {
		return o, false, fmt.Errorf("--ports-per-match %d: the %d of --ports must be whole groups of it", o.PortsPerMatch, n)
	}
	if o.Matches < 1 || o.Matches > n/o.PortsPerMatch {
		return o, false, fmt.Errorf("--matches %d: 1 to %d, since each match has ports of its own", o.Matches, n/o.PortsPerMatch)
	}
	if len(clientEnv) > 0 && o.ClientImage == "" {
		return o, false, errors.New("--client-env needs --client-image")
	}
	if o.Bundle != "" && (o.AgentBinary == "" || o.AgentBinary == "/mockagent") {
		return o, false, errors.New("--bundle needs the agent's own image and --agent-binary /agent: the mock agent serves no code")
	}
	o.Env, o.ClientEnv = env, clientEnv
	return o, *asJSON, nil
}
