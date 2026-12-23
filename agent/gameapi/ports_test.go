package gameapi

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// grouped applies a slot config whose build gives each match k ports.
func (r *agentRig) grouped(k uint32) {
	r.t.Helper()
	if err := r.slot().Apply(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET, PortsPerMatch: k,
		GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_FILE}); err != nil { //nolint:gosec // uid and gid
		r.t.Fatal(err)
	}
}

// onPorts asks the slot to hold match id on the rig's ports of these numbers, named as a build would.
func (r *agentRig) onPorts(id string, at ...int) (agentapi.MatchContext, string) {
	m := &natsapi.Match{MatchId: id, MatchToken: "mt", MaxDurationS: 60, AllocatedAt: timestamppb.Now(),
		Players: []*natsapi.Player{{PlayerId: "p1", Seat: "seat"}}}
	for i, n := range at {
		p := uint32(r.ports[n]) //nolint:gosec // a port
		m.Ports = append(m.Ports, &natsapi.MatchPort{Name: []string{"game", "query", "voice"}[i], Port: p, ContainerPort: p,
			Protocol: []natsapi.GamePort_Protocol{natsapi.GamePort_PROTOCOL_BOTH, natsapi.GamePort_PROTOCOL_UDP, natsapi.GamePort_PROTOCOL_TCP}[i]})
	}
	m.Port, m.ContainerPort = m.GetPorts()[0].GetPort(), m.GetPorts()[0].GetContainerPort()
	return r.slot().Allocate(m)
}

// TestPortsPerMatch (arena plan P2.11 T23, D10): a match holds a whole group of the slot's ports, in the build's order,
// and is told each with its name; a group in part, or of two groups, is refused.
func TestPortsPerMatch(t *testing.T) {
	r := newAgentRig(t)
	ports := r.fivePorts()[:4]
	r.ports = ports
	s := r.start()
	if n := s.State().GetPortsPerMatch(); n != 0 {
		t.Errorf("before its config it announces %d ports per match", n)
	}
	r.grouped(2)
	r.say(`{"contract":"1.4","level":1,"matches":5}`)
	if g := s.State(); g.GetPortsPerMatch() != 2 || g.GetMaxMatches() != 2 || !slices.Equal(s.FreePorts(), ports) {
		t.Fatalf("idle: %v, free %v", g, s.FreePorts())
	}
	for name, at := range map[string][]int{"one port": {0}, "across groups": {1, 2}, "in another order": {1, 0}, "three": {0, 1, 2}, "not neighbours": {0, 3}} {
		if _, reason := r.onPorts("bad", at...); reason != BadRequest {
			t.Errorf("%s: %q, want bad_request", name, reason)
		}
	}
	if reason := r.on("old-allocator", 0); reason != BadRequest {
		t.Errorf("a match that names one port of two: %q", reason)
	}
	ctx, reason := r.onPorts("m1", 2, 3)
	if reason != "" {
		t.Fatal(reason)
	}
	want := []agentapi.MatchPort{{Name: "game", Port: ports[2], ContainerPort: ports[2], Protocol: agentapi.Both},
		{Name: "query", Port: ports[3], ContainerPort: ports[3], Protocol: agentapi.Udp}}
	if ctx.Contract != "1.4" || ctx.Port != ports[2] || ctx.Ports == nil || !slices.Equal(*ctx.Ports, want) {
		t.Errorf("the match context %+v", ctx)
	}
	var file agentapi.MatchContext
	if b, err := s.MatchJSON(); err != nil || json.Unmarshal(b, &file) != nil || file.Ports == nil || !slices.Equal(*file.Ports, want) {
		t.Errorf("match.json %+v %v", file.Ports, err)
	}
	if got := s.FreePorts(); !slices.Equal(got, ports[:2]) || !s.State().GetReady() {
		t.Errorf("holding one, it frees %v", got)
	}
	if _, reason := r.onPorts("m2", 2, 3); reason != PortBusy {
		t.Errorf("a held group: %q", reason)
	}
	if _, reason := r.onPorts("m2", 0, 1); reason != "" {
		t.Fatal(reason)
	}
	if s.State().GetReady() || len(s.FreePorts()) != 0 {
		t.Errorf("full: free %v", s.FreePorts())
	}

	r.crash() // the agent restarts: both matches keep their groups, from its state file alone
	s = r.start()
	if n := len(s.State().GetMatches()); n != 2 || len(s.FreePorts()) != 0 {
		t.Errorf("after a restart: %d matches, free %v", n, s.FreePorts())
	}
}

// TestOnePortPerMatch: a match that names one port, as every allocator before ports per match does, is taken as before,
// and its context lists that port with the build's protocol.
func TestOnePortPerMatch(t *testing.T) {
	r := newAgentRig(t)
	r.fivePorts()
	r.start()
	r.build(0)
	r.say(`{"contract":"1.0","level":1}`)
	if n := r.slot().State().GetPortsPerMatch(); n != 1 {
		t.Errorf("announces %d ports per match", n)
	}
	if reason := r.on("m1", 3); reason != "" {
		t.Fatal(reason)
	}
	var file agentapi.MatchContext
	b, err := r.slot().MatchJSON()
	if err != nil || json.Unmarshal(b, &file) != nil || file.Ports == nil || len(*file.Ports) != 1 {
		t.Fatalf("match.json %s %v", b, err)
	}
	if p := (*file.Ports)[0]; p.Name != "game" || p.Port != r.ports[3] || p.ContainerPort != r.ports[3] || p.Protocol != agentapi.Udp || file.Port != p.Port {
		t.Errorf("its port %+v", p)
	}
}
