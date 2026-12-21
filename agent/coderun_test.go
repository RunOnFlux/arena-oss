package agent

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// TestCodeRetry (arena plan P2.8 T10): a code version whose links give no bytes is tried again after the slot's
// retry, not at once: the code side's state changes are announced without waking it.
func TestCodeRetry(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	var links, gets atomic.Int64
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gets.Add(1)
		w.WriteHeader(http.StatusForbidden) // a link bound to another node
	}))
	defer refused.Close()
	uid := uint32(os.Getuid()) //nolint:gosec // a uid
	respond := func(subject string, b func() []byte) {
		t.Helper()
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) {
			if strings.HasSuffix(subject, ".code") {
				links.Add(1)
			}
			_ = m.Respond(b())
		}); err != nil {
			t.Fatal(err)
		}
	}
	respond("slot.s1.config", func() []byte {
		b, _ := proto.Marshal(&natsapi.SlotConfig{Version: "c1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, SecretsVersion: "v1",
			Code: &natsapi.SlotCode{BuildId: "bld_1", CodeVersionId: "cv_1", Sha256: strings.Repeat("ab", 32), Bytes: 1000,
				Runtime: "go", RuntimeApi: 1, MaxFiles: 10, MaxUnpackedBytes: 1 << 20, CacheBytes: 1 << 20, Retry: durationpb.New(time.Second),
				Launcher: &natsapi.LauncherSettings{UserFirst: uid, UserLast: uid}}})
		return b
	})
	respond("slot.s1.secrets", func() []byte {
		b, _ := proto.Marshal(&natsapi.SlotSecrets{Version: "v1", SlotSecret: make([]byte, 32), CertPem: "CERT", KeyPem: "KEY",
			LauncherKey: make([]byte, 32)})
		return b
	})
	respond("slot.s1.code", func() []byte {
		b, _ := proto.Marshal(&natsapi.CodeLink{Url: refused.URL + "/blob/t"})
		return b
	})
	_ = nc.Flush()
	run(t, testConfig(t, url))
	for deadline := time.Now().Add(10 * time.Second); gets.Load() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent never fetched")
		}
	}
	time.Sleep(2500 * time.Millisecond)
	// Three links with no byte, then the slot's retry (1 s): about three tries in 2.5 s, not hundreds.
	if n := gets.Load(); n > 15 {
		t.Errorf("%d downloads and %d links in 2.5 s with a retry of 1 s", n, links.Load())
	}
}
