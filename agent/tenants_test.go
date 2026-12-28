package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

var servers atomic.Int32 // the servers of newTenants so far

var testLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// tenants is a server of two containers that work for different games: twoUnits with a launcher and its game in each, whose
// slot config names units.
type tenants struct {
	*twoUnits
	keys  [2][]byte
	store *httptest.Server

	mu    sync.Mutex
	blobs map[string][]byte
	units [2]*natsapi.UnitConfig
	own   [2]*natsapi.UnitSecrets
	n     int
	// edit, when set, changes the server before its agent starts.
	edit func(*twoUnits)
	// beacon gives the agent its beacon's port, which voice and text need.
	beacon bool
	// level is the contract level of each container's next game, and misbehave how it breaks it.
	level     [2]int
	misbehave [2]mockgame.Misbehaviour
	// ports are the ARENA_PORTS each container's last game was started with, and tcp the ports it may listen on.
	ports, tcp [2][]int
	// urls are the AGENT_URLs each container's games were started with; cleans counts its clean-ups.
	urls   [2][]string
	cleans [2]int
	// exits has the exit code of a container's game to end now.
	exits [2]chan int
}

func newTenants(t *testing.T, with ...func(*tenants)) *tenants {
	t.Helper()
	s := &tenants{blobs: map[string][]byte{}, level: [2]int{1, 1}, exits: [2]chan int{make(chan int), make(chan int)},
		keys: [2][]byte{bytes.Repeat([]byte{11}, launcherapi.KeyBytes), bytes.Repeat([]byte{12}, launcherapi.KeyBytes)}}
	s.store = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		b := s.blobs[r.URL.Path[1:]]
		s.mu.Unlock()
		_, _ = rw.Write(b)
	}))
	t.Cleanup(s.store.Close)
	for i, tenant := range []string{"red", "blue"} {
		s.lend(i, tenant, tenant+" 1")
	}
	for _, f := range with {
		f(s)
	}
	s.twoUnits = newTwoUnits(t, s.config(), s.bundle(), func(w *twoUnits) {
		// Its games' own addresses: the tests beside this one listen on the same ports.
		n := servers.Add(1)
		w.cfg.GameHost, w.cfg.More[0].GameHost = fmt.Sprintf("127.1.%d.2", n), fmt.Sprintf("127.1.%d.3", n)
		// Both containers call from this machine's loopback address.
		w.cfg.LookupHost = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
		if s.edit != nil {
			s.edit(w)
		}
		if !s.beacon {
			w.cfg.BeaconAddr = "off"
		}
		w.respond("slot.s1.code", func(m *nats.Msg) []byte {
			var req natsapi.CodeLinkRequest
			_ = proto.Unmarshal(m.Data, &req)
			b, _ := proto.Marshal(&natsapi.CodeLink{Url: s.store.URL + "/" + req.GetSha256()})
			return b
		})
	})
	for i := range 2 {
		s.launcher(i)
	}
	return s
}

// version is a code version whose server is body, in the store.
func (s *tenants) version(body string) *natsapi.SlotCode {
	var buf bytes.Buffer
	if _, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server",
		Tool: bundle.Tool{Name: "arena build", Version: "test"}}, fstest.MapFS{"server": {Data: []byte(body), Mode: 0o755}}); err != nil {
		panic(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	sha := hex.EncodeToString(sum[:])
	s.mu.Lock()
	s.blobs[sha] = buf.Bytes()
	s.mu.Unlock()
	uid := uint32(os.Getuid()) //nolint:gosec // a uid
	return &natsapi.SlotCode{Sha256: sha, Bytes: uint64(buf.Len()), Runtime: "go", RuntimeApi: 1, MaxFiles: 10, MaxUnpackedBytes: 1 << 20,
		CacheBytes: 8 << 20, Retry: durationpb.New(100 * time.Millisecond), LauncherLost: durationpb.New(time.Minute),
		Launcher: &natsapi.LauncherSettings{UserFirst: uid, UserLast: uid, StopGrace: durationpb.New(time.Second), KillEvery: durationpb.New(10 * time.Millisecond)}}
}

// lend gives container i to tenant, with new secrets that only it may hold.
func (s *tenants) lend(i int, tenant, body string) {
	c := s.version(body)
	c.Tenancy = tenant
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	v := fmt.Sprintf("s%d", s.n)
	s.own[i] = &natsapi.UnitSecrets{Version: v, SlotSecret: bytes.Repeat([]byte{byte(100 + s.n)}, 32), LauncherKey: s.keys[i],
		CertPem: "CERT of " + tenant, KeyPem: "KEY of " + tenant, CertSha256: "hash of " + tenant}
	s.units[i] = &natsapi.UnitConfig{Recycle: natsapi.SlotConfig_RECYCLE_RESET, Code: c, SecretsVersion: v}
}

func (s *tenants) config() *natsapi.SlotConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return &natsapi.SlotConfig{Version: fmt.Sprintf("v%d", s.n), Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: s.own[0].GetVersion(),
		Code: s.units[0].GetCode(), Units: []*natsapi.UnitConfig{proto.CloneOf(s.units[0]), proto.CloneOf(s.units[1])}}
}

func (s *tenants) bundle() *natsapi.SlotSecrets {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.own[0]
	return &natsapi.SlotSecrets{Version: o.GetVersion(), SlotSecret: o.GetSlotSecret(), LauncherKey: o.GetLauncherKey(), CertPem: o.GetCertPem(),
		KeyPem: o.GetKeyPem(), CertSha256: o.GetCertSha256(), NextCertPem: o.GetNextCertPem(), NextKeyPem: o.GetNextKeyPem(),
		MoreUnits: []*natsapi.UnitSecrets{proto.CloneOf(s.own[1])}}
}

// tell has fleet say what lend and the units now are.
func (s *tenants) tell() {
	s.secrets.Store(s.bundle())
	s.sc.Store(s.config())
	s.agent.configureAgain()
}

func (s *tenants) dir(i int) string {
	if i == 0 {
		return s.cfg.GameDir
	}
	return s.cfg.More[i-1].GameDir
}

// launcher is container i's, with a real game process in its place: it starts what it is told with the AGENT_URL it is told,
// starts it again when it exits, and empties the volume.
func (s *tenants) launcher(i int) {
	c := &launcherapi.Client{URL: "http://" + s.addrs[i], Key: hex.EncodeToString(s.keys[i])}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var stop func()
	go func() {
		defer close(done)
		var gen uint64
		var now launcherapi.Desired
		var rep launcherapi.Actual
		type exit struct {
			code int
			of   uint64
		}
		exited := make(chan exit)
		asks := make(chan launcherapi.Desired)
		go func() {
			var after uint64
			for ctx.Err() == nil {
				d, err := c.Desired(ctx, after)
				if err != nil {
					time.Sleep(20 * time.Millisecond) // its key comes with the secrets
					continue
				}
				after = d.Generation
				select {
				case asks <- d:
				case <-ctx.Done():
				}
			}
		}()
		var run uint64
		start := func() {
			run++
			gctx, end := context.WithCancel(ctx)
			ended := make(chan struct{})
			id, d := run, now
			go func() {
				defer close(ended)
				code := s.process(gctx, i, d)
				select {
				case exited <- exit{code, id}:
				case <-gctx.Done():
				}
			}()
			stop = func() { end(); <-ended }
		}
		report := func() {
			for ctx.Err() == nil && c.Report(ctx, rep) != nil {
				time.Sleep(20 * time.Millisecond)
			}
		}
		for {
			select {
			case <-ctx.Done():
				if stop != nil {
					stop()
				}
				return
			case e := <-exited:
				if e.of != run {
					continue
				}
				rep.LastExit, rep.Restarts = &launcherapi.Exit{Code: e.code, At: time.Now()}, rep.Restarts+1
				if e.code != 0 {
					time.Sleep(100 * time.Millisecond) // the launcher's backoff, in short
				}
				start()
				report()
			case d := <-asks:
				same := now
				same.Generation = d.Generation
				if fmt.Sprint(same) == fmt.Sprint(d) && d.Action == launcherapi.ActionRun {
					now, rep.Generation = d, d.Generation
					report()
					continue
				}
				if stop != nil {
					stop()
					stop = nil
					rep.LastExit = &launcherapi.Exit{At: time.Now()}
				}
				now, gen = d, d.Generation
				rep = launcherapi.Actual{Generation: gen, State: launcherapi.StateIdle, LastExit: rep.LastExit}
				switch d.Action {
				case launcherapi.ActionRun:
					start()
					rep.State, rep.Version = launcherapi.StateRunning, d.Version
				case launcherapi.ActionClean:
					es, _ := os.ReadDir(s.dir(i))
					for _, e := range es {
						if e.Name() != ".arena" {
							_ = os.RemoveAll(filepath.Join(s.dir(i), e.Name()))
						}
					}
					s.mu.Lock()
					s.cleans[i]++
					s.mu.Unlock()
					rep = launcherapi.Actual{Generation: gen, State: launcherapi.StateClean}
				}
				report()
			}
		}
	}()
	s.t.Cleanup(func() { cancel(); <-done })
}

// process is container i's game until it exits.
func (s *tenants) process(ctx context.Context, i int, d launcherapi.Desired) int {
	host := s.cfg.GameHost
	if i > 0 {
		host = s.cfg.More[i-1].GameHost
	}
	s.mu.Lock()
	s.urls[i] = append(s.urls[i], d.AgentURL)
	s.ports[i], s.tcp[i] = d.Ports, d.TCPPorts
	level, mis := s.level[i], s.misbehave[i]
	s.mu.Unlock()
	g, err := mockgame.New(mockgame.Config{Level: level, Ports: d.Ports[:1], Host: host, DataDir: s.dir(i), AgentURL: d.AgentURL,
		MatchDuration: time.Minute, AllocationWait: 1, Poll: 50 * time.Millisecond, Misbehave: mis, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		s.t.Error(err)
		return 1
	}
	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	code := make(chan int, 1)
	go func() {
		c, err := g.Run(gctx)
		if err != nil && gctx.Err() == nil {
			s.t.Errorf("the game of container %d stopped with %d: %v", i, c, err)
		}
		code <- c
	}()
	select {
	case c := <-code:
		return c
	case c := <-s.exits[i]:
		cancel()
		<-code
		return c
	}
}

func (s *tenants) url(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.urls[i]) == 0 {
		return ""
	}
	return s.urls[i][len(s.urls[i])-1]
}

// plays waits until container i runs body's version for tenant and is Ready.
func (s *tenants) plays(i int, tenant string) *natsapi.Announce {
	s.t.Helper()
	sha := s.units[i].GetCode().GetSha256()
	return s.until(tenant+" ready in container "+unitName(i), func(a *natsapi.Announce) bool {
		c := a.GetUnits()[i].GetCode()
		return c.GetRunning() == sha && c.GetState() == natsapi.CodeState_STATE_RUNNING && c.GetTenancy() == tenant && a.GetUnits()[i].GetGame().GetReady()
	})
}

// wrote are all the texts a container's volume had in .arena/ files the game reads, seen by a watcher that never stops
// looking.
type wrote struct {
	mu   sync.Mutex
	seen [2]map[string]bool
}

func (s *tenants) watchSecrets() *wrote {
	w := &wrote{seen: [2]map[string]bool{{}, {}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			for i := range 2 {
				for _, f := range []string{"secret", "tls/cert.pem", "tls/key.pem", "tls/cert.next.pem", "tls/key.next.pem"} {
					if b, err := os.ReadFile(filepath.Join(s.dir(i), ".arena", f)); err == nil {
						w.mu.Lock()
						w.seen[i][string(b)] = true
						w.mu.Unlock()
					}
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	s.t.Cleanup(func() { cancel(); <-done })
	return w
}

func (w *wrote) has(i int, text string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[i][text]
}

func (s *tenants) control(c *natsapi.Control) {
	s.t.Helper()
	b, _ := proto.Marshal(c)
	m, err := s.nc.Request("slot.s1.control", b, 5*time.Second)
	if err != nil {
		s.t.Fatal(err)
	}
	var rep natsapi.ControlReply
	if err := proto.Unmarshal(m.Data, &rep); err != nil || rep.GetError() != "" {
		s.t.Fatalf("control: %v %s", err, rep.GetError())
	}
}

// TestTwoTenants (arena plan P2.8 container lending T30, T31, T33): two games in the two containers of one server. What
// happens to one, a new version, a clean-up, another game, a drain, a check, leaves the other's match as it is.
func TestTwoTenants(t *testing.T) {
	t.Run("one-leaves-other-plays", func(t *testing.T) {
		t.Parallel()
		s := newTenants(t)
		s.plays(0, "red")
		s.plays(1, "blue")
		if rep := s.allocate("m2", 23421); !rep.GetAccepted() {
			t.Fatalf("blue's match: %v", rep)
		}
		blue := func(a *natsapi.Announce) bool {
			ms := a.GetUnits()[1].GetGame().GetMatches()
			return len(ms) == 1 && ms[0].GetMatchId() == "m2" && ms[0].GetConfirmed()
		}
		s.until("blue's match", blue)
		s.mu.Lock()
		starts := len(s.urls[1])
		s.mu.Unlock()

		// Red releases its next version: nothing waits for blue's match.
		s.units[0].Code = s.version("red 2")
		s.units[0].Code.Tenancy = "red"
		s.tell()
		if a := s.plays(0, "red"); !blue(a) {
			t.Fatalf("blue's match after red's release: %s", prototext.Format(a))
		}
		// Red leaves in the middle of blue's match and green gets its container.
		s.lend(0, "green", "green 1")
		s.tell()
		if a := s.plays(0, "green"); !blue(a) || a.GetUnits()[1].GetCode().GetTenancy() != "blue" {
			t.Fatalf("blue's match after green came: %s", prototext.Format(a))
		}
		if rep := s.allocate("m3", 23411); !rep.GetAccepted() {
			t.Fatalf("green's match: %v", rep)
		}
		a := s.until("a match each", func(a *natsapi.Announce) bool { return held(a) == [2]string{"m3", "m2"} })
		if !blue(a) {
			t.Error("blue's match is not confirmed any more")
		}
		s.mu.Lock()
		if s.cleans != [2]int{1, 0} || len(s.urls[1]) != starts {
			t.Errorf("clean-ups %v and %d starts of blue's game, want red's container cleaned once and blue's game never started again", s.cleans, len(s.urls[1]))
		}
		s.mu.Unlock()
		for {
			m, err := s.events.NextMsg(100 * time.Millisecond)
			if err != nil {
				break
			}
			var e natsapi.MatchEvent
			_ = proto.Unmarshal(m.Data, &e)
			if e.GetConfirmed() == nil {
				t.Errorf("an event of a match nobody touched: %v", &e)
			}
		}
		// A match for a tenant that is gone is not given to the one that came.
		b, _ := proto.Marshal(&natsapi.AllocateRequest{Tenancy: "red", Match: &natsapi.Match{MatchId: "m4", Port: 23412, ContainerPort: 7002, MaxDurationS: 60}})
		m, err := s.nc.Request("slot.s1.allocate", b, 5*time.Second)
		var rep natsapi.AllocateReply
		if err != nil || proto.Unmarshal(m.Data, &rep) != nil || rep.GetReason() != "other_tenant" {
			t.Errorf("a match of red's: %v %v", &rep, err)
		}
	})

	// A fleet that names no units has one game on the whole server (TestTwoUnits and TestTwoUnitsCode have the rest).
	t.Run("old-config", func(t *testing.T) {
		t.Parallel()
		s := newTenants(t)
		s.plays(0, "red")
		s.plays(1, "blue")
		one := s.config()
		one.Units = nil
		sec := s.bundle()
		sec.MoreUnits[0].CertPem, sec.MoreUnits[0].KeyPem = "", ""
		s.secrets.Store(sec)
		s.sc.Store(one)
		s.agent.configureAgain()
		a := s.until("red in both", func(a *natsapi.Announce) bool {
			return a.GetCode().GetState() == natsapi.CodeState_STATE_RUNNING && a.GetCode().GetRunning() == one.GetCode().GetSha256() &&
				a.GetUnits()[0].GetGame().GetReady() && a.GetUnits()[1].GetGame().GetReady()
		})
		for i, u := range a.GetUnits() {
			if u.GetCode().GetTenancy() != "red" || u.GetCode().GetRunning() != one.GetCode().GetSha256() {
				t.Errorf("container %d: %s", i, prototext.Format(u))
			}
		}
		if b, err := os.ReadFile(filepath.Join(s.dir(1), ".arena", "tls", "key.pem")); err != nil || string(b) != "KEY of red" {
			t.Errorf("the second container's key %q %v, want the one they share", b, err)
		}
		if u := s.url(1); strings.Contains(u, apiPrefix) {
			t.Errorf("AGENT_URL %s, want one without a path", u)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.tcp[0] != nil || s.tcp[1] != nil {
			t.Errorf("one game on the whole server is kept to TCP ports %v", s.tcp)
		}
	})

	// A config fleet did not write whole is not half applied.
	t.Run("half-config-refused", func(t *testing.T) {
		t.Parallel()
		s := newTenants(t)
		s.plays(0, "red")
		bad := s.config()
		bad.Units = bad.Units[:1]
		if _, err := s.agent.configs(bad); err == nil {
			t.Error("a config of one container taken for a server of two")
		}
		bad = s.config()
		bad.Units[1].Code.Tenancy = ""
		if _, err := s.agent.configs(bad); err == nil {
			t.Error("a config that does not say whom a container works for was taken")
		}
	})

	t.Run("logs", func(t *testing.T) { t.Parallel(); testTenantLogs(t) })
	t.Run("voice", func(t *testing.T) { t.Parallel(); testTenantVoice(t) })
	t.Run("secrets", func(t *testing.T) { t.Parallel(); testTenantSecrets(t) })
	t.Run("check-beside-play", func(t *testing.T) { t.Parallel(); testCheckBesidePlay(t) })
	t.Run("one-drains", func(t *testing.T) { t.Parallel(); testOneDrains(t) })
}

// testTenantSecrets: no volume ever holds a secret of another tenant than its own, not for a moment and not when fleet writes the next
// tenant's before it says that there is one.
func testTenantSecrets(t *testing.T) {
	s := newTenants(t)
	w := s.watchSecrets()
	s.plays(0, "red")
	s.plays(1, "blue")
	text := func(i int) string { return hex.EncodeToString(s.own[i].GetSlotSecret()) }
	red, blue := text(0), text(1)
	for i, want := range []string{"KEY of red", "KEY of blue"} {
		if b, err := os.ReadFile(filepath.Join(s.dir(i), ".arena", "tls", "key.pem")); err != nil || string(b) != want {
			t.Errorf("container %d's key %q %v, want %q", i, b, err, want)
		}
	}
	// Fleet has written green's secrets for the first container and not yet lent it: red's game must not read them, though the
	// agent asks for secrets now, as the second container's certificate has a next one.
	// Red's own next version is no longer to be had by then, and green's is not to come in its place.
	before := proto.CloneOf(s.units[0])
	before.SecretsVersion = "s-red-next"
	s.lend(0, "green", "green 1")
	green, lent := text(0), s.units[0]
	s.units[0] = before
	s.own[1].Version, s.own[1].NextCertPem, s.own[1].NextKeyPem = "s-next", "NEXT CERT of blue", "NEXT KEY of blue"
	s.units[1].SecretsVersion = "s-next"
	s.tell()
	for end := time.Now().Add(10 * time.Second); !w.has(1, "NEXT KEY of blue"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("blue's next key never came")
		}
	}
	time.Sleep(300 * time.Millisecond) // three tries of the config
	if w.has(0, green) || w.has(0, "KEY of green") {
		t.Fatal("red's volume held green's secrets")
	}
	s.units[0] = lent
	s.tell()
	s.plays(0, "green")
	for i, never := range [][]string{{blue, "KEY of blue", "NEXT KEY of blue", "CERT of blue"}, {red, green, "KEY of red", "KEY of green", "CERT of red"}} {
		for _, x := range never {
			if w.has(i, x) {
				t.Errorf("container %d's volume held %q", i, x)
			}
		}
	}
	if !w.has(0, green) || !w.has(0, red) || !w.has(1, blue) {
		t.Error("the watcher missed secrets that were there")
	}
	// One key for two tenants, or a container without its own, is no bundle.
	for _, change := range []func(*natsapi.SlotSecrets){
		func(b *natsapi.SlotSecrets) { b.MoreUnits[0].KeyPem = b.GetKeyPem() },
		func(b *natsapi.SlotSecrets) { b.MoreUnits[0].SlotSecret = b.GetSlotSecret() },
		func(b *natsapi.SlotSecrets) { b.MoreUnits[0].CertPem, b.MoreUnits[0].KeyPem = "", "" },
	} {
		b := s.bundle()
		change(b)
		if _, err := s.agent.secretsOf(b); err == nil {
			t.Error("a bundle that gives two containers one secret was taken")
		}
	}
}

// testCheckBesidePlay: a container's build is checked while its neighbour's match goes on, and the report is of one container.
func testCheckBesidePlay(t *testing.T) {
	s := newTenants(t)
	reports := make(chan *natsapi.CheckReport, 1)
	s.respond("slot.s1.check", func(m *nats.Msg) []byte {
		var r natsapi.CheckReport
		_ = proto.Unmarshal(m.Data, &r)
		select {
		case reports <- &r:
		default:
		}
		b, _ := proto.Marshal(&natsapi.CheckAck{CheckId: r.GetCheckId()})
		return b
	})
	s.plays(0, "red")
	s.plays(1, "blue")
	if rep := s.allocate("m1", 23411); !rep.GetAccepted() {
		t.Fatal(rep)
	}
	s.lend(1, "green", "green 1")
	s.units[1].Ports = []*natsapi.GamePort{{Number: 7001, Protocol: natsapi.GamePort_PROTOCOL_UDP}}
	s.units[1].MatchesPerServer = 1
	s.units[1].Check = &natsapi.TestCheck{CheckId: "chk_1", Quick: true, PortsWithin: durationpb.New(20 * time.Second), HelloWithin: durationpb.New(20 * time.Second),
		Heartbeat: durationpb.New(100 * time.Millisecond), ConfirmWithin: durationpb.New(5 * time.Second), ControlWithin: durationpb.New(5 * time.Second),
		MatchLength: durationpb.New(3 * time.Second), ExitWithin: durationpb.New(5 * time.Second)}
	s.tell()
	select {
	case r := <-reports:
		if r.GetCheckId() != "chk_1" || r.GetContainers() != 1 || r.Level == nil || slices.ContainsFunc(r.GetItems(), func(i *natsapi.CheckReport_CheckItem) bool { return i.GetUnit() != 0 }) {
			t.Fatalf("report %s, want one container that passed", prototext.Format(r))
		}
	case <-time.After(time.Minute):
		t.Fatal("no report")
	}
	a := s.plays(1, "green")
	if ms := a.GetUnits()[0].GetGame().GetMatches(); len(ms) != 1 || ms[0].GetMatchId() != "m1" {
		t.Errorf("red's match after its neighbour's check: %v", ms)
	}
	if n := len(s.urls[0]); n != 1 {
		t.Errorf("red's game was started %d times", n)
	}
}

// testOneDrains: a drain and a restart of one container, by command and by config.
func testOneDrains(t *testing.T) {
	s := newTenants(t)
	s.plays(0, "red")
	s.plays(1, "blue")
	drains := func(a *natsapi.Announce) [2]bool {
		return [2]bool{a.GetUnits()[0].GetGame().GetDraining(), a.GetUnits()[1].GetGame().GetDraining()}
	}
	s.control(&natsapi.Control{Command: &natsapi.Control_DrainUnit_{DrainUnit: &natsapi.Control_DrainUnit{Unit: 1, Drain: true}}})
	s.until("blue alone draining", func(a *natsapi.Announce) bool { return drains(a) == [2]bool{false, true} })
	if rep := s.allocate("m1", 23411); !rep.GetAccepted() {
		t.Errorf("red's match beside a draining neighbour: %v", rep)
	}
	if rep := s.allocate("m2", 23421); rep.GetReason() != "draining" {
		t.Errorf("a match for the draining container: %v", rep)
	}
	s.tell() // a config that does not speak of it leaves the drain
	s.until("the config", func(a *natsapi.Announce) bool {
		return a.GetUnits()[1].GetGame().GetConfigVersion() == s.sc.Load().GetVersion()
	})
	if a := nextAnnounce(t, s.announces); drains(a) != [2]bool{false, true} {
		t.Errorf("draining %v after another config", drains(a))
	}
	s.units[0].Drain, s.units[1].Drain = proto.Bool(true), proto.Bool(false)
	s.tell()
	s.until("red draining and blue not, by the config", func(a *natsapi.Announce) bool { return drains(a) == [2]bool{true, false} })
	s.mu.Lock()
	red, blue := len(s.urls[0]), len(s.urls[1])
	s.mu.Unlock()
	s.control(&natsapi.Control{Command: &natsapi.Control_RestartUnit_{RestartUnit: &natsapi.Control_RestartUnit{Unit: 1, Now: true}}})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		now := [2]int{len(s.urls[0]), len(s.urls[1])}
		s.mu.Unlock()
		if now == [2]int{red, blue + 1} {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("games started %v times, want blue's once more than %d and red's %d", now, blue, red)
		}
	}
	b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_DrainUnit_{DrainUnit: &natsapi.Control_DrainUnit{Unit: 2, Drain: true}}})
	m, err := s.nc.Request("slot.s1.control", b, 5*time.Second)
	var rep natsapi.ControlReply
	if err != nil || proto.Unmarshal(m.Data, &rep) != nil || rep.GetError() == "" {
		t.Errorf("a drain of a container that is not there: %v %v", &rep, err)
	}
}

// testTenantLogs: whatever comes late, no line is ever sent in another game's name than its own.
func testTenantLogs(t *testing.T) {
	s := newTenants(t)
	s.plays(0, "red")
	s.plays(1, "blue")
	ctx, cancel := context.WithCancel(context.Background())
	var writers sync.WaitGroup
	defer writers.Wait()
	defer cancel()
	// The launcher of the first container hands over red's lines without end, also those it still has when red has left.
	c := &launcherapi.Client{URL: "http://" + s.addrs[0], Key: hex.EncodeToString(s.keys[0])}
	var gone atomic.Pointer[time.Time]
	writers.Go(func() {
		for ctx.Err() == nil {
			at := time.Now()
			if g := gone.Load(); g != nil {
				at = *g
			}
			_ = c.Logs(ctx, []launcherapi.LogLine{{Source: launcherapi.SourceStdout, At: at, Text: "red output"}})
			time.Sleep(time.Millisecond)
		}
	})
	file := func(i int) string { return filepath.Join(s.dir(i), "logs", "game.log") }
	write := func(i int, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file(i)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file(i), []byte(strings.Repeat(text+"\n", 100)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(0, "red file")
	write(1, "blue file")
	sent := map[string]map[string]int{} // by tenancy, the first word of its lines
	read := func(until func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !until(); {
			m, err := s.logs.NextMsg(100 * time.Millisecond)
			if err != nil {
				if time.Now().After(end) {
					t.Fatalf("lines that never came; so far %v", sent)
				}
				continue
			}
			var b natsapi.LogBatch
			if err := proto.Unmarshal(m.Data, &b); err != nil {
				t.Fatal(err)
			}
			for _, l := range b.GetLines() {
				// Before its first config the agent knows of no tenant, and there is no game yet.
				if !b.GetTenancyKnown() && l.GetSource() != gameapi.SourceAgent {
					t.Fatalf("a line that does not say whose it is: %v", l)
				}
				w, _, _ := strings.Cut(l.GetText(), " ")
				if sent[b.GetTenancy()] == nil {
					sent[b.GetTenancy()] = map[string]int{}
				}
				sent[b.GetTenancy()][w]++
			}
		}
	}
	read(func() bool { return sent["red"]["red"] > 100 && sent["blue"]["blue"] >= 100 })
	now := time.Now()
	gone.Store(&now)
	write(0, "red late, in a file the clean-up meets")
	s.lend(0, "green", "green 1")
	s.tell()
	s.plays(0, "green")
	write(0, "green file")
	read(func() bool { return sent["green"]["green"] >= 100 })
	for tenant, words := range sent {
		for w, n := range words {
			if (w == "red" || w == "green" || w == "blue") && w != tenant {
				t.Errorf("%d lines of %s's in %q's name", n, w, tenant)
			}
		}
	}
	// An agent that starts again keeps the two apart before its config is there.
	cancel()
	writers.Wait()
	s.stop()
	a, err := New(s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !a.apart.Load() {
		t.Error("the agent started again and takes the two games for one")
	}
}

// testTenantVoice: a game's rooms end when it leaves, and those of one container never take what its neighbour may use.
func testTenantVoice(t *testing.T) {
	s := newTenants(t, func(s *tenants) { s.beacon = true })
	s.plays(0, "red")
	s.plays(1, "blue")
	sc := s.config()
	sc.Settings, sc.BeaconPort = &natsapi.AgentSettings{CommsRooms: proto.Uint32(1), CommsVoices: proto.Uint32(2)}, 23431
	s.sc.Store(sc)
	s.agent.configureAgain()
	v, us := &s.agent.voice, s.agent.units
	there := func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return s.agent.settings().commsRooms == 1 && uint32(v.public) == sc.GetBeaconPort() && v.port != nil
	}
	for end := time.Now().Add(10 * time.Second); !there(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the settings and the port never came")
		}
	}
	open := func(match string, u *unit) (*comms.Room, error) {
		return v.open(match, comms.Modes{Voice: comms.Team, Text: comms.Team}, comms.Limits{Players: 4, Voices: 2, Quiet: time.Second, TextQueue: 1 << 16}, u)
	}
	red, err := open("m1", us[0])
	if err != nil {
		t.Fatal(err)
	}
	if again, err := open("m1", us[0]); err != nil || again != red {
		t.Errorf("the match's room again: %v", err)
	}
	if _, err := open("m2", us[0]); !errors.Is(err, comms.ErrFull) {
		t.Errorf("a room over the container's: %v", err)
	}
	blue, err := open("m3", us[1])
	if err != nil {
		t.Fatalf("the neighbour's room beside a full container: %v", err)
	}
	s.lend(0, "green", "green 1")
	next := s.config()
	next.Settings, next.BeaconPort = sc.GetSettings(), sc.GetBeaconPort()
	s.secrets.Store(s.bundle())
	s.sc.Store(next)
	s.agent.configureAgain()
	s.plays(0, "green")
	if v.room("m1") != nil {
		t.Error("red's room is there after red")
	}
	if v.room("m3") != blue {
		t.Error("blue's room ended with red")
	}
}

// TestLevel0Runtime (arena plan P2.8 container lending T35, D29): a level 0 game on a runtime image, beside a neighbour. It is
// given its build's ports alone, its exit ends its match, and the next process takes the next one; one that plays past its
// match's end is started again.
func TestLevel0Runtime(t *testing.T) {
	t.Parallel()
	s := newTenants(t, func(s *tenants) {
		s.level[0] = 0
		s.edit = func(w *twoUnits) { w.cfg.Game.HelloWithin = time.Second }
		s.misbehave[0] = mockgame.Misbehaviour{IgnoreMaxDuration: true}
		s.units[0].MaxLevel = proto.Uint32(0)
		s.units[0].Ports = []*natsapi.GamePort{{Number: 7001, Protocol: natsapi.GamePort_PROTOCOL_UDP}}
		s.units[0].MatchesPerServer = 1
	})
	s.plays(0, "red")
	s.plays(1, "blue")
	s.mu.Lock()
	if !slices.Equal(s.ports[0], []int{7001}) || !slices.Equal(s.tcp[0], []int{7001, controlPort}) || len(s.ports[1]) != 2 {
		t.Errorf("ARENA_PORTS %v and TCP ports %v, want the build's own", s.ports, s.tcp)
	}
	s.mu.Unlock()
	starts := func() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.urls[0]) }
	if rep := s.allocate("n1", 23421); !rep.GetAccepted() {
		t.Fatal(rep)
	}
	ended := func(match, reason string) {
		t.Helper()
		for {
			m, err := s.events.NextMsg(15 * time.Second)
			if err != nil {
				t.Fatalf("%s: no %s: %v", match, reason, err)
			}
			var e natsapi.MatchEvent
			_ = proto.Unmarshal(m.Data, &e)
			if e.GetMatchId() != match || e.GetConfirmed() != nil {
				continue
			}
			if e.GetEnded().GetReason() != reason {
				t.Fatalf("%s: %v, want ended as %s", match, &e, reason)
			}
			return
		}
	}
	ready := func() {
		t.Helper()
		s.until("ready for the next match", func(a *natsapi.Announce) bool {
			g := a.GetUnits()[0].GetGame()
			return g.GetReady() && len(g.GetMatches()) == 0
		})
	}
	confirmed := func(match string) {
		t.Helper()
		s.until(match+" confirmed", func(a *natsapi.Announce) bool {
			ms := a.GetUnits()[0].GetGame().GetMatches()
			return len(ms) == 1 && ms[0].GetMatchId() == match && ms[0].GetConfirmed()
		})
	}
	again := func(why string, before int) { // started once more, and Ready in that process
		t.Helper()
		for end := time.Now().Add(15 * time.Second); starts() == before; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: the game was not started again", why)
			}
		}
		for { // what was announced before is of the last process
			if _, err := s.announces.NextMsg(time.Millisecond); err != nil {
				break
			}
		}
		ready()
		time.Sleep(300 * time.Millisecond) // a second start would come by now
		if n := starts(); n != before+1 {
			t.Errorf("%s: %d starts of the game, want one more than %d", why, n, before)
		}
	}
	for _, id := range []string{"m1", "m2"} { // the exit, twice: the second is not taken for the first
		if rep := s.allocate(id, 23411); !rep.GetAccepted() {
			t.Fatalf("%s: %v", id, rep)
		}
		confirmed(id)
		before := starts()
		s.exits[0] <- 0
		ended(id, "exited")
		again(id, before)
	}
	b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: "m3", Port: 23411, ContainerPort: 7001, MaxDurationS: 1, AllocatedAt: timestamppb.Now()}})
	if _, err := s.nc.Request("slot.s1.allocate", b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	before := starts()
	confirmed("m3")
	ended("m3", "max_duration")
	again("its longest match", before)
	// Asked for from outside: this game would read .arena/restart too, and be started twice for it.
	before = starts()
	s.control(&natsapi.Control{Command: &natsapi.Control_RestartUnit_{RestartUnit: &natsapi.Control_RestartUnit{Now: true}}})
	again("a restart", before)
	if rep := s.allocate("m4", 23411); !rep.GetAccepted() {
		t.Errorf("the next match: %v", rep)
	}
	if a := nextAnnounce(t, s.announces); held(a)[1] != "n1" {
		t.Errorf("the neighbour holds %v", held(a))
	}
}
