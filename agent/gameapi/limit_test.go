package gameapi

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// fivePorts gives the rig's slots five match ports; nothing listens on them.
func (r *agentRig) fivePorts() []int {
	r.ports = nil
	for range 5 {
		r.ports = append(r.ports, testkit.FreePort(r.t))
	}
	return r.ports
}

// build applies a slot config whose build runs n matches per server.
func (r *agentRig) build(n uint32) {
	r.t.Helper()
	if err := r.slot().Apply(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, MatchesPerServer: n,
		GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_FILE}); err != nil { //nolint:gosec // uid and gid
		r.t.Fatal(err)
	}
}

// say sends hello as the raw JSON body, as a game built on any version of the contract does, then ready.
func (r *agentRig) say(body string) {
	r.t.Helper()
	res, err := http.Post(r.url+"/v1/hello", "application/json", bytes.NewBufferString(body)) //nolint:noctx // a test
	if err != nil {
		r.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		r.t.Fatalf("hello %s: %d %s", body, res.StatusCode, b)
	}
	r.fakeGame().ready("")
}

// on asks the slot to hold match id on its port number i, and answers why it does not.
func (r *agentRig) on(id string, i int) string {
	p := uint32(r.ports[i]) //nolint:gosec // a port
	_, reason := r.slot().Allocate(&natsapi.Match{MatchId: id, MatchToken: "mt", Port: p, ContainerPort: p, MaxDurationS: 60,
		AllocatedAt: timestamppb.Now(), Players: []*natsapi.Player{{PlayerId: "p1", Seat: "seat"}}})
	return reason
}

// TestSlotHoldsAtMost (arena plan P2.11 T04, D3, D4): a slot holds the lowest of its ports, its build's matches per
// server and hello's matches, and one at level 0; the next is refused as full. While it can take one it announces
// every free port, so an idle slot announces them all; full, it announces none.
func TestSlotHoldsAtMost(t *testing.T) {
	for name, c := range map[string]struct {
		build uint32
		hello string
		want  int
	}{
		"the build":             {3, `{"contract":"1.3","level":1}`, 3},
		"hello":                 {5, `{"contract":"1.3","level":1,"matches":2}`, 2},
		"the build under hello": {1, `{"contract":"1.3","level":1,"matches":5}`, 1},
		"a 1.2 hello":           {4, `{"contract":"1.2","level":1,"sdk":"go/0.7.0"}`, 4},
		"a later hello":         {5, `{"contract":"1.9","level":1,"matches":2,"later":{"x":1}}`, 2},
		"over the ports":        {0, `{"contract":"1.3","level":1,"matches":9}`, 5},
		"a fleet before it":     {0, `{"contract":"1.3","level":1}`, 5},
		"nonsense in hello":     {2, `{"contract":"1.3","level":1,"matches":0}`, 2},
	} {
		t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
			r := newAgentRig(t)
			ports := r.fivePorts()
			r.start()
			r.build(c.build)
			r.say(c.hello)
			if got := r.slot().FreePorts(); !slices.Equal(got, ports) {
				t.Fatalf("idle, it announces %v of %v", got, ports)
			}
			if n := r.slot().State().GetMaxMatches(); int(n) != c.want {
				t.Errorf("announces at most %d matches, want %d", n, c.want)
			}
			ids := []string{"m0", "m1", "m2", "m3", "m4"}
			for i := range c.want {
				if g := r.slot().State(); !g.GetReady() || len(r.slot().FreePorts()) != 5-i {
					t.Fatalf("holding %d: ready %v, free %v", i, g.GetReady(), r.slot().FreePorts())
				}
				if reason := r.on(ids[i], i); reason != "" {
					t.Fatalf("match %d of %d refused: %s", i+1, c.want, reason)
				}
			}
			if g := r.slot().State(); g.GetReady() || len(r.slot().FreePorts()) != 0 {
				t.Errorf("full: ready %v, free %v", g.GetReady(), r.slot().FreePorts())
			}
			if c.want < 5 {
				if reason := r.on("one-more", 4); reason != Full {
					t.Errorf("one more: %q, want full", reason)
				}
			}
			if reason := r.on("same-port", 0); reason != PortBusy {
				t.Errorf("a busy port: %q, want port_busy as before", reason)
			}
			r.fakeGame().ended("m0")
			if got := r.slot().FreePorts(); len(got) != 6-c.want || !r.slot().State().GetReady() {
				t.Errorf("after one ended: free %v, ready %v", got, r.slot().State().GetReady())
			}
		})
	}

	t.Run("after-a-restart", func(t *testing.T) {
		r := newAgentRig(t)
		r.fivePorts()
		r.start()
		r.build(4)
		r.say(`{"contract":"1.3","level":1,"matches":2}`)
		for i, id := range []string{"m0", "m1"} {
			if reason := r.on(id, i); reason != "" {
				t.Fatal(reason)
			}
		}
		r.crash()
		s := r.start()
		// Before fleet's config and the game's next heartbeat: from the state file alone.
		if n := s.State().GetMaxMatches(); n != 2 || len(s.FreePorts()) != 0 || len(s.State().GetMatches()) != 2 {
			t.Errorf("after the restart: at most %d, free %v, %d matches", n, s.FreePorts(), len(s.State().GetMatches()))
		}
		r.build(4)
		if reason := r.on("one-more", 3); reason != Full {
			t.Errorf("one more after the restart: %q", reason)
		}
		// A new game process says its own number, or none.
		r.say(`{"contract":"1.2","level":1}`)
		if n := s.State().GetMaxMatches(); n != 4 || len(s.FreePorts()) != 5 {
			t.Errorf("a new process that says nothing: at most %d, free %v", n, s.FreePorts())
		}
	})

	t.Run("level-0", func(t *testing.T) {
		r := newAgentRig(t)
		ports := r.fivePorts()
		s := r.start()
		r.build(5)
		if err := os.WriteFile(r.dir+"/.arena/ready", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r.until("ready at level 0", func(g *natsapi.Game) bool { return g.GetReady() })
		if got := s.FreePorts(); !slices.Equal(got, ports) || s.State().GetMaxMatches() != 1 {
			t.Errorf("idle: free %v, at most %d", got, s.State().GetMaxMatches())
		}
		if reason := r.on("m0", 0); reason != "" {
			t.Fatal(reason)
		}
		if got := s.FreePorts(); len(got) != 0 {
			t.Errorf("with its match it announces %v", got)
		}
		if reason := r.on("m1", 1); reason != NotReady {
			t.Errorf("a second match: %q, want not_ready as before", reason)
		}
	})

}
