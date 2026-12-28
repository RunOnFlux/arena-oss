package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// from calls method and url from a container's address and answers the status, 0 for none.
func from(t *testing.T, addr, method, url, body string) (int, string) {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(addr)}}
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true}}
	r, _ := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	res, err := c.Do(r)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// TestAgentAPI (arena plan P2.8 container lending T32, D6): on a server whose containers work for different games, each one's
// agent API answers its own container alone, and only while its game is the one it was started for.
func TestAgentAPI(t *testing.T) {
	const red, blue = "127.0.0.22", "127.0.0.33" // the two containers' own addresses, beside that of the test's games
	addresses := func(w *twoUnits) {
		w.cfg.LookupHost = func(_ context.Context, host string) ([]string, error) {
			if host == w.cfg.GameHost {
				return []string{"127.0.0.1", red}, nil
			}
			return []string{"127.0.0.1", blue}, nil
		}
	}
	t.Run("neighbour-refused", func(t *testing.T) {
		t.Parallel()
		s := newTenants(t, func(s *tenants) { s.edit = addresses })
		s.plays(0, "red")
		s.plays(1, "blue")
		if rep := s.allocate("m2", 23421); !rep.GetAccepted() {
			t.Fatal(rep)
		}
		s.until("blue's match", func(a *natsapi.Announce) bool {
			ms := a.GetUnits()[1].GetGame().GetMatches()
			return len(ms) == 1 && ms[0].GetConfirmed()
		})
		its := s.url(1)
		bare := its[:strings.Index(its, apiPrefix)]
		if its == bare || strings.HasSuffix(its, "/") {
			t.Fatalf("AGENT_URL %s, want one with a path", its)
		}
		if code, b := from(t, blue, http.MethodGet, its+"/v1/slot", ""); code != http.StatusOK {
			t.Fatalf("its own container: %d %s", code, b)
		}
		const end = `{"matchId":"m2","reason":"completed"}`
		for name, u := range map[string]string{"with its path": its, "with no path": bare, "with red's path": bare + s.url(0)[strings.Index(s.url(0), apiPrefix):]} {
			for _, c := range []struct{ method, path, body string }{{http.MethodPost, "/v1/match/ended", end}, {http.MethodGet, "/v1/allocation?wait=0", ""},
				{http.MethodPost, "/v1/hello", `{"contract":"1.4","level":1}`}} {
				if code, b := from(t, red, c.method, u+c.path, c.body); code != http.StatusForbidden && code != http.StatusServiceUnavailable {
					t.Errorf("red's container %s %s %s: %d %s", c.method, c.path, name, code, b)
				}
			}
		}
		// The path is asked of its own container too.
		for _, u := range []string{bare, bare + apiPrefix + strings.Repeat("0", 64), bare + apiPrefix} {
			if code, _ := from(t, blue, http.MethodPost, u+"/v1/match/ended", end); code != http.StatusForbidden {
				t.Errorf("blue's container at %s: %d", u, code)
			}
		}
		a := s.until("red's calls counted", func(a *natsapi.Announce) bool { return a.GetUnits()[0].GetNeighbourCalls() > 0 })
		if ms := a.GetUnits()[1].GetGame().GetMatches(); len(ms) != 1 || a.GetUnits()[1].GetNeighbourCalls() != 0 {
			t.Errorf("blue after red's calls: %v", a.GetUnits()[1])
		}
	})

	t.Run("old-token-refused", func(t *testing.T) {
		t.Parallel()
		s := newTenants(t, func(s *tenants) { s.edit = addresses })
		s.plays(0, "red")
		s.plays(1, "blue")
		old := s.url(0)
		type answer struct {
			code int
			body string
		}
		// A long-poll of red's that is waiting when red leaves is not answered with green's match.
		waiting := make(chan answer, 1)
		go func() {
			code, b := from(t, red, http.MethodGet, old+"/v1/allocation?wait=9", "")
			waiting <- answer{code, b}
		}()
		time.Sleep(200 * time.Millisecond)
		s.lend(0, "green", "green 1")
		s.tell()
		s.plays(0, "green")
		if s.url(0) == old {
			t.Fatal("green has red's path")
		}
		if rep := s.allocate("m1", 23411); !rep.GetAccepted() {
			t.Fatal(rep)
		}
		if a := <-waiting; a.code == http.StatusOK || strings.Contains(a.body, "m1") {
			t.Errorf("red's long-poll was answered with green's match: %d %s", a.code, a.body)
		}
		if code, _ := from(t, red, http.MethodGet, old+"/v1/allocation?wait=0", ""); code != http.StatusForbidden {
			t.Errorf("red's path after red: %d", code)
		}
		// An agent that starts again refuses it still, and answers green, whose game plays on.
		s.stop()
		s.start()
		s.until("green after the agent's restart", func(a *natsapi.Announce) bool { return held(a)[0] == "m1" })
		if code, _ := from(t, red, http.MethodGet, old+"/v1/slot", ""); code != http.StatusForbidden {
			t.Errorf("red's path after a restart: %d", code)
		}
		if code, b := from(t, red, http.MethodGet, s.url(0)+"/v1/slot", ""); code != http.StatusOK {
			t.Errorf("green's path after a restart: %d %s", code, b)
		}
	})

	// A state file that cannot be read closes the API; it does not open it.
	t.Run("broken-state", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, guardFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		g := newGuard("h", dir, Config{LookupHost: func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }, RequestTimeout: time.Second}, testLog)
		r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://a/v1/slot", nil)
		r.RemoteAddr = "127.0.0.1:1"
		if _, _, code := g.admit(r); code != http.StatusForbidden {
			t.Errorf("admitted with %d", code)
		}
	})
}
