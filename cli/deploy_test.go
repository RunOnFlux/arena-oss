package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// standIn is the public API's code-upload and build operations as artifacts and projects answer them, with the
// faults a case asks for.
type standIn struct {
	t        *testing.T
	mu       sync.Mutex
	srv      *httptest.Server
	partSize int
	limit    int             // createCodeUpload refuses more bytes (too_large)
	failOnce map[int]bool    // part index: its first PUT answers 503
	tamper   bool            // the store keeps other bytes than sent: completeCodeUpload finds hash_mismatch
	verdict  string          // the check's state once read twice: STATE_PASSED or STATE_FAILED; empty: never checked
	declared map[string]any  // createCodeUpload's body
	parts    map[int][]byte  // received parts
	puts     map[int]int     // PUTs per part
	added    map[string]any  // addBuild's body
	reads    int             // getBuild calls
	auth     map[string]bool // Authorization headers seen on operations
	putAuth  bool            // a PUT carried Authorization
	refuse   int             // addBuild is refused with this status and code
	code     string
	away     int    // that many getBuild calls find no FluxArena
	onRead   func() // called at each getBuild
}

func newStandIn(t *testing.T) *standIn {
	s := &standIn{t: t, partSize: 64 << 10, limit: 50 << 20, failOnce: map[int]bool{}, parts: map[int][]byte{}, puts: map[int]int{},
		auth: map[string]bool{}, verdict: "STATE_PASSED"}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *standIn) fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": code, "requestId": "req_1"})
}

// partsOf lists the parts of n bytes, with links for those not received.
func (s *standIn) partsOf(n int) []map[string]any {
	var out []map[string]any
	for i, off := 0, 0; off < n; i, off = i+1, off+s.partSize {
		p := map[string]any{"index": i, "offset": strconv.Itoa(off), "bytes": strconv.Itoa(min(s.partSize, n-off))}
		if _, ok := s.parts[i]; ok {
			p["received"] = true
		} else {
			p["path"] = "/blob/part-" + strconv.Itoa(i)
		}
		out = append(out, p)
	}
	return out
}

func (s *standIn) total() int {
	n, _ := strconv.Atoi(s.declared["bytes"].(string))
	return n
}

func (s *standIn) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/blob/") {
		s.putAuth = s.putAuth || r.Header.Get("Authorization") != ""
		i, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/blob/part-"))
		s.puts[i]++
		if s.failOnce[i] {
			delete(s.failOnce, i)
			s.fail(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		b, _ := io.ReadAll(r.Body)
		s.parts[i] = b
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.auth[r.Header.Get("Authorization")] = true
	const up = "/v1/projects/prj_A/code-uploads"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == up:
		_ = json.NewDecoder(r.Body).Decode(&s.declared)
		if s.total() > s.limit {
			s.fail(w, http.StatusBadRequest, "too_large")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"upload": map[string]any{"uploadId": "upl_1", "state": "STATE_OPEN",
			"parts": s.partsOf(s.total())}})
	case r.Method == http.MethodGet && r.URL.Path == up+"/upl_1":
		_ = json.NewEncoder(w).Encode(map[string]any{"upload": map[string]any{"uploadId": "upl_1", "state": "STATE_OPEN",
			"parts": s.partsOf(s.total())}})
	case r.Method == http.MethodPost && r.URL.Path == up+"/upl_1/complete":
		var all []byte
		for i := range len(s.partsOf(s.total())) {
			all = append(all, s.parts[i]...)
		}
		if s.tamper {
			all[0] ^= 1
		}
		sum := sha256.Sum256(all)
		if hex.EncodeToString(sum[:]) != s.declared["sha256"] {
			s.fail(w, http.StatusBadRequest, "hash_mismatch")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"codeVersion": map[string]any{"codeVersionId": "cv_1",
			"sha256": s.declared["sha256"], "bytes": s.declared["bytes"]}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/prj_A/builds":
		if s.refuse != 0 {
			s.fail(w, s.refuse, s.code)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&s.added)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"build": s.detail("STATE_RUNNING")})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/prj_A/builds/bld_1":
		s.reads++
		if s.onRead != nil {
			s.onRead()
		}
		if s.away > 0 {
			s.away--
			s.fail(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		st := "STATE_RUNNING"
		if s.reads >= 2 {
			st = s.verdict
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"build": s.detail(st)})
	default:
		s.fail(w, http.StatusNotFound, "not_found")
	}
}

func (s *standIn) detail(state string) map[string]any {
	c := map[string]any{"checkId": "chk_1", "state": state}
	if s.verdict == "" { // nobody released the build, so nothing checks it
		c = nil
	}
	if state == "STATE_FAILED" {
		c["reason"] = "Check 4 (bad seat) failed"
	}
	set := map[string]any{"matchesPerServer": 5, "ports": make([]struct{}, 5)}
	if in, _ := s.added["settings"].(map[string]any); in["transports"] != nil {
		set["transports"], set["transportsFrom"] = in["transports"], "TRANSPORTS_FROM_GIVEN"
	} else if in["containers"] != nil {
		set["containers"] = in["containers"]
	}
	if image := s.added["repotag"]; image != nil {
		return map[string]any{"build": map[string]any{"id": "bld_1", "repotag": image, "digest": "sha256:abc", "settings": set}, "check": c}
	}
	return map[string]any{"build": map[string]any{"id": "bld_1", "code": map[string]any{"codeVersionId": "cv_1",
		"sha256": s.declared["sha256"]}, "settings": set}, "check": c}
}

// testBundle writes a bundle of a random file of n bytes and answers its path and bytes.
func testBundle(t *testing.T, n int) (string, []byte) {
	t.Helper()
	data := make([]byte, n)
	_, _ = rand.Read(data)
	var buf bytes.Buffer
	if _, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server",
		Tool: bundle.Tool{Name: "arena build", Version: "test"}}, fstest.MapFS{"server": {Data: data, Mode: 0o755}}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "game.arenabundle")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p, buf.Bytes()
}

// notExecutable is the bundle b with no file executable.
func notExecutable(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tr, tw := tar.NewReader(zr), tar.NewWriter(zw)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		h.Mode = 0o644
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // the test's own bundle
			t.Fatal(err)
		}
	}
	_, _ = tw.Close(), zw.Close()
	return buf.Bytes()
}

func deployCmd(t *testing.T, s *standIn, args ...string) (int, string, string) {
	t.Helper()
	return deployWith(context.Background(), t, s, args...)
}

func deployWith(ctx context.Context, t *testing.T, s *standIn, args ...string) (int, string, string) {
	t.Helper()
	old := waitEvery
	waitEvery = 5 * time.Millisecond
	defer func() { waitEvery = old }()
	t.Setenv("ARENA_TOKEN", "ak_agent_secret")
	t.Setenv("ARENA_API", s.srv.URL)
	var out, errOut bytes.Buffer
	code := run(ctx, append([]string{"deploy"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

// TestDeployUpload (arena plan P2.8 T13, D35): arena deploy --upload against a stand-in of the public API.
func TestDeployUpload(t *testing.T) {
	t.Run("flags", func(t *testing.T) {
		s := newStandIn(t)
		p, b := testBundle(t, 200<<10)
		code, out, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--port", "both:game", "--port", "tcp:admin",
			"--size", "s", "--players-per-match", "4", "--max-match", "10m", "--readiness", "api", "--env", "MODE=duel",
			"--settings-from", "production")
		if code != 0 {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		sum := sha256.Sum256(b)
		if s.declared["sha256"] != hex.EncodeToString(sum[:]) || s.declared["bytes"] != strconv.Itoa(len(b)) ||
			s.declared["manifest"].(map[string]any)["runtime"] != "go" {
			t.Errorf("declared %v", s.declared)
		}
		want := `{"code":{"codeVersionId":"cv_1"},"env":"production","settings":{"env":[{"name":"MODE","value":"duel"}],` +
			`"maxMatchS":600,"playersPerMatch":4,"ports":[{"name":"game","protocol":"PROTOCOL_BOTH"},{"name":"admin","protocol":"PROTOCOL_TCP"}],` +
			`"readiness":"READINESS_API","size":"SIZE_S"}}`
		if got, _ := json.Marshal(s.added); string(got) != want {
			t.Errorf("addBuild %s\nwant     %s", got, want)
		}
		if !strings.Contains(out, "bld_1") || !s.auth["Bearer ak_agent_secret"] || len(s.auth) != 1 || s.putAuth {
			t.Errorf("out %q, auth %v, a PUT with Authorization %v", out, s.auth, s.putAuth)
		}
		for _, bad := range [][]string{
			{"--project", "prj_A"}, {"--upload", p}, {"--upload", p, "--project", "prj_A", "--port", "7001/udp"},
			{"--upload", p, "--project", "prj_A", "--size", "custom"}, {"--upload", p, "--project", "prj_A", "--readiness", "file"},
		} {
			if code, _, _ := deployCmd(t, s, bad...); code != 2 {
				t.Errorf("%v: exit %d", bad, code)
			}
		}
	})

	// How players connect (arena plan P2.2-transports): sent in order, and the build's list printed with where it came from.
	t.Run("transports", func(t *testing.T) {
		s := newStandIn(t)
		p, _ := testBundle(t, 1<<10)
		code, out, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--transport", "webtransport:/play", "--transport", "udp")
		if code != 0 {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		if got, _ := json.Marshal(s.added["settings"]); string(got) != `{"transports":[{"path":"/play","type":"webtransport"},{"type":"udp"}]}` {
			t.Errorf("addBuild's settings %s", got)
		}
		if !strings.Contains(out, "players  connect by webtransport:/play, udp (given for this build)") {
			t.Errorf("printed %s", out)
		}
		if code, _, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--transport", "quic"); code != 2 || !strings.Contains(errOut, "write webtransport:/path") {
			t.Errorf("an unknown one: exit %d, %s", code, errOut)
		}
	})

	// Game containers per server (arena plan P2.11 T40): sent, and the matches printed are then of each.
	t.Run("containers", func(t *testing.T) {
		s := newStandIn(t)
		p, _ := testBundle(t, 1<<10)
		code, out, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--containers", "2")
		if got, _ := json.Marshal(s.added["settings"]); code != 0 || string(got) != `{"containers":2}` {
			t.Fatalf("exit %d, addBuild's settings %s\n%s", code, got, errOut)
		}
		if !strings.Contains(out, "matches  5 per container, 2 containers per server, on 5 ports") {
			t.Errorf("printed %s", out)
		}
	})

	t.Run("resume", func(t *testing.T) {
		s := newStandIn(t)
		s.failOnce[1], s.failOnce[2] = true, true
		p, _ := testBundle(t, 300<<10)
		if code, out, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A"); code != 0 {
			t.Fatalf("exit %d\n%s%s", code, out, errOut)
		}
		if s.puts[0] != 1 || s.puts[1] != 2 || s.puts[2] != 2 {
			t.Errorf("PUTs per part %v: the failed parts sent again, the others once", s.puts)
		}
	})

	t.Run("too-large", func(t *testing.T) {
		s := newStandIn(t)
		s.limit = 100 << 10
		p, _ := testBundle(t, 200<<10)
		code, _, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A")
		if code != 1 || !strings.Contains(errOut, "too_large") || len(s.puts) != 0 {
			t.Errorf("exit %d, %d parts sent: %s", code, len(s.puts), errOut)
		}
	})

	t.Run("hash", func(t *testing.T) {
		s := newStandIn(t)
		s.tamper = true
		p, _ := testBundle(t, 100<<10)
		code, _, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A")
		if code != 1 || !strings.Contains(errOut, "hash_mismatch") || s.added != nil {
			t.Errorf("exit %d, added %v: %s", code, s.added, errOut)
		}
		// A file that is not a bundle is refused before anything is sent.
		junk := filepath.Join(t.TempDir(), "x.arenabundle")
		_ = os.WriteFile(junk, []byte("not a bundle"), 0o644)
		s2 := newStandIn(t)
		if code, _, _ := deployCmd(t, s2, "--upload", junk, "--project", "prj_A"); code != 1 || s2.declared != nil {
			t.Errorf("a file that is not a bundle: exit %d, declared %v", code, s2.declared)
		}
	})

	// A bundle of an arena build that kept Windows' file modes (arena plan P2.10 T32).
	t.Run("not-executable", func(t *testing.T) {
		s := newStandIn(t)
		p, b := testBundle(t, 1<<10)
		if err := os.WriteFile(p, notExecutable(t, b), 0o644); err != nil {
			t.Fatal(err)
		}
		code, _, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A")
		if code != 1 || s.declared != nil || !strings.Contains(errOut, "build it again") {
			t.Errorf("exit %d, declared %v: %s", code, s.declared, errOut)
		}
	})

	t.Run("upload-only", func(t *testing.T) {
		s := newStandIn(t)
		p, _ := testBundle(t, 1<<10)
		code, out, errOut := deployCmd(t, s, "--upload", p, "--upload-only", "--project", "prj_A", "--framework", "go/0.9.1")
		if code != 0 || !strings.HasPrefix(out, "cv_1\n") || !strings.Contains(out, "go/0.9.1") || s.added != nil {
			t.Errorf("exit %d, added %v: %s%s", code, s.added, out, errOut)
		}
		if _, out, _ = deployCmd(t, s, "--upload", p, "--upload-only", "--project", "prj_A", "--json"); !strings.Contains(out, `"codeVersionId": "cv_1"`) {
			t.Errorf("as JSON: %s", out)
		}
		if code, _, _ = deployCmd(t, s, "--upload", p, "--upload-only", "--project", "prj_A", "--size", "s"); code != 2 {
			t.Errorf("with a build's settings: exit %d", code)
		}
	})

	t.Run("wait-not-released", func(t *testing.T) {
		s := newStandIn(t)
		s.verdict = "" // nobody releases the build
		p, _ := testBundle(t, 10<<10)
		code, _, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--wait", "--wait-timeout", "10ms")
		if code != 1 || strings.Count(errOut, checkStarts) != 2 {
			t.Errorf("exit %d; the start and the end must both say what is missing:\n%s", code, errOut)
		}
	})

	for name, verdict := range map[string]string{"wait-pass": "STATE_PASSED", "wait-fail": "STATE_FAILED"} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.verdict = verdict
			p, _ := testBundle(t, 10<<10)
			code, out, errOut := deployCmd(t, s, "--upload", p, "--project", "prj_A", "--wait")
			want := 0
			if verdict == "STATE_FAILED" {
				want = 1
			}
			if code != want || s.reads < 2 {
				t.Errorf("exit %d (want %d) after %d reads\n%s%s", code, want, s.reads, out, errOut)
			}
			if verdict == "STATE_FAILED" && !strings.Contains(out, "bad seat") {
				t.Errorf("the failure's reason is not shown: %s", out)
			}
		})
	}
}
