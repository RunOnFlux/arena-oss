//go:build linux

package hostile_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	slotagent "github.com/runonflux/arena-oss/agent"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/launcher"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
	"github.com/runonflux/arena-oss/launcher/internal/rootrun"
)

// The neighbours' containers are of the tests' image: roleEnv makes one a game's container, whose first process is the
// launcher; the agent's runs TestNeighbourAgent.
const (
	roleEnv      = "ARENA_ROOTRUN_ROLE"
	roleLauncher = "launcher"
	resultPrefix = "NEIGHBOUR RESULT "
)

// neighbourLauncher is a game container's first process, as launcher/cmd/launcher.
func neighbourLauncher() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	_ = launcher.New(&launcherapi.Client{URL: os.Getenv("AGENT_URL"), Key: os.Getenv(launcherapi.KeyEnv), AppName: "g_1"}, "/data").Run(ctx)
	return 0
}

// key is container i's launcher key.
func neighbourKey(i int) []byte { return bytes.Repeat([]byte{byte(0x51 + i)}, launcherapi.KeyBytes) }

// testNeighbour makes a server as a node has it, two game containers and the agent on one network, each game with a volume
// that the agent has too, and lets one game try to reach the other.
func testNeighbour(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("Docker is not reachable: %v", err)
	}
	image := rootrun.Image(t, pkg)
	network := rootrun.Name()
	rootrun.Docker(t, "network", "create", "--internal", network)
	t.Cleanup(func() { rootrun.Remove(t, "network", "rm", network) })
	run := []string{"run", "--rm", "--network", network, "--network-alias", "fluxagent", "--memory", "512m", "--name", rootrun.Name(), "-e", "ARENA_ROOTRUN_INSIDE=1"}
	for i, host := range []string{"fluxgame", "fluxgame2"} {
		volume, name := rootrun.Name(), rootrun.Name()
		rootrun.Docker(t, "volume", "create", volume)
		t.Cleanup(func() { rootrun.Remove(t, "volume", "rm", "-f", volume) })
		rootrun.Docker(t, "run", "-d", "--name", name, "--network", network, "--network-alias", host, "--memory", "256m", "-v", volume+":/data",
			"-e", roleEnv+"="+roleLauncher, "-e", launcherapi.KeyEnv+"="+hex.EncodeToString(neighbourKey(i)),
			"-e", fmt.Sprintf("AGENT_URL=http://fluxagent:%d", 7070+i), image, "/test")
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("%s: %s", host, rootrun.Docker(t, "logs", "--tail", "40", name))
			}
			rootrun.Remove(t, "rm", "-f", name)
		})
		run = append(run, "-v", volume+":"+[]string{"/game", "/game2"}[i])
	}
	out := rootrun.Docker(t, append(run, image, "/test", "-test.run", "^TestNeighbourAgent$", "-test.v", "-test.timeout", "3m")...)
	_, line, ok := strings.Cut(out, resultPrefix)
	line, _, _ = strings.Cut(line, "\n")
	got := map[string]string{}
	if !ok || json.Unmarshal([]byte(line), &got) != nil {
		t.Fatalf("no result:\n%s", out)
	}
	t.Logf("attempts and answers: %v", got)
	for name, keys := range map[string][]string{
		"api":    {"api-with-its-path", "api-without-path", "api-with-my-path", "my-api-with-its-path", "its-launcher", "my-launcher"},
		"volume": {"volumes"}, "secret": {"files"}, "signal": {"signal"}} {
		t.Run(name, func(t *testing.T) {
			for _, k := range keys {
				if v := got[k]; v == "" || strings.HasPrefix(v, "reached") {
					t.Errorf("%s: %q", k, v)
				}
			}
		})
	}
	if got["own-api"] != "204" && got["own-api"] != "200" {
		t.Errorf("the game's own API answered %q: the refusals above prove nothing", got["own-api"])
	}
}

// TestNeighbourAgent is the agent's container of testNeighbour, with the platform's side of the agent beside it: the first
// container works for one game, then the second for a hostile one that was told all that a neighbour could find out.
func TestNeighbourAgent(t *testing.T) {
	if !rootrun.Inside() {
		t.Skip("testNeighbour runs it in a container")
	}
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true, AlwaysEnableNonce: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("no NATS server")
	}
	defer srv.Shutdown()
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	prog, err := os.ReadFile(rootrun.Hostile)
	if err != nil {
		t.Fatal(err)
	}
	blobs := map[string][]byte{}
	code := func(tenancy string, args ...string) *natsapi.SlotCode {
		var buf bytes.Buffer
		if _, err := bundle.Write(&buf, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: 1, Entry: "server", Args: args,
			Tool: bundle.Tool{Name: "test", Version: "1"}}, fstest.MapFS{"server": {Data: prog, Mode: 0o755}}); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		sha := hex.EncodeToString(sum[:])
		blobs[sha] = buf.Bytes()
		d := durationpb.New
		return &natsapi.SlotCode{Tenancy: tenancy, Sha256: sha, Bytes: uint64(buf.Len()), Runtime: bundle.RuntimeGo, RuntimeApi: 1, //nolint:gosec // a size
			MaxFiles: 10, MaxUnpackedBytes: 64 << 20, CacheBytes: 256 << 20, Retry: d(time.Second), LauncherLost: d(time.Minute),
			Launcher: &natsapi.LauncherSettings{UserFirst: 230000, UserLast: 239999, StopGrace: d(time.Second), BackoffFirst: d(time.Second),
				BackoffMax: d(time.Second), CrashLoopCount: 5, CrashLoopWindow: d(time.Minute), Processes: 256, OpenFiles: 1024,
				KillEvery: d(10 * time.Millisecond), LogLineBytes: 1 << 16, LogQueueLines: 1000}}
	}
	secret := func(i int) *natsapi.UnitSecrets {
		return &natsapi.UnitSecrets{Version: fmt.Sprintf("s%d", i), SlotSecret: bytes.Repeat([]byte{byte(0xa1 + i)}, 32), LauncherKey: neighbourKey(i),
			CertPem: fmt.Sprintf("CERT %d", i), KeyPem: fmt.Sprintf("KEY %d", i), CertSha256: fmt.Sprintf("hash %d", i)}
	}
	own := []*natsapi.UnitSecrets{secret(0), secret(1)}
	o := own[0]
	secrets := &natsapi.SlotSecrets{Version: o.GetVersion(), SlotSecret: o.GetSlotSecret(), LauncherKey: o.GetLauncherKey(), CertPem: o.GetCertPem(),
		KeyPem: o.GetKeyPem(), CertSha256: o.GetCertSha256(), MoreUnits: own[1:]}
	unit := func(i int, c *natsapi.SlotCode) *natsapi.UnitConfig {
		return &natsapi.UnitConfig{Recycle: natsapi.SlotConfig_RECYCLE_RESET, Code: c, SecretsVersion: own[i].GetVersion()}
	}
	var config atomic.Pointer[natsapi.SlotConfig]
	configured := func(v string, a, b *natsapi.UnitConfig) {
		config.Store(&natsapi.SlotConfig{Version: v, Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "s0", Code: a.GetCode(), Units: []*natsapi.UnitConfig{a, b}})
	}
	victim := unit(0, code("victim", "neighbour"))
	configured("v1", victim, unit(1, code("hostile", "neighbour")))
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(blobs[r.URL.Path[1:]]) }))
	defer store.Close()
	respond := func(subject string, reply func(*nats.Msg) proto.Message) {
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) { b, _ := proto.Marshal(reply(m)); _ = m.Respond(b) }); err != nil {
			t.Fatal(err)
		}
	}
	respond("slot.s1.config", func(*nats.Msg) proto.Message { return config.Load() })
	respond("slot.s1.secrets", func(*nats.Msg) proto.Message { return secrets })
	respond("slot.s1.code", func(m *nats.Msg) proto.Message {
		var r natsapi.CodeLinkRequest
		_ = proto.Unmarshal(m.Data, &r)
		return &natsapi.CodeLink{Url: store.URL + "/" + r.GetSha256()}
	})
	if _, err := nc.Subscribe("slot.s1.jwks", func(m *nats.Msg) { _ = m.Respond([]byte(`{"keys":[]}`)) }); err != nil {
		t.Fatal(err)
	}
	logs, _ := nc.SubscribeSync("slot.s1.logs")
	announces, _ := nc.SubscribeSync("slot.s1.announce")
	a, err := slotagent.New(slotagent.Config{SlotID: "s1", BootstrapToken: "t", NATSURLs: []string{srv.ClientURL()}, NodeIP: "203.0.113.10",
		GamePorts: []int{7001}, PublicPorts: []int{23411}, StateDir: "/state", Version: "test", AnnounceEvery: 200 * time.Millisecond,
		RetryWait: 200 * time.Millisecond, GameDir: "/game", GameHost: "fluxgame", BeaconAddr: "off",
		More: []slotagent.UnitConfig{{GameDir: "/game2", GameHost: "fluxgame2", PublicPorts: []int{23421}}}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	defer func() { cancel(); <-done }()

	// says waits for a game's line that has key.
	says := func(tenancy, key string) map[string]string {
		t.Helper()
		for end := time.Now().Add(90 * time.Second); time.Now().Before(end); {
			m, err := logs.NextMsg(time.Second)
			if err != nil {
				continue
			}
			var b natsapi.LogBatch
			if proto.Unmarshal(m.Data, &b) != nil || b.GetTenancy() != tenancy {
				continue
			}
			for _, l := range b.GetLines() {
				got := map[string]string{}
				if l.GetSource() == launcherapi.SourceStdout && json.Unmarshal([]byte(l.GetText()), &got) == nil && got[key] != "" {
					return got
				}
			}
		}
		t.Fatalf("%s's game never said its %s", tenancy, key)
		return nil
	}
	target := map[string]any{"agentUrl": says("victim", "agentUrl")["agentUrl"], "hashes": hashes(t, "/game/.arena/secret", "/game/.arena/tls/key.pem", "/game/.arena/tls/cert.pem")}
	arg, _ := json.Marshal(target)
	configured("v2", victim, unit(1, code("hostile", "neighbour", string(arg))))
	changed, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_ConfigChanged_{ConfigChanged: &natsapi.Control_ConfigChanged{}}})
	if _, err := nc.Request("slot.s1.control", changed, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	got := says("hostile", "own-api")

	// The victim plays on, and the attempts were counted where they came from.
	var last natsapi.Announce
	for end := time.Now().Add(10 * time.Second); ; {
		m, err := announces.NextMsg(time.Second)
		if err == nil && proto.Unmarshal(m.Data, &last) == nil && last.GetUnits()[1].GetNeighbourCalls() > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("no refused call was counted: %s", prototext.Format(&last))
		}
	}
	us := last.GetUnits()
	if c := us[0].GetCode(); c.GetState() != natsapi.CodeState_STATE_RUNNING || c.GetRestarts() != 0 || us[0].GetNeighbourCalls() != 0 {
		t.Errorf("the victim after the attempts: %s", prototext.Format(us[0]))
	}
	if x, y := owner(t, "/game/home"), owner(t, "/game2/home"); x == y {
		t.Errorf("both games run as user %d", x)
	}
	b, _ := json.Marshal(got)
	fmt.Println(resultPrefix + string(b)) //nolint:forbidigo // testNeighbour reads it
}

func hashes(t *testing.T, paths ...string) (out []string) {
	t.Helper()
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256(b)
		out = append(out, hex.EncodeToString(h[:]))
	}
	return out
}

func owner(t *testing.T, p string) uint32 {
	t.Helper()
	fi, err := os.Stat(filepath.Clean(p))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Uid
}
