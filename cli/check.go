package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/runonflux/arena-oss/contract/conformance"
	"github.com/runonflux/arena-oss/images"
	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/tools"
)

// `arena check` (arena plan P2.10 T33): the suite `arena contract test --bundle` runs, on server code, with this
// release's runtime and agent images, so one command answers whether a server would pass its check.
//
// The images are <repository>:runtime-go-<version>, or runtime-<version> for a native server, and <repository>:agent-<version>. The repository is --images,
// ARENA_IMAGES, or the one a release was built with. Without one they are this machine's own, as `make image-agent` and
// `make image-runtime-go` name them, built here from the release's public source when they are missing.

const checkUsage = "usage: arena check [bundle or Go package folder] [--ports 7001/both,...] [--matches <n>] [--ports-per-match <n>] [--env KEY=VALUE]...\n" +
	"                   [--framework <go/x.y.z|none>] [--client-image <ref> [--client-env KEY=VALUE]...] [--images <repository>] [--json]\n" +
	"  needs Docker"

// localImages is the repository of images built on this machine: it is on no registry, so it is never pulled from.
const localImages = "arena"

// imageRepository is the images' repository, set at release with -ldflags "-X main.imageRepository=…".
var imageRepository = localImages

// sourceURL is the public source the images are built from.
const sourceURL = "https://github.com/runonflux/arena-oss.git"

// A server on our framework is checked with what a build of it gets when it says nothing.
const (
	frameworkMatches = 5
	firstPort        = 7001
)

// runSuite is conformance.Run, but in tests.
var runSuite = conformance.Run

type checkOptions struct {
	source, framework, images, ports string
	suite                            conformance.Options
	asJSON                           bool
}

func parseCheck(args []string, stderr io.Writer) (checkOptions, error) {
	fs := flag.NewFlagSet("arena check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := checkOptions{source: "."}
	var env, clientEnv envList
	fs.StringVar(&o.ports, "ports", "", "the build's container ports, each with its protocol (udp, tcp, both) and name, comma-separated (default: 7001/udp, or on our framework 7001/both and one more for each match)")
	fs.IntVar(&o.suite.Matches, "matches", 0, "the build's matches per server (default 1, or 5 on our framework)")
	fs.IntVar(&o.suite.PortsPerMatch, "ports-per-match", 1, "the build's ports per match")
	fs.Var(&env, "env", "an environment variable of the build, KEY=VALUE (repeatable)")
	fs.StringVar(&o.framework, "framework", "", "the FluxArena framework the server is written with, as arena build prints it, or none; a folder's is found by itself")
	fs.StringVar(&o.suite.ClientImage, "client-image", "", "your test client, which joins the game as a player; without one the seat check can't run")
	fs.Var(&clientEnv, "client-env", "an environment variable of the test client, KEY=VALUE (repeatable)")
	repository := os.Getenv("ARENA_IMAGES")
	if repository == "" {
		repository = imageRepository
	}
	fs.StringVar(&o.images, "images", repository, "the repository of FluxArena's images; ARENA_IMAGES sets it too")
	fs.BoolVar(&o.asJSON, "json", false, "print the report as JSON")
	var sources []string // before or after the flags
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return o, err
		}
		if fs.NArg() == 0 {
			break
		}
		sources, rest = append(sources, fs.Arg(0)), fs.Args()[1:]
	}
	if len(sources) > 1 {
		return o, fmt.Errorf("one bundle or folder, not %d", len(sources))
	}
	if len(sources) == 1 {
		o.source = sources[0]
	}
	o.suite.Env, o.suite.ClientEnv = env, clientEnv
	return o, nil
}

func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "arena check:", err)
		return 2
	}
	o, err := parseCheck(args, stderr)
	if err != nil {
		_ = fail(err)
		_, _ = fmt.Fprintln(stderr, checkUsage)
		return 2
	}
	if err := needsDocker(ctx); err != nil {
		return fail(err)
	}
	src, err := openSource(ctx, o.source, stderr)
	if err != nil {
		return fail(err)
	}
	defer src.done()
	if o.framework == "" {
		o.framework = src.framework
	}
	if err := o.fill(); err != nil {
		return fail(err)
	}
	s := &o.suite
	s.Bundle, s.AgentBinary, s.Log = src.path, "/agent", stderr
	name, version := "runtime-go", images.RuntimeGo()
	if src.m.Runtime == bundle.RuntimeNative {
		name, version = "runtime", images.Runtime()
	}
	if s.Image, err = image(ctx, o.images, name, version, stderr); err != nil {
		return fail(err)
	}
	if s.AgentImage, err = image(ctx, o.images, "agent", images.Agent(), stderr); err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintf(stderr, "checking %s with %d matches per server on %v; it takes a few minutes\n", src.path, s.Matches, s.Ports)
	r, err := runSuite(ctx, *s)
	if err != nil {
		return fail(err)
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r)
	} else {
		_, _ = fmt.Fprint(stdout, r.String())
	}
	switch {
	case r.Passed():
		return 0
	case onlySeatsLeft(r, s.ClientImage):
		_, _ = fmt.Fprintln(stderr, "arena check: everything that could run passed. The seat check needs a player: give your test client with --client-image to run it too")
		return 0
	}
	return 1
}

// seatItem is the suite's check that a player with a bad seat is kept out, which needs a player.
const seatItem = 4

// onlySeatsLeft is a report whose one shortcoming is that no test client was given to join as a player.
func onlySeatsLeft(r *conformance.Report, client string) bool {
	for _, c := range r.Checks {
		if !c.Advice && c.Status != conformance.Pass && (client != "" || c.Item != seatItem || c.Status != conformance.NotRun) {
			return false
		}
	}
	return true
}

// fill settles the ports and the matches, as a build that leaves them out gets them.
func (o *checkOptions) fill() error {
	s := &o.suite
	framework := o.framework != "" && o.framework != "none"
	if s.PortsPerMatch < 1 {
		return errors.New("--ports-per-match is at least 1")
	}
	if o.ports == "" {
		if s.Matches == 0 {
			s.Matches = 1
			if framework {
				s.Matches = frameworkMatches
			}
		}
		protocol := conformance.UDP
		if framework {
			protocol = conformance.Both
		}
		for i := range s.Matches * s.PortsPerMatch {
			s.Ports = append(s.Ports, conformance.Port{Number: firstPort + i, Protocol: protocol})
		}
	}
	for p := range strings.SplitSeq(o.ports, ",") {
		if o.ports == "" {
			break
		}
		port, err := conformance.ParsePort(p)
		if err != nil {
			return fmt.Errorf("--ports: %w", err)
		}
		s.Ports = append(s.Ports, port)
	}
	groups := len(s.Ports) / s.PortsPerMatch
	if len(s.Ports)%s.PortsPerMatch != 0 {
		return fmt.Errorf("--ports-per-match %d: the %d of --ports must be whole groups of it", s.PortsPerMatch, len(s.Ports))
	}
	if s.Matches == 0 {
		s.Matches = 1
		if framework {
			s.Matches = min(frameworkMatches, groups)
		}
	}
	if s.Matches < 1 || s.Matches > groups {
		return fmt.Errorf("--matches %d: 1 to %d, since each match has ports of its own", s.Matches, groups)
	}
	if len(s.ClientEnv) > 0 && s.ClientImage == "" {
		return errors.New("--client-env needs --client-image")
	}
	return nil
}

// needsDocker says what is missing where Docker does not answer.
func needsDocker(ctx context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("it runs your server in Docker, and there is no docker command on this machine. Install Docker, " +
			"or add the build and let FluxArena check it on a server")
	}
	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Os}}").CombinedOutput()
	said := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("it runs your server in Docker, which does not answer: start it and try again (%s)", said)
	}
	if said == "windows" {
		return errors.New("it runs your server in Linux containers, and Docker runs Windows ones here: switch it to Linux containers and try again")
	}
	return nil
}

// releaseVersion is a tagged version of this module, and no commit between two.
var releaseVersion = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// release is this command's version, when it is a release.
var release = func() string {
	if b, ok := debug.ReadBuildInfo(); ok && releaseVersion.MatchString(b.Main.Version) {
		return b.Main.Version
	}
	return ""
}

// image is where an image of this release is. One of a registry is pulled by the suite; one of this machine is built from
// the release's source when it is missing.
func image(ctx context.Context, repository, name, version string, log io.Writer) (string, error) {
	ref := repository + ":" + name + "-" + version
	if repository != localImages || exec.CommandContext(ctx, "docker", "image", "inspect", ref).Run() == nil { //nolint:gosec // the studio's own docker
		return ref, nil
	}
	tag := release()
	if tag == "" {
		return "", fmt.Errorf("the image %s is not on this machine, and this arena is no release: run make image-%s in the "+
			"arena-oss checkout it was built from, or name FluxArena's image repository with --images or ARENA_IMAGES", ref, name)
	}
	_, _ = fmt.Fprintf(log, "building %s from %s at %s, the first time only\n", ref, sourceURL, tag)
	cmd := exec.CommandContext(ctx, "docker", "build", "--platform", "linux/amd64", "--build-arg", "GO_VERSION="+tools.GoVersion(), //nolint:gosec // the studio's own docker
		"--build-arg", "VERSION="+version, "-f", "images/"+name+"/Dockerfile", "-t", ref, sourceURL+"#"+tag)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("build the image %s: %w", ref, err)
	}
	return ref, nil
}
