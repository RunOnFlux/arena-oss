package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestDeployImage (arena plan P2.2 T14, D15): arena deploy --image against a stand-in of the public API.
func TestDeployImage(t *testing.T) {
	image := []string{"--image", "acme/duel:1.4.2", "--project", "prj_A"}
	added := func(t *testing.T, s *standIn, want string) {
		t.Helper()
		if got, _ := json.Marshal(s.added); string(got) != want {
			t.Errorf("addBuild %s\nwant     %s", got, want)
		}
	}

	t.Run("flags", func(t *testing.T) {
		inFolder(t, "")
		s := newStandIn(t)
		code, out, errOut := deployCmd(t, s, append(image, "--port", "7001/both:game", "--port", "7002/udp", "--port", "7003", "--size", "l",
			"--players-per-match", "4", "--matches-per-server", "3", "--max-match", "10m", "--between-matches", "reset", "--readiness", "file",
			"--data-path", "/srv/data", "--env", "MODE=duel", "--test-client", "acme/bot:1", "--settings-from", "production")...)
		if code != 0 {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		added(t, s, `{"env":"production","repotag":"acme/duel:1.4.2","settings":{"dataPath":"/srv/data","env":[{"name":"MODE","value":"duel"}],`+
			`"matchesPerServer":3,"maxMatchS":600,"playersPerMatch":4,"ports":[{"name":"game","number":7001,"protocol":"PROTOCOL_BOTH"},`+
			`{"number":7002,"protocol":"PROTOCOL_UDP"},{"number":7003}],"readiness":"READINESS_FILE","recycle":"RECYCLE_RESET","size":"SIZE_L","testClient":"acme/bot:1"}}`)
		if !strings.HasPrefix(out, "bld_1\n  image    acme/duel:1.4.2 (sha256:abc)\n") || !s.auth["Bearer ak_agent_secret"] || len(s.auth) != 1 || s.declared != nil {
			t.Errorf("out %q, auth %v, uploaded %v", out, s.auth, s.declared)
		}
		s = newStandIn(t)
		if code, out, _ := deployCmd(t, s, append(image, "--json")...); code != 0 || !strings.Contains(out, `"repotag": "acme/duel:1.4.2"`) || strings.Contains(out, `"code"`) {
			t.Errorf("as JSON: exit %d\n%s", code, out)
		}
		added(t, s, `{"repotag":"acme/duel:1.4.2"}`) // every setting has a default
		for _, bad := range [][]string{
			{"--port", "udp:game"}, {"--port", "0/udp"}, {"--port", "70000"}, {"--port", "7001/sctp"}, {"--port", "7001/"}, {"--size", "2,4096,20"},
			{"--readiness", "soon"}, {"--upload", "."}, {"--upload-only"}, {"extra"},
		} {
			s := newStandIn(t)
			if code, _, errOut := deployCmd(t, s, append(image[:4:4], bad...)...); code != 2 || len(s.auth) != 0 || !strings.Contains(errOut, "usage") {
				t.Errorf("%v: exit %d, %d calls", bad, code, len(s.auth))
			}
		}
		p, _ := testBundle(t, 1<<10)
		if code, _, errOut := deployCmd(t, newStandIn(t), "--upload", p, "--project", "prj_A", "--data-path", "/data"); code != 2 || !strings.Contains(errOut, "--data-path is for an image") {
			t.Errorf("a data path of code: exit %d, %s", code, errOut)
		}
	})

	const file = "project = \"prj_A\"\n[build]\nimage = \"acme/duel:1.4.2\"\nport = [\"7001/udp:game\"]\nsize = \"s\"\nmax-match = \"10m\"\n[build.env]\nMODE = \"duel\"\nLEVEL = 3\n"
	t.Run("file", func(t *testing.T) {
		inFolder(t, file)
		s := newStandIn(t)
		if code, out, errOut := deployCmd(t, s); code != 0 || !strings.Contains(errOut, "from arena.toml: env, image, max-match, port, project, size\n") {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		added(t, s, `{"repotag":"acme/duel:1.4.2","settings":{"env":[{"name":"LEVEL","value":"3"},{"name":"MODE","value":"duel"}],"maxMatchS":600,`+
			`"ports":[{"name":"game","number":7001,"protocol":"PROTOCOL_UDP"}],"size":"SIZE_S"}}`)
	})

	t.Run("flag-wins", func(t *testing.T) {
		inFolder(t, strings.Replace(file, "prj_A", "prj_other", 1))
		s := newStandIn(t)
		if code, out, errOut := deployCmd(t, s, "--image", "acme/duel:1.5.0", "--project", "prj_A", "--size", "m", "--port", "7005/tcp", "--env", "MODE=teams"); code != 0 {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		// The flag's ports are all the ports; of the variables only the one named changes.
		added(t, s, `{"repotag":"acme/duel:1.5.0","settings":{"env":[{"name":"MODE","value":"teams"},{"name":"LEVEL","value":"3"}],"maxMatchS":600,`+
			`"ports":[{"number":7005,"protocol":"PROTOCOL_TCP"}],"size":"SIZE_M"}}`)
		t.Setenv("ARENA_PROJECT", "prj_A") // over the file's too
		if code, _, errOut := deployCmd(t, newStandIn(t)); code != 0 {
			t.Errorf("ARENA_PROJECT: exit %d, %s", code, errOut)
		}
	})

	t.Run("wait-pass", func(t *testing.T) {
		inFolder(t, "")
		s := newStandIn(t)
		s.away = 2 // a short outage does not end the wait
		code, out, errOut := deployCmd(t, s, append(image, "--wait")...)
		if code != 0 || s.reads < 3 || !strings.Contains(out, "check    passed") || strings.Count(errOut, "trying again") != 1 {
			t.Errorf("exit %d after %d reads\n%s%s", code, s.reads, out, errOut)
		}
	})
	t.Run("wait-fail", func(t *testing.T) {
		inFolder(t, "")
		s := newStandIn(t)
		s.verdict = "STATE_FAILED"
		code, out, _ := deployCmd(t, s, append(image, "--wait")...)
		if code != 1 || !strings.Contains(out, "check    failed Check 4 (bad seat) failed") {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		inFolder(t, "")
		s := newStandIn(t)
		s.verdict = "STATE_RUNNING"
		ctx, stop := context.WithCancel(context.Background()) // what Ctrl-C does
		s.onRead = stop
		code, _, errOut := deployWith(ctx, t, s, append(image, "--wait")...)
		if code != 1 || !strings.Contains(errOut, "stopped waiting: bld_1 is added and its check goes on. Run the same command again") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
	})

	t.Run("refused", func(t *testing.T) {
		inFolder(t, "")
		for _, c := range []struct {
			status     int
			code, want string
		}{
			{http.StatusBadRequest, "mutable_tag", "Push the image again under a tag you use once"},
			{http.StatusBadRequest, "image_unreadable", "Is it pushed, and public?"},
			{http.StatusUnauthorized, "unauthenticated", "The token in ARENA_TOKEN is wrong, expired or revoked. Get a new one"},
		} {
			code, out, errOut := deployCmd(t, refused(t, c.status, c.code), image...)
			if code != 1 || out != "" || !strings.Contains(errOut, c.want) || !strings.Contains(errOut, "req_1") || strings.Contains(errOut, "ak_agent") {
				t.Errorf("%s: exit %d\n%s", c.code, code, errOut)
			}
		}
		if code, _, errOut := deployCmd(t, newStandIn(t), "--image", "acme/duel:1"); code != 2 || !strings.Contains(errOut, "which game? Give --project <prj_...>, set ARENA_PROJECT, or write project in arena.toml") {
			t.Errorf("no project: exit %d\n%s", code, errOut)
		}
	})
}
