package agent

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// TestWarmServer (arena plan P2.8 quick start T5b): fleet takes a server from one game and makes it a warm one. While the
// launcher cleans, the old secret stays and the new one is not written; then the old files are gone and the new ones there,
// also when fleet's secrets kept their version.
func TestWarmServer(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	key := make([]byte, launcherapi.KeyBytes)
	uid := uint32(os.Getuid()) //nolint:gosec // a uid
	var mu sync.Mutex
	tenancy, secret := "pol_game", byte(1)
	reply := func(subject string, f func() proto.Message) {
		t.Helper()
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) {
			mu.Lock()
			defer mu.Unlock()
			b, _ := proto.Marshal(f())
			_ = m.Respond(b)
		}); err != nil {
			t.Fatal(err)
		}
	}
	reply("slot.s1.config", func() proto.Message {
		return &natsapi.SlotConfig{Version: "c-" + tenancy, Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "v1",
			Code: &natsapi.SlotCode{Tenancy: tenancy, Retry: durationpb.New(time.Second), Launcher: &natsapi.LauncherSettings{UserFirst: uid, UserLast: uid}}}
	})
	reply("slot.s1.secrets", func() proto.Message {
		s := make([]byte, 32)
		s[0] = secret
		return &natsapi.SlotSecrets{Version: "v1", SlotSecret: s, CertPem: "CERT", KeyPem: "KEY", LauncherKey: key}
	})
	_ = nc.Flush()
	cfg := testConfig(t, url)
	a := run(t, cfg)
	file := filepath.Join(cfg.GameDir, ".arena", "secret")
	holds := func(b byte) bool {
		got, err := os.ReadFile(file)
		return err == nil && len(got) == 64 && string(got[:2]) == hex.EncodeToString([]byte{b})
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %v", what, a.units[0].code.State())
			}
		}
	}
	until("no first secret", func() bool { return holds(1) && a.units[0].code.State().GetTenancy() == "pol_game" })
	leftover := filepath.Join(cfg.GameDir, ".arena", "match.json")
	if err := os.WriteFile(leftover, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	tenancy, secret = "pol_warm", 2
	mu.Unlock()
	a.configureAgain()
	until("not cleaning", func() bool { return a.units[0].code.State().GetState() == natsapi.CodeState_STATE_CLEANING })
	time.Sleep(200 * time.Millisecond)
	if !holds(1) {
		t.Fatal("the old game's secret changed before it was gone")
	}
	api := httptest.NewServer(http.HandlerFunc(a.units[0].code.Handler().ServeHTTP))
	defer api.Close()
	c := &launcherapi.Client{URL: api.URL, Key: hex.EncodeToString(key)}
	d, err := c.Desired(context.Background(), 0)
	if err != nil || d.Action != launcherapi.ActionClean {
		t.Fatalf("the launcher is told %+v %v", d, err)
	}
	if err := c.Report(context.Background(), launcherapi.Actual{Generation: d.Generation, State: launcherapi.StateClean}); err != nil {
		t.Fatal(err)
	}
	until("not a warm server", func() bool {
		s := a.units[0].code.State()
		return holds(2) && s.GetState() == natsapi.CodeState_STATE_EMPTY && s.GetTenancy() == "pol_warm"
	})
	if _, err := os.Stat(leftover); err == nil {
		t.Error("the old game's match.json is left")
	}
}
