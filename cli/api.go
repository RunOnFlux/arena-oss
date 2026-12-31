package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// What the commands that call the public API share: how they end and what they say then, and how they wait. They exit 0
// when all went well, 1 when the work failed or was stopped, and 2 when they were called wrongly.

var errNoProject = errors.New("which game? Give --project <prj_...>, set ARENA_PROJECT, or write project in " + settingsFile)

// misused says that a command was called wrongly and answers its exit code. A mistake in arena.toml comes without the
// flags, which are not what is wrong.
func misused(w io.Writer, command string, err error, usage string) int {
	_, _ = fmt.Fprintf(w, "arena %s: %v\n", command, err)
	var fe *fileError
	if usage != "" && !errors.As(err, &fe) {
		_, _ = fmt.Fprintln(w, usage)
	}
	return 2
}

// failed says what went wrong and what to do about it, and answers the exit code.
func failed(w io.Writer, command string, err error) int {
	if errors.Is(err, context.Canceled) {
		err = errors.New("stopped")
	}
	_, _ = fmt.Fprintf(w, "arena %s: %v\n", command, err)
	var ae *apiError
	if errors.As(err, &ae) && nextSteps[ae.Code] != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", nextSteps[ae.Code])
	}
	return 1
}

// nextSteps is what to do about the API's refusals whose message does not say it. docs/errors.md explains every code.
var nextSteps = map[string]string{
	"unauthenticated":   "The token in ARENA_TOKEN is wrong, expired or revoked. Get a new one: a member signs in again, or makes an agent's token in the console under Developers › AI agents.",
	"permission_denied": "This token may not do that. Ask a member who may, or have one connect the agent with a higher role in the console under Developers › AI agents.",
	"not_found":         "Check the IDs, and that the token is of the studio whose game it is.",
	"mutable_tag":       "Push the image again under a tag you use once, and deploy that tag.",
	"image_unreadable":  "Is it pushed, and public? Servers pull it without logging in.",
	"not_amd64":         "docker buildx build --platform linux/amd64 -t <image> --push .",

	"check_failed":           "Fix the server and deploy a new build: a build that failed is never released.",
	"release_in_progress":    "Wait for that release to end, or release the build it moves away from to go back.",
	"releases_per_day":       "Try again tomorrow. Going back to the build before is always possible.",
	"moves_per_month":        "If players on the build that runs now can play on this one too, release it with --mode at-renewal --compatible.",
	"now_not_offered":        "Leave out --mode: matches then end by themselves.",
	"at_renewal_not_offered": "Leave out --mode.",
	"compatible_required":    "Add --compatible if players on the build that runs now can play on this one too. If not, leave out --mode.",
	"no_regions":             "Switch a region on in the console, under Servers › Regions.",
	"first_build_failed":     "Ask FluxArena to clear that server.",
	"code_unavailable":       "Upload the code again with arena deploy --upload, and release the new build.",
	"two_step_required":      "Give your two-step code, or your password if you have none, where you signed in. Then run this command again.",
	"confirmation_invalid": "In the console, Developers › AI agents shows the confirmation. If it waits, have a member confirm it and run this command again. " +
		"If it was used, the release was made: look at the environment's releases first. If it was declined or is too old, run the command without --confirmation to ask again.",
}

var (
	errStopped  = errors.New("stopped waiting")
	errWaitOver = errors.New("the wait is over")
)

// follow reads v again and again until it is done, for at most limit. A read that fails because FluxArena cannot be
// reached is tried again: a wait outlives a short outage. It ends with errStopped on Ctrl-C and errWaitOver at the limit.
func follow[T any](ctx context.Context, limit time.Duration, log io.Writer, v T, done func(T) bool, read func(context.Context) (T, error)) (T, error) {
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	away := false
	for !done(v) {
		select {
		case <-wctx.Done():
		case <-time.After(waitEvery):
		}
		var got T
		err := wctx.Err()
		if err == nil {
			got, err = read(wctx)
		}
		switch {
		case err == nil:
			v, away = got, false
		case ctx.Err() != nil:
			return v, errStopped
		case wctx.Err() != nil:
			return v, errWaitOver
		case !passing(err):
			return v, err
		case !away:
			away = true
			_, _ = fmt.Fprintf(log, "FluxArena did not answer (%v): trying again\n", err)
		}
	}
	return v, nil
}

// passing reports whether a call failed in a way that may pass by itself.
func passing(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusTooManyRequests || ae.Status >= http.StatusInternalServerError && ae.Status != http.StatusNotImplemented
	}
	var ue *url.Error
	return errors.As(err, &ue)
}
