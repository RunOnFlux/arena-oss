package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

// twoUnits is an agent of a slot with two game containers, and the platform's side of it.
type twoUnits struct {
	t   *testing.T
	nc  *nats.Conn
	cfg Config
	sc  atomic.Pointer[natsapi.SlotConfig]
	// secrets are the slot's, as fleet answers.
	secrets atomic.Pointer[natsapi.SlotSecrets]
	// addrs are the agent API's addresses, one a container; agent is the running agent and stop ends it.
	addrs [2]string
	agent *Agent
	stop  func()

	events, announces, logs *nats.Subscription
}

func newTwoUnits(t *testing.T, sc *natsapi.SlotConfig, secrets *natsapi.SlotSecrets, with ...func(*twoUnits)) *twoUnits {
	t.Helper()
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	w := &twoUnits{t: t, nc: nc, cfg: testConfig(t, url)}
	w.sc.Store(sc)
	w.secrets.Store(secrets)
	w.cfg.GameHost = "127.0.0.2"
	w.cfg.More = []UnitConfig{{GameHost: "127.0.0.3", GameDir: t.TempDir(), PublicPorts: []int{23421, 23422}}}
	w.cfg.Game.HeartbeatEvery, w.cfg.Game.Watchdog, w.cfg.Game.LogFlush = 100*time.Millisecond, 3*time.Second, 50*time.Millisecond
	w.respond("slot.s1.jwks", func(*nats.Msg) []byte { return []byte(`{"keys":[]}`) })
	w.respond("slot.s1.config", func(*nats.Msg) []byte { b, _ := proto.Marshal(w.sc.Load()); return b })
	w.respond("slot.s1.secrets", func(*nats.Msg) []byte { b, _ := proto.Marshal(w.secrets.Load()); return b })
	w.events, _ = nc.SubscribeSync("slot.s1.match")
	w.announces, _ = nc.SubscribeSync("slot.s1.announce")
	w.logs, _ = nc.SubscribeSync("slot.s1.logs")
	_ = nc.Flush()
	for _, f := range with {
		f(w)
	}
	w.start()
	return w
}

func (w *twoUnits) respond(subject string, reply func(*nats.Msg) []byte) {
	w.t.Helper()
	if _, err := w.nc.Subscribe(subject, func(m *nats.Msg) { _ = m.Respond(reply(m)) }); err != nil {
		w.t.Fatal(err)
	}
}

// start starts the agent, again on its addresses after stop.
func (w *twoUnits) start() {
	w.t.Helper()
	for i := range w.addrs {
		if w.addrs[i] == "" {
			w.addrs[i] = net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(w.t)))
		}
		l, err := net.Listen("tcp", w.addrs[i])
		if err != nil {
			w.t.Fatal(err)
		}
		w.addrs[i] = l.Addr().String()
		if i == 0 {
			w.cfg.APIListener = l
		} else {
			w.cfg.More[i-1].APIListener = l
		}
	}
	a, err := New(w.cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	w.agent, w.stop = a, func() { cancel(); <-done }
	w.t.Cleanup(w.stop)
}

// game runs the game of container i until the returned stop.
func (w *twoUnits) game(i int) (stop func()) {
	w.t.Helper()
	dir, host := w.cfg.GameDir, w.cfg.GameHost
	if i > 0 {
		dir, host = w.cfg.More[i-1].GameDir, w.cfg.More[i-1].GameHost
	}
	g, err := mockgame.New(mockgame.Config{Level: 1, Ports: []int{w.cfg.GamePorts[0]}, Host: host, DataDir: dir,
		AgentURL: "http://" + w.addrs[i], MatchDuration: time.Minute, AllocationWait: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { play(ctx, w.t, g); close(done) }()
	stop = func() { cancel(); <-done }
	w.t.Cleanup(stop)
	return stop
}

// until waits for an announce that is so.
func (w *twoUnits) until(what string, ok func(*natsapi.Announce) bool) *natsapi.Announce {
	w.t.Helper()
	var a *natsapi.Announce
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); {
		if a = nextAnnounce(w.t, w.announces); ok(a) {
			return a
		}
	}
	w.t.Fatalf("%s: %s", what, prototext.Format(a))
	return nil
}

func (w *twoUnits) allocate(id string, public uint32) *natsapi.AllocateReply {
	w.t.Helper()
	b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: id, Port: public, ContainerPort: 7001,
		MaxDurationS: 600, AllocatedAt: timestamppb.Now()}})
	m, err := w.nc.Request("slot.s1.allocate", b, 5*time.Second)
	if err != nil {
		w.t.Fatal(err)
	}
	var rep natsapi.AllocateReply
	if err := proto.Unmarshal(m.Data, &rep); err != nil {
		w.t.Fatal(err)
	}
	return &rep
}

// held are the matches of each unit in an announce.
func held(a *natsapi.Announce) (out [2]string) {
	for i, u := range a.GetUnits() {
		for _, m := range u.GetGame().GetMatches() {
			out[i] += m.GetMatchId()
		}
	}
	return out
}

// TestTwoUnits (arena plan P2.11 T32, U-01, U-05): a slot with two game containers. Each has its secret, its matches and its
// logs; one game's restart ends its own match alone; an agent that restarts takes both matches back; a drain takes both.
func TestTwoUnits(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid()) //nolint:gosec // uid and gid
	w := newTwoUnits(t, &natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "s1", GameUid: uid, GameGid: gid},
		&natsapi.SlotSecrets{Version: "s1", SlotSecret: bytes.Repeat([]byte{1}, 32), CertPem: "CERT", KeyPem: "KEY",
			MoreUnits: []*natsapi.UnitSecrets{{SlotSecret: bytes.Repeat([]byte{2}, 32)}}})
	// Its config and secrets are in: a match before them is refused for that.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(w.cfg.More[0].GameDir, ".arena", "secret")); err == nil {
			break
		} else if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	w.game(0)
	a := w.until("the first container alone Ready", func(a *natsapi.Announce) bool { return a.GetGame().GetReady() })
	if len(a.GetUnits()) != 2 || a.GetUnits()[1].GetGame().GetReady() || !proto.Equal(a.GetGame(), a.GetUnits()[0].GetGame()) {
		t.Fatalf("announce %s, want two units, the second not Ready, and game the first's", prototext.Format(a))
	}
	if rep := w.allocate("m0", 23421); rep.GetReason() != "not_ready" {
		t.Errorf("a match for the container that is not Ready: %v", rep)
	}
	stop2 := w.game(1)
	a = w.until("both Ready", func(a *natsapi.Announce) bool { return a.GetUnits()[1].GetGame().GetReady() })
	if p := a.GetPorts(); len(p) != 4 || p[0].GetUnit() != 0 || p[2].GetUnit() != 1 || p[2].GetPublicPort() != 23421 || p[2].GetContainerPort() != 7001 ||
		!slices.Equal(a.GetFreePorts(), []uint32{23411, 23412, 23421, 23422}) {
		t.Errorf("ports %v free %v", p, a.GetFreePorts())
	}
	for dir, b := range map[string]byte{w.cfg.GameDir: 1, w.cfg.More[0].GameDir: 2} {
		if got, err := os.ReadFile(filepath.Join(dir, ".arena", "secret")); err != nil || string(got) != hex.EncodeToString(bytes.Repeat([]byte{b}, 32)) {
			t.Errorf("the slot secret in %s is %q, %v", dir, got, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, ".arena", "tls", "cert.pem")); err != nil || string(got) != "CERT" {
			t.Errorf("the certificate in %s: %q, %v", dir, got, err)
		}
	}

	// A match goes to the container its port is of.
	for id, port := range map[string]uint32{"m1": 23411, "m2": 23421} {
		if rep := w.allocate(id, port); !rep.GetAccepted() {
			t.Fatalf("%s refused: %v", id, rep)
		}
	}
	if rep := w.allocate("m3", 23499); rep.GetReason() != "bad_request" {
		t.Errorf("a match on another slot's port: %v", rep)
	}
	for range 2 {
		if e := nextEvent(t, w.events); e.GetConfirmed() == nil {
			t.Fatalf("%v, want confirmed", e)
		}
	}
	both := func(a *natsapi.Announce) bool { return held(a) == [2]string{"m1", "m2"} }
	w.until("a match in each", both)

	// A kick reaches the game that plays the match, in whichever container (arena plan P2.6 T17).
	kick := func(match string) *natsapi.ControlReply {
		t.Helper()
		b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_Kick_{Kick: &natsapi.Control_Kick{MatchId: match, PlayerId: "p1"}}})
		m, err := w.nc.Request("slot.s1.control", b, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rep := &natsapi.ControlReply{}
		if err := proto.Unmarshal(m.Data, rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := kick("m2"); rep.GetError() != "" || !rep.GetKick().GetTold() {
		t.Errorf("a kick from m2: %v", rep)
	}
	if rep := kick("m9"); rep.GetKick().GetReason() != "no_match" || rep.GetKick().GetTold() {
		t.Errorf("a kick from a match the slot does not hold: %v", rep)
	}
	for i, want := range []int{http.StatusNoContent, http.StatusOK} {
		resp, err := http.Get(fmt.Sprintf("http://%s/v1/match/seats?matchId=m%d", w.addrs[i], i+1))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("m%d's seats after the kick from m2: %d, want %d", i+1, resp.StatusCode, want)
		}
	}

	// The agent restarts: both matches from its first announce on.
	w.stop()
	_ = w.announces.Unsubscribe()
	w.announces, _ = w.nc.SubscribeSync("slot.s1.announce")
	_ = w.nc.Flush()
	w.start()
	if a := nextAnnounce(t, w.announces); !both(a) {
		t.Fatalf("the first announce after the agent's restart: %s", prototext.Format(a))
	}
	w.until("the config again", func(a *natsapi.Announce) bool { return a.GetUnits()[1].GetGame().GetConfigVersion() == "v1" })

	// Each line names its container.
	logs := filepath.Join(w.cfg.More[0].GameDir, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "game.log"), []byte("from the second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for found := false; !found; {
		m, err := w.logs.NextMsg(10 * time.Second)
		if err != nil {
			t.Fatal("the second container's line never came")
		}
		var b natsapi.LogBatch
		_ = proto.Unmarshal(m.Data, &b)
		for _, l := range b.GetLines() {
			if l.GetText() == "from the second" {
				if found = true; b.GetUnit() != 1 || b.GetMatchId() != "m2" {
					t.Errorf("the line is from unit %d, match %s", b.GetUnit(), b.GetMatchId())
				}
			}
		}
	}

	// The second game's process starts again: its hello ends its own match alone.
	stop2()
	w.game(1)
	if e := nextEvent(t, w.events); e.GetMatchId() != "m2" || e.GetEnded().GetReason() != "game_restarted" {
		t.Fatalf("%v, want m2 ended by its game's restart", e)
	}
	w.until("the first container's match alone", func(a *natsapi.Announce) bool {
		return held(a) == [2]string{"m1", ""} && a.GetUnits()[1].GetGame().GetReady()
	})

	// One match ends from outside, in whichever container plays it (arena plan P2.3 T07).
	if rep := w.allocate("m4", 23421); !rep.GetAccepted() {
		t.Fatalf("m4 refused: %v", rep)
	}
	if e := nextEvent(t, w.events); e.GetConfirmed() == nil {
		t.Fatalf("%v, want confirmed", e)
	}
	for match, want := range map[string]string{"m9": "no_match", "m4": ""} {
		b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_EndMatch_{EndMatch: &natsapi.Control_EndMatch{MatchId: match}}})
		m, err := w.nc.Request("slot.s1.control", b, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rep := &natsapi.ControlReply{}
		if err := proto.Unmarshal(m.Data, rep); err != nil || rep.GetError() != "" || rep.GetEnd() == nil || rep.GetEnd().GetReason() != want {
			t.Errorf("the end of %s: %v %v, want %q", match, rep, err, want)
		}
	}
	if e := nextEvent(t, w.events); e.GetMatchId() != "m4" || e.GetEnded().GetReason() != "ended_by_request" {
		t.Fatalf("%v, want m4 ended on request", e)
	}
	w.until("the first container's match alone again", func(a *natsapi.Announce) bool {
		return held(a) == [2]string{"m1", ""} && a.GetUnits()[1].GetGame().GetReady()
	})

	b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_Drain{Drain: true}})
	if _, err := w.nc.Request("slot.s1.control", b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	w.until("both draining", func(a *natsapi.Announce) bool {
		return a.GetUnits()[0].GetGame().GetDraining() && a.GetUnits()[1].GetGame().GetDraining()
	})
}

// TestTwoUnitsCode (arena plan P2.11 T33, D34): two launchers run one version. It is fetched once; the slot's code is running
// once both run it; the next version starts in neither while one of them holds a match.
func TestTwoUnitsCode(t *testing.T) {
	uid := uint32(os.Getuid()) //nolint:gosec // a uid
	version := func(body string) (string, []byte) {
		var buf bytes.Buffer
		if _, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server",
			Tool: bundle.Tool{Name: "arena build", Version: "test"}}, fstest.MapFS{"server": {Data: []byte(body), Mode: 0o755}}); err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(buf.Bytes())
		return hex.EncodeToString(s[:]), buf.Bytes()
	}
	one, first := version("one")
	two, next := version("two")
	blobs := map[string][]byte{one: first, two: next}
	var gets atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		_, _ = rw.Write(blobs[r.URL.Path[1:]])
	}))
	defer store.Close()
	code := func(sha string) *natsapi.SlotCode {
		return &natsapi.SlotCode{Sha256: sha, Bytes: uint64(len(blobs[sha])), Runtime: "go", RuntimeApi: 1, MaxFiles: 10, MaxUnpackedBytes: 1 << 20,
			CacheBytes: 4 << 20, Retry: durationpb.New(100 * time.Millisecond), LauncherLost: durationpb.New(time.Minute),
			Launcher: &natsapi.LauncherSettings{UserFirst: uid, UserLast: uid}}
	}
	keys := [2][]byte{bytes.Repeat([]byte{1}, launcherapi.KeyBytes), bytes.Repeat([]byte{2}, launcherapi.KeyBytes)}
	sc := &natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "s1", Code: code(one)}
	w := newTwoUnits(t, sc, &natsapi.SlotSecrets{Version: "s1", SlotSecret: bytes.Repeat([]byte{1}, 32), CertPem: "CERT", KeyPem: "KEY",
		LauncherKey: keys[0], MoreUnits: []*natsapi.UnitSecrets{{SlotSecret: bytes.Repeat([]byte{2}, 32), LauncherKey: keys[1]}}})
	w.respond("slot.s1.code", func(m *nats.Msg) []byte {
		var req natsapi.CodeLinkRequest
		_ = proto.Unmarshal(m.Data, &req)
		b, _ := proto.Marshal(&natsapi.CodeLink{Url: store.URL + "/" + req.GetSha256()})
		return b
	})
	// launch is a container's launcher: it takes its desired state and says the version runs.
	var gen [2]uint64
	launch := func(i int) string {
		t.Helper()
		c := &launcherapi.Client{URL: "http://" + w.addrs[i], Key: hex.EncodeToString(keys[i])}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		var d launcherapi.Desired
		var err error
		for d.Generation <= gen[i] {
			if d, err = c.Desired(ctx, gen[i]); err != nil && ctx.Err() != nil {
				t.Fatalf("container %d is told nothing: %v", i, err)
			}
			if err != nil {
				time.Sleep(50 * time.Millisecond) // its key comes with the secrets
			}
		}
		gen[i] = d.Generation
		if err := c.Report(ctx, launcherapi.Actual{Generation: d.Generation, State: launcherapi.StateRunning, Version: d.Version}); err != nil {
			t.Fatal(err)
		}
		return d.Version
	}
	stop := [2]func(){w.game(0), w.game(1)}
	if got := launch(0); got != one {
		t.Fatalf("container 0 is told to run %s", got)
	}
	a := w.until("the first container's code running", func(a *natsapi.Announce) bool {
		return a.GetUnits()[0].GetCode().GetState() == natsapi.CodeState_STATE_RUNNING && a.GetUnits()[0].GetGame().GetReady()
	})
	if a.GetCode().GetState() == natsapi.CodeState_STATE_RUNNING || a.GetCode().GetRunning() != "" || a.GetUnits()[1].GetGame().GetReady() {
		t.Fatalf("one of two launchers runs the version, and the slot says %s", prototext.Format(a))
	}
	launch(1)
	running := func(sha string) func(*natsapi.Announce) bool {
		return func(a *natsapi.Announce) bool {
			return a.GetCode().GetState() == natsapi.CodeState_STATE_RUNNING && a.GetCode().GetRunning() == sha && a.GetUnits()[1].GetGame().GetReady()
		}
	}
	w.until("the slot's code running", running(one))
	if n := gets.Load(); n != 1 {
		t.Errorf("%d downloads of one version", n)
	}

	// A match in either container holds the version of both: the second's holds the next, then the first's the one after.
	was := one
	for _, c := range []struct {
		holds int
		port  uint32
		next  string
	}{{1, 23421, two}, {0, 23411, one}} {
		if rep := w.allocate("m1", c.port); !rep.GetAccepted() {
			t.Fatalf("m1 refused by container %d: %v", c.holds, rep)
		}
		sc = proto.Clone(sc).(*natsapi.SlotConfig)
		sc.Version, sc.Code = "for "+c.next, code(c.next)
		w.sc.Store(sc)
		w.agent.configureAgain()
		w.until("the next version waiting", func(a *natsapi.Announce) bool { return a.GetCode().GetState() == natsapi.CodeState_STATE_WAITING })
		later := time.Now().Add(300 * time.Millisecond)
		a := w.until("a later announce", func(a *natsapi.Announce) bool { return a.GetSentAt().AsTime().After(later) })
		for i, u := range a.GetUnits() {
			if u.GetCode().GetState() != natsapi.CodeState_STATE_WAITING || u.GetCode().GetRunning() != was {
				t.Fatalf("container %d changes version while %d holds a match: %s", i, c.holds, prototext.Format(a))
			}
		}
		stop[c.holds]()
		stop[c.holds] = w.game(c.holds) // its hello ends m1
		for i := range 2 {
			if got := launch(i); got != c.next {
				t.Fatalf("container %d is told to run %s, not the next version", i, got)
			}
		}
		w.until("the next version running", running(c.next))
		was = c.next
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("%d downloads of two versions", n)
	}
}

// TestTwoUnitsCheckNotRun: a suite that can't run says so for both containers. buildcheck takes a report of one container
// for an older agent's, and its reason would hide this one's.
func TestTwoUnitsCheckNotRun(t *testing.T) {
	n := newTestNode(t, mockgame.Misbehaviour{}, 0, func(n *node) {
		n.second, n.sc.PortsPerMatch = &mockgame.Misbehaviour{}, 3 // two ports are no group of three: the suite refuses
	})
	r := n.report(t, time.Minute)
	if r.GetContainers() != 2 || r.GetPortsPerMatch() != 3 || r.Level != nil || r.GetItems()[0].GetStatus() != natsapi.CheckReport_CheckItem_STATUS_NOT_RUN {
		t.Fatalf("report %s, want a suite of two containers that did not run", prototext.Format(r))
	}
}

// TestTwoUnitsCheck (arena plan P2.11 D33, U-04): a build's check runs on both containers at once and sends one report. The
// build passes only when both do, and the report says which one failed.
func TestTwoUnitsCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second mockgame.Misbehaviour
		level  bool
	}{{"both-pass", mockgame.Misbehaviour{}, true}, {"check-one-fails", mockgame.Misbehaviour{SkipHeartbeats: true}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := newTestNode(t, mockgame.Misbehaviour{}, 0, func(n *node) { n.second = &tc.second })
			r := n.report(t, 3*time.Minute)
			if r.GetContainers() != 2 || (r.GetLevel() == 1) != tc.level {
				t.Fatalf("report %s, want level 1: %v", prototext.Format(r), tc.level)
			}
			seen := [2]int{}
			for _, i := range r.GetItems() {
				seen[i.GetUnit()]++
				if i.GetStatus() == natsapi.CheckReport_CheckItem_STATUS_FAILED && (tc.level || i.GetUnit() != 1) {
					t.Errorf("container %d failed %s", i.GetUnit(), i.GetName())
				}
			}
			if seen[0] == 0 || seen[0] != seen[1] {
				t.Errorf("%v items a container", seen)
			}
			n.waitReady(t, tc.level) // neither takes a match of a build that failed
			if n.a.units[1].slot.IsTesting() == tc.level {
				t.Errorf("the second container is held: %v", !tc.level)
			}
		})
	}
}
