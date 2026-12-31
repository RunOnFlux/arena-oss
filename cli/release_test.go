package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// releaseAPI stands in for the public API's releases as projects and fleet answer them. The release goes through states,
// a step at each read.
type releaseAPI struct {
	mu      sync.Mutex
	srv     *httptest.Server
	states  []map[string]any // what the release and each read answer; the last one again and again
	refuse  string           // the release is refused with this code
	confirm string           // the confirmation the release needs
	hangUp  bool             // the release's connection breaks
	onRead  func()
	path    string // of the release asked
	asked   []map[string]any
	reads   int
	token   string
}

func newReleaseAPI(t *testing.T, states ...map[string]any) *releaseAPI {
	a := &releaseAPI{states: states}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *releaseAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.token = r.Header.Get("Authorization")
	fail := func(status int, code, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message, "requestId": "req_1"})
	}
	now := func() map[string]any {
		rel := map[string]any{"releaseId": "rel_1", "env": "staging", "fromBuild": "bld_0", "toBuild": "bld_1", "mode": "RELEASE_MODE_AS_MATCHES_END"}
		for k, v := range a.states[min(a.reads, len(a.states)-1)] {
			rel[k] = v
		}
		return rel
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/releases"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.path, a.asked = r.URL.Path, append(a.asked, body)
		switch {
		case a.hangUp:
			panic(http.ErrAbortHandler)
		case a.confirm != "" && r.Header.Get("Arena-Confirmation") != a.confirm:
			w.Header().Set("Arena-Confirmation", a.confirm)
			fail(http.StatusForbidden, "confirmation_required", "a member of the org who may do this must confirm it first")
		case a.refuse != "":
			fail(http.StatusBadRequest, a.refuse, "12 moves would pass the plan's 10 this month: release at renewal")
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"preview": map[string]any{"pausedRegions": []string{"eu-central"}}, "release": now()})
		}
	case r.Method == http.MethodGet && r.URL.Path == a.path+"/rel_1":
		a.reads++
		if a.onRead != nil {
			a.onRead()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"release": now()})
	default:
		fail(http.StatusNotFound, "not_found", "no such operation")
	}
}

func releaseCmd(ctx context.Context, t *testing.T, a *releaseAPI, args ...string) (int, string, string) {
	t.Helper()
	old := waitEvery
	waitEvery = 5 * time.Millisecond
	defer func() { waitEvery = old }()
	t.Setenv("ARENA_TOKEN", "ak_agent_secret")
	t.Setenv("ARENA_API", a.srv.URL)
	var out, errOut bytes.Buffer
	code := run(ctx, append([]string{"release"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

func inState(s string) map[string]any { return map[string]any{"state": "RELEASE_STATE_" + s} }

// TestRelease (arena plan P2.2 T15, D15): arena release against a stand-in of the public API.
func TestRelease(t *testing.T) {
	inFolder(t, "project = \"prj_A\"\n")
	ctx := context.Background()

	t.Run("modes", func(t *testing.T) {
		for _, c := range []struct {
			args []string
			want string
		}{
			{nil, `{"buildId":"bld_1"}`},
			{[]string{"--mode", "as-matches-end"}, `{"buildId":"bld_1","mode":"RELEASE_MODE_AS_MATCHES_END"}`},
			{[]string{"--mode", "now"}, `{"buildId":"bld_1","mode":"RELEASE_MODE_NOW"}`},
			{[]string{"--mode", "at-renewal", "--compatible"}, `{"buildId":"bld_1","compatible":true,"mode":"RELEASE_MODE_AT_RENEWAL"}`},
		} {
			for _, env := range []string{"staging", "production"} {
				a := newReleaseAPI(t, inState("TESTING"))
				code, out, errOut := releaseCmd(ctx, t, a, append([]string{"bld_1", "--env", env}, c.args...)...)
				got, _ := json.Marshal(a.asked[0])
				if code != 0 || string(got) != c.want || a.path != "/v1/projects/prj_A/environments/"+env+"/releases" || a.reads != 0 || a.token != "Bearer ak_agent_secret" {
					t.Errorf("%v to %s: exit %d, asked %s at %s\n%s%s", c.args, env, code, got, a.path, out, errOut)
				}
				if !strings.HasPrefix(out, "rel_1\n  build    bld_1 to "+env+"\n  now      being checked on a server; until then, matches play on bld_0\n") ||
					!strings.Contains(errOut, "no new match can start in eu-central") {
					t.Errorf("printed %s%s", out, errOut)
				}
			}
		}
		for _, bad := range [][]string{{}, {"bld_1"}, {"bld_1", "--env", "qa"}, {"bld_1", "bld_2", "--env", "staging"}, {"--env", "staging", "bld_1", "--mode", "later"}} {
			a := newReleaseAPI(t, inState("TESTING"))
			if code, _, errOut := releaseCmd(ctx, t, a, bad...); code != 2 || len(a.asked) != 0 || !strings.Contains(errOut, "usage: arena release") {
				t.Errorf("%v: exit %d\n%s", bad, code, errOut)
			}
		}
		t.Setenv("ARENA_TOKEN", "")
		if code := run(ctx, []string{"release", "bld_1", "--env", "staging", "--api", "http://127.0.0.1:1"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
			t.Errorf("without a token: exit %d", code)
		}
	})

	t.Run("over-limit", func(t *testing.T) {
		a := newReleaseAPI(t, inState("TESTING"))
		a.refuse = "moves_per_month"
		code, out, errOut := releaseCmd(ctx, t, a, "bld_1", "--env", "production")
		if code != 1 || out != "" || !strings.Contains(errOut, "12 moves would pass the plan's 10 this month") || !strings.Contains(errOut, "release it with --mode at-renewal --compatible") {
			t.Errorf("exit %d\n%s%s", code, out, errOut)
		}
	})

	t.Run("wait", func(t *testing.T) {
		a := newReleaseAPI(t, map[string]any{"state": "RELEASE_STATE_TESTING", "waitsForServer": true}, inState("TESTING"), inState("TESTING"),
			map[string]any{"state": "RELEASE_STATE_MOVING", "minutesLeft": 3}, inState("DONE"))
		code, out, errOut := releaseCmd(ctx, t, a, "--wait", "--env", "staging", "bld_1")
		if code != 0 || a.reads != 4 || !strings.Contains(out, "now      staging runs it") {
			t.Errorf("exit %d after %d reads\n%s", code, a.reads, out)
		}
		// Each step once.
		for _, step := range []string{"waiting for a free server", "being checked on a server", "new matches play on it", "staging runs it"} {
			if strings.Count(errOut, step) != 1 {
				t.Errorf("%q is not said once:\n%s", step, errOut)
			}
		}
		if code, out, _ := releaseCmd(ctx, t, newReleaseAPI(t, inState("DONE")), "bld_1", "--env", "staging", "--wait", "--json"); code != 0 ||
			!json.Valid([]byte(out)) || !strings.Contains(out, `"state": "RELEASE_STATE_DONE"`) {
			t.Errorf("as JSON: exit %d\n%s", code, out)
		}
		// Servers change at their renewals over a long time, so the wait is for the check.
		renewal := map[string]any{"state": "RELEASE_STATE_MOVING", "mode": "RELEASE_MODE_AT_RENEWAL"}
		if code, out, _ := releaseCmd(ctx, t, newReleaseAPI(t, inState("TESTING"), renewal), "bld_1", "--env", "staging", "--mode", "at-renewal", "--compatible", "--wait"); code != 0 ||
			!strings.Contains(out, "it passed: each server changes to it at its next renewal") {
			t.Errorf("at renewal: exit %d\n%s", code, out)
		}
	})

	t.Run("wait-fail", func(t *testing.T) {
		a := newReleaseAPI(t, inState("TESTING"), map[string]any{"state": "RELEASE_STATE_FAILED", "failed": "Check 4 (bad seat) failed"})
		code, out, errOut := releaseCmd(ctx, t, a, "bld_1", "--env", "staging", "--wait")
		if code != 1 || !strings.Contains(out, "failed: Check 4 (bad seat) failed (staging stays on bld_0)") || !strings.Contains(errOut, "deploy a new build") {
			t.Errorf("exit %d\n%s%s", code, out, errOut)
		}
	})

	t.Run("wait-over", func(t *testing.T) {
		code, _, errOut := releaseCmd(ctx, t, newReleaseAPI(t, inState("TESTING")), "bld_1", "--env", "staging", "--wait", "--wait-timeout", "30ms")
		if code != 1 || !strings.Contains(errOut, "rel_1 had not ended after 30ms") || !strings.Contains(errOut, "Run it again to follow it") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
	})

	t.Run("stopped", func(t *testing.T) {
		stopping, stop := context.WithCancel(ctx) // what Ctrl-C does
		a := newReleaseAPI(t, inState("TESTING"))
		a.onRead = stop
		code, _, errOut := releaseCmd(stopping, t, a, "bld_1", "--env", "staging", "--wait")
		if code != 1 || !strings.Contains(errOut, "stopped waiting for rel_1. The release goes on without this command. Run it again to follow it") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
	})

	// The studio wants a member to confirm an agent's release to production (P2.2 D20, P2.10 D9).
	t.Run("confirmation", func(t *testing.T) {
		a := newReleaseAPI(t, inState("TESTING"))
		a.confirm = "cnf_01ABC"
		args := []string{"bld_1", "--env", "production", "--mode", "now"}
		code, out, errOut := releaseCmd(ctx, t, a, args...)
		if code != 1 || out != "" || !strings.Contains(errOut, "nothing is released yet") || !strings.Contains(errOut, "Developers › AI agents") ||
			!strings.Contains(errOut, "arena release bld_1 --env production --mode now --confirmation cnf_01ABC\n") || strings.Contains(errOut, "confirmation_required") {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		code, _, errOut = releaseCmd(ctx, t, a, append(args, "--confirmation", "cnf_01ABC")...)
		first, _ := json.Marshal(a.asked[0])
		if again, _ := json.Marshal(a.asked[1]); code != 0 || !bytes.Equal(first, again) { // the call confirmed, to the letter
			t.Errorf("exit %d, asked %s, then %s\n%s", code, first, again, errOut)
		}
	})

	// A command run again once its release is done, and going back while the new build is still checked.
	t.Run("nothing-to-do", func(t *testing.T) {
		a := newReleaseAPI(t, inState("DONE"))
		a.refuse = "already_current"
		if code, out, errOut := releaseCmd(ctx, t, a, "bld_1", "--env", "staging", "--wait"); code != 0 || !strings.Contains(out, "staging runs it") {
			t.Errorf("exit %d\n%s%s", code, out, errOut)
		}
		a = newReleaseAPI(t, map[string]any{"state": "RELEASE_STATE_FAILED", "failed": "rolled back", "rollback": true})
		if code, out, errOut := releaseCmd(ctx, t, a, "bld_0", "--env", "staging", "--wait"); code != 0 || a.reads != 0 ||
			!strings.Contains(out, "staging stays on bld_0: the release of bld_1 has ended") {
			t.Errorf("going back: exit %d\n%s%s", code, out, errOut)
		}
	})

	t.Run("no-answer", func(t *testing.T) {
		a := newReleaseAPI(t, inState("TESTING"))
		a.hangUp = true
		if code, _, errOut := releaseCmd(ctx, t, a, "bld_1", "--env", "staging"); code != 1 || !strings.Contains(errOut, "may have started. Run the same command again") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
	})
}
