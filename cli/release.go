package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// `arena release` (arena plan P2.2 T15, D15): a build is released to staging or production through the public API
// (releaseToStaging, releaseToProduction), and with --wait followed to its end (getRelease). A build the environment ran
// before is gone back to. A studio may want a member to confirm an agent's release to production: the command then says
// which confirmation waits, and --confirmation sends the same release again with it.

const releaseUsage = "usage: arena release <bld_...> --env staging|production --project <prj_...> [--api <url>] [--mode as-matches-end|now|at-renewal]\n" +
	"                     [--compatible] [--confirmation <cnf_...>] [--wait [--wait-timeout <duration>]] [--json]\n" +
	"  arena.toml in this folder: project\n" +
	"  ARENA_TOKEN: a member's session or an AI agent's token; ARENA_API: the API's address, as --api"

type releaseOptions struct {
	deployOptions
	build, env, mode, confirmation string
	compatible                     bool
}

// releaseInfo is the public API's release, as far as this command reads it. --json prints it.
type releaseInfo struct {
	ReleaseID      string `json:"releaseId,omitempty"`
	Env            string `json:"env"`
	FromBuild      string `json:"fromBuild,omitempty"`
	ToBuild        string `json:"toBuild"`
	Mode           string `json:"mode,omitempty"`
	State          string `json:"state"`
	Failed         string `json:"failed,omitempty"`
	MinutesLeft    int    `json:"minutesLeft,omitempty"`
	Rollback       bool   `json:"rollback,omitempty"`
	WaitsForServer bool   `json:"waitsForServer,omitempty"`
}

const (
	releaseTesting = "RELEASE_STATE_TESTING"
	releaseMoving  = "RELEASE_STATE_MOVING"
	releaseDone    = "RELEASE_STATE_DONE"
	releaseFailed  = "RELEASE_STATE_FAILED"
	atRenewal      = "RELEASE_MODE_AT_RENEWAL"
)

func parseRelease(args []string, stderr io.Writer) (releaseOptions, error) {
	f := flag.NewFlagSet("arena release", flag.ContinueOnError)
	f.SetOutput(stderr)
	var o releaseOptions
	f.StringVar(&o.env, "env", "", "where to release it: staging or production")
	f.StringVar(&o.project, "project", os.Getenv("ARENA_PROJECT"), "the game (prj_...); ARENA_PROJECT and arena.toml set it too")
	f.StringVar(&o.api, "api", os.Getenv("ARENA_API"), "the public API's address, e.g. https://api.example.com; ARENA_API sets it too")
	f.StringVar(&o.mode, "mode", "", "when a server changes to the build: as-matches-end (when left out), now, which ends its matches, or at-renewal, when it is next renewed")
	f.BoolVar(&o.compatible, "compatible", false, "players on the build that runs now can play on this one too; at-renewal needs it")
	f.StringVar(&o.confirmation, "confirmation", "", "a member's confirmation of this release (cnf_...), when an agent's was answered that it needs one")
	f.BoolVar(&o.wait, "wait", false, "follow the release, and exit 0 only once the environment runs the build")
	f.DurationVar(&o.waitTimeout, "wait-timeout", 15*time.Minute, "how long --wait follows it")
	f.BoolVar(&o.asJSON, "json", false, "print the release as JSON")
	for rest := args; ; { // flags may come before or after the build
		if err := f.Parse(rest); err != nil {
			return o, err
		}
		if f.NArg() == 0 {
			break
		}
		if o.build != "" {
			return o, fmt.Errorf("one build, not %s and %s", o.build, f.Arg(0))
		}
		o.build, rest = f.Arg(0), f.Args()[1:]
	}
	if err := o.readFile(); err != nil {
		return o, err
	}
	o.project = o.file.projectOr(o.project)
	switch {
	case o.build == "":
		return o, errors.New("which build? Give its ID (bld_...), as arena deploy prints it")
	case o.env == "":
		return o, errors.New("where to? Give --env staging or --env production")
	case o.env != "staging" && o.env != "production":
		return o, fmt.Errorf("--env %q: staging or production", o.env)
	case o.mode != "" && o.mode != "as-matches-end" && o.mode != "now" && o.mode != "at-renewal":
		return o, fmt.Errorf("--mode %q: as-matches-end, now or at-renewal", o.mode)
	case o.project == "":
		return o, errNoProject
	}
	return o, o.address()
}

func runRelease(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseRelease(args, stderr)
	if err != nil {
		return misused(stderr, "release", err, releaseUsage)
	}
	c, err := newClient(o.api)
	if err != nil {
		return misused(stderr, "release", err, "")
	}
	o.file.say(stderr)
	r, err := releaseBuild(ctx, c, o, stderr)
	var ae *apiError
	switch {
	case err == nil:
	case errors.As(err, &ae) && ae.Code == "confirmation_required":
		sayConfirm(stderr, ae, args)
		return 1
	case errors.As(err, &ae) && ae.Code == "already_current":
		// What was asked for is so: a command run again, as after Ctrl-C, ends well.
		r = &releaseInfo{Env: o.env, ToBuild: o.build, State: releaseDone}
	default:
		return failed(stderr, "release", err)
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r)
	} else {
		if r.ReleaseID != "" {
			_, _ = fmt.Fprintln(stdout, r.ReleaseID)
		}
		_, _ = fmt.Fprintf(stdout, "  build    %s to %s\n  now      %s\n", o.build, o.env, r.now(o.build))
	}
	if r.State == releaseFailed && r.ToBuild == o.build {
		_, _ = fmt.Fprintf(stderr, "arena release: %s was not released\n  If its check failed, its page in the console, under Servers › Builds, shows at what: fix the server and deploy a new build.\n", o.build)
		return 1
	}
	return 0
}

// cnf finds a confirmation's ID in the API's message.
var cnf = regexp.MustCompile(`\bcnf_[0-9A-Za-z]+\b`)

// sayConfirm says who confirms an agent's release and how it goes on: the very same call, which is what they confirm.
func sayConfirm(w io.Writer, ae *apiError, args []string) {
	id := ae.confirmation
	if id == "" {
		id = cnf.FindString(ae.Message)
	}
	_, _ = fmt.Fprintf(w, "arena release: nothing is released yet: the studio wants a member to confirm this release\n"+
		"  1. Ask a member who may release to production, and has a two-step code, to confirm %s\n"+
		"     in the console under Developers › AI agents.\n"+
		"  2. Then run the same command with it:\n"+
		"     arena release %s --confirmation %s\n", id, strings.Join(args, " "), id)
}

// releaseBuild starts the release and, with wait, follows it.
func releaseBuild(ctx context.Context, c *client, o releaseOptions, log io.Writer) (*releaseInfo, error) {
	base := "/v1/projects/" + url.PathEscape(o.project) + "/environments/" + o.env + "/releases"
	req := map[string]any{"buildId": o.build}
	if o.mode != "" {
		req["mode"] = "RELEASE_MODE_" + strings.ToUpper(strings.ReplaceAll(o.mode, "-", "_"))
	}
	if o.compatible {
		req["compatible"] = true
	}
	var started struct {
		Preview struct {
			PausedRegions []string `json:"pausedRegions"`
		} `json:"preview"`
		Release releaseInfo `json:"release"`
	}
	asking := *c
	asking.confirmation = o.confirmation
	if err := asking.call(ctx, http.MethodPost, base, req, &started); err != nil {
		var ae *apiError
		if !errors.As(err, &ae) { // no answer, so it may have started all the same
			if ctx.Err() != nil {
				err = errors.New("stopped before FluxArena answered")
			}
			return nil, fmt.Errorf("%w\n  The release may have started. Run the same command again: it follows that one and starts no second", err)
		}
		return nil, fmt.Errorf("release %s to %s: %w", o.build, o.env, err)
	}
	r := &started.Release
	if p := started.Preview.PausedRegions; len(p) > 0 {
		_, _ = fmt.Fprintf(log, "until it is done, no new match can start in %s: the game's one server there changes\n", strings.Join(p, ", "))
	}
	if !o.wait {
		return r, nil
	}
	id, said := r.ReleaseID, ""
	r, err := follow(ctx, o.waitTimeout, log, r, func(r *releaseInfo) bool {
		if now := r.now(o.build); now != said {
			said = now
			_, _ = fmt.Fprintf(log, "%s: %s\n", id, now)
		}
		// At renewal, each server changes when its own time comes: the wait is for the check.
		return r.State == releaseDone || r.State == releaseFailed || r.State == releaseMoving && r.Mode == atRenewal
	}, func(ctx context.Context) (*releaseInfo, error) {
		var got struct {
			Release releaseInfo `json:"release"`
		}
		err := c.call(ctx, http.MethodGet, base+"/"+url.PathEscape(id), nil, &got)
		return &got.Release, err
	})
	again := "The release goes on without this command. Run it again to follow it"
	if o.confirmation != "" { // which is used: the same call would ask for another
		again = "The release goes on without this command: follow it in the console, under Servers › Builds"
	}
	switch {
	case errors.Is(err, errStopped):
		return r, fmt.Errorf("%w for %s. %s", err, id, again)
	case errors.Is(err, errWaitOver):
		return r, fmt.Errorf("%s had not ended after %s, the --wait-timeout. %s", id, o.waitTimeout, again)
	case err != nil:
		return r, fmt.Errorf("%s goes on, but cannot be followed: %w", id, err)
	}
	return r, nil
}

// now says where a release is at, for the one who asked for build.
func (r *releaseInfo) now(build string) string {
	if r.ToBuild != build { // going back while the other's check ran ends that release, and nothing has to move
		return fmt.Sprintf("%s stays on %s: the release of %s has ended", r.Env, build, r.ToBuild)
	}
	keeps := ""
	if r.FromBuild != "" {
		keeps = "; until then, matches play on " + r.FromBuild
	}
	switch r.State {
	case releaseTesting:
		switch {
		case r.Rollback:
			return "going back to it, with no check" + keeps
		case r.WaitsForServer:
			return "waiting for a free server to check it on" + keeps
		}
		return "being checked on a server" + keeps
	case releaseMoving:
		line := "new matches play on it, and those under way end on the build they began on"
		switch r.Mode {
		case "RELEASE_MODE_NOW":
			line = "new matches play on it, and those under way are ended"
		case atRenewal:
			line = "it passed: each server changes to it at its next renewal"
		}
		if r.MinutesLeft > 0 && r.Mode != atRenewal {
			line += fmt.Sprintf(" (about %d min left)", r.MinutesLeft)
		}
		return line
	case releaseDone:
		return r.Env + " runs it"
	case releaseFailed:
		line := "failed: " + r.Failed
		if r.FromBuild != "" {
			line += " (" + r.Env + " stays on " + r.FromBuild + ")"
		}
		return line
	}
	return strings.ToLower(strings.TrimPrefix(r.State, "RELEASE_STATE_"))
}
