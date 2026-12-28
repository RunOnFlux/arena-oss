package launcherapi

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

func example() Desired {
	return Desired{Generation: 7, Action: ActionRun, UID: 210001, GID: 210001, Version: strings.Repeat("ab", 32),
		Runtime: "go", Entry: "server", Args: []string{"-v"}, Env: []string{"MODE=duel"}, Ports: []int{7001, 7002},
		AgentURL: "http://fluxagent_g:7070", AppName: "g_1", GoMemLimit: "1536MiB", GoMaxProcs: 1,
		Settings: Settings{UserFirst: 210000, UserLast: 219999, StopGrace: 10 * time.Second, BackoffFirst: time.Second,
			BackoffMax: time.Minute, CrashLoopCount: 5, CrashLoopWindow: 5 * time.Minute,
			Limits: Limits{Processes: 256, OpenFiles: 4096}, KillEvery: 50 * time.Millisecond, LogLineBytes: 8192, LogQueueLines: 1000}}
}

// spec compiles one of launcher.yaml's component schemas.
func spec(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile("launcher.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("launcher.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("launcher.json#/components/schemas/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// TestSpecMatchesTypes (arena plan P2.8 T01): what the Go types put on the wire is what launcher.yaml describes, and
// the spec refuses what Validate refuses of its shape.
func TestSpecMatchesTypes(t *testing.T) {
	d := example()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := spec(t, "Desired").Validate(asJSON(t, d)); err != nil {
		t.Errorf("Desired: %v", err)
	}
	d.TCPPorts, d.ReportEvery = []int{7001, 7071}, Duration(5*time.Second)
	if err := spec(t, "Desired").Validate(asJSON(t, d)); err != nil {
		t.Errorf("Desired beside a neighbour: %v", err)
	}
	stop := Desired{Generation: 8, Action: ActionStop, Settings: d.Settings}
	if err := spec(t, "Desired").Validate(asJSON(t, stop)); err != nil {
		t.Errorf("a stop: %v", err)
	}
	a := Actual{Generation: 7, State: StateFailed, Version: d.Version, Restarts: 4, Reason: ReasonCrashLoop,
		LastExit: &Exit{Code: -1, Signal: "SIGKILL", OOM: true, At: time.Now()}, Landlock: 4, DroppedLines: 3,
		CPUSeconds: 1.5, MemoryBytes: 1 << 20, TCPConfined: true, SentBytes: 5, ReceivedBytes: 6}
	if err := spec(t, "Actual").Validate(asJSON(t, a)); err != nil {
		t.Errorf("Actual: %v", err)
	}
	lb := LogBatch{Lines: []LogLine{{Source: SourceStdout, At: time.Now(), Text: "hello"}, {Source: SourceLauncher, At: time.Now(), Text: "started"}}}
	if err := spec(t, "LogBatch").Validate(asJSON(t, lb)); err != nil {
		t.Errorf("LogBatch: %v", err)
	}
	bad := example()
	bad.Version, bad.Settings.StopGrace = "nope", 0
	if err := spec(t, "Desired").Validate(asJSON(t, bad)); err == nil {
		t.Error("the spec took a version that is no SHA-256 and a zero grace")
	}
	// Settings travel as Go durations and come back the same.
	var back Desired
	if err := json.Unmarshal(must(json.Marshal(d)), &back); err != nil || back.Settings != d.Settings || back.ReportEvery != d.ReportEvery {
		t.Errorf("round trip: %+v, %v", back.Settings, err)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// backend is a stand-in for the agent.
type backend struct {
	mu      sync.Mutex
	desired *Desired
	changed chan struct{}
	actual  []Actual
	lines   []LogLine
}

func newBackend() *backend { return &backend{changed: make(chan struct{})} }

func (b *backend) set(d Desired) {
	b.mu.Lock()
	b.desired = &d
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

func (b *backend) Desired(ctx context.Context, after uint64) (Desired, bool) {
	for {
		b.mu.Lock()
		d, ch := b.desired, b.changed
		b.mu.Unlock()
		if d != nil && d.Generation != after {
			return *d, true
		}
		select {
		case <-ctx.Done():
			return Desired{}, false
		case <-ch:
		}
	}
}

func (b *backend) Actual(a Actual) {
	b.mu.Lock()
	b.actual = append(b.actual, a)
	b.mu.Unlock()
}

func (b *backend) Logs(lines []LogLine) {
	b.mu.Lock()
	b.lines = append(b.lines, lines...)
	b.mu.Unlock()
}

// TestLauncherAPI (arena plan P2.8 T04, TM13, N11): the agent's side refuses every path without the deployment's key,
// with a wrong one, and when it has none; with it, the desired state is long-polled by generation, reports and lines
// arrive, and a batch over its cap is refused.
func TestLauncherAPI(t *testing.T) {
	key := bytes.Repeat([]byte{7}, KeyBytes)
	b := newBackend()
	var mu sync.Mutex
	current := key
	srv := httptest.NewServer(Handler(func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return current
	}, b, 200*time.Millisecond))
	defer srv.Close()
	good := &Client{URL: srv.URL, Key: hex.EncodeToString(key), AppName: "g_1"}
	ctx := context.Background()

	t.Run("no-key", func(t *testing.T) {
		for _, c := range []*Client{{URL: srv.URL}, {URL: srv.URL, Key: hex.EncodeToString(bytes.Repeat([]byte{8}, KeyBytes))},
			{URL: srv.URL, Key: "not hex"}} {
			if err := c.Report(ctx, Actual{State: StateIdle}); !errors.Is(err, ErrUnauthorized) {
				t.Errorf("report with key %q: %v", c.Key, err)
			}
			if err := c.Logs(ctx, []LogLine{{Source: SourceStdout, Text: "x"}}); !errors.Is(err, ErrUnauthorized) {
				t.Errorf("logs with key %q: %v", c.Key, err)
			}
			dctx, cancel := context.WithTimeout(ctx, time.Second)
			_, err := c.Desired(dctx, 0)
			cancel()
			if !errors.Is(err, ErrUnauthorized) {
				t.Errorf("desired with key %q: %v", c.Key, err)
			}
		}
		// A slot without a key refuses even the right one.
		mu.Lock()
		current = nil
		mu.Unlock()
		if err := good.Report(ctx, Actual{State: StateIdle}); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("an agent without a key took a report: %v", err)
		}
		mu.Lock()
		current = key
		mu.Unlock()
		b.mu.Lock()
		n := len(b.actual) + len(b.lines)
		b.mu.Unlock()
		if n != 0 {
			t.Errorf("%d refused calls reached the agent", n)
		}
	})
	t.Run("desired", func(t *testing.T) {
		got := make(chan Desired, 1)
		go func() {
			d, err := good.Desired(ctx, 0)
			if err != nil {
				t.Error(err)
			}
			got <- d
		}()
		time.Sleep(500 * time.Millisecond) // past two holds: the client asked again after each 204
		d := example()
		d.AgentURL, d.AppName = "", ""
		b.set(d)
		select {
		case g := <-got:
			if g.Generation != 7 || g.AgentURL != srv.URL || g.AppName != "g_1" || g.Settings != d.Settings {
				t.Errorf("%+v", g)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no desired state")
		}
		cctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
		defer cancel()
		if _, err := good.Desired(cctx, 7); err == nil {
			t.Error("the same generation was answered again")
		}
	})
	t.Run("report-and-logs", func(t *testing.T) {
		if err := good.Report(ctx, Actual{Generation: 7, State: StateRunning, PID: 42}); err != nil {
			t.Fatal(err)
		}
		lines := make([]LogLine, 2500)
		for i := range lines {
			lines[i] = LogLine{Source: SourceStdout, At: time.Now(), Text: "line"}
		}
		if err := good.Logs(ctx, lines); err != nil {
			t.Fatal(err)
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if len(b.actual) != 1 || b.actual[0].PID != 42 || len(b.lines) != 2500 {
			t.Errorf("%d reports, %d lines", len(b.actual), len(b.lines))
		}
	})
	t.Run("too-large", func(t *testing.T) {
		body := must(json.Marshal(LogBatch{Lines: make([]LogLine, MaxBatchLines+1)}))
		req, _ := http.NewRequest(http.MethodPost, srv.URL+Prefix+"/logs", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+hex.EncodeToString(key))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("%d", resp.StatusCode)
		}
	})
}
