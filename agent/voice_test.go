package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// mapped is a node's port mapping: what comes to its address goes to a container's, whose answers come back from it.
func mapped(t *testing.T, to net.Addr) *net.UDPConn {
	t.Helper()
	out, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	in := map[string]*net.UDPConn{}
	go func() {
		b := make([]byte, 1500)
		for {
			n, from, err := out.ReadFromUDP(b)
			if err != nil {
				return
			}
			c := in[from.String()]
			if c == nil {
				if c, err = net.DialUDP("udp4", nil, to.(*net.UDPAddr)); err != nil {
					return
				}
				in[from.String()] = c
				t.Cleanup(func() { _ = c.Close() })
				go func() {
					b := make([]byte, 1500)
					for {
						n, err := c.Read(b)
						if err != nil {
							return
						}
						_, _ = out.WriteToUDP(b[:n], from)
					}
				}()
			}
			_, _ = c.Write(b[:n])
		}
	}()
	return out
}

// talker is a player's browser, with the text alone.
type talker struct {
	pc         *webrtc.PeerConnection
	chat       *webrtc.DataChannel
	offer      string
	open, gone chan struct{}
	read       chan string
}

func newTalker(t *testing.T) *talker {
	t.Helper()
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(n string) bool { return n == "lo" })
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	k := &talker{pc: pc, open: make(chan struct{}), gone: make(chan struct{}), read: make(chan string, 20)}
	if k.chat, err = pc.CreateDataChannel("chat", nil); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	k.chat.OnOpen(func() { close(k.open) })
	k.chat.OnClose(func() { once.Do(func() { close(k.gone) }) })
	k.chat.OnMessage(func(m webrtc.DataChannelMessage) { k.read <- string(m.Data) })
	o, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	ready := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-ready
	k.offer = pc.LocalDescription().SDP
	return k
}

func await[T any](t *testing.T, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: not in 10 s", what)
	}
	return v
}

// TestComms (arena plan P2.4 voice T02, T03): the agent connects a match's players to its voice and text through the node's
// port mapping, each to their own team; refuses a stranger, another match's token, a match without either and one it does
// not hold; changes whom they reach; cuts off who leaves, who is removed and whose pass runs out; and closes it with the match.
func TestComms(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, _ := jointoken.PublicJWK(&key.PublicKey, "k1")
	set, _ := json.Marshal(map[string]any{"keys": []any{jwk}})
	free, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	beaconAt := free.LocalAddr()
	_ = free.Close()
	node := mapped(t, beaconAt)
	conf, _ := proto.Marshal(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET,
		BeaconPort: uint32(node.LocalAddr().(*net.UDPAddr).Port),       //nolint:gosec // a port
		GameUid:    uint32(os.Getuid()), GameGid: uint32(os.Getgid())}) //nolint:gosec // uid and gid
	for subject, reply := range map[string][]byte{"slot.s1.jwks": set, "slot.s1.config": conf} {
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) { _ = m.Respond(reply) }); err != nil {
			t.Fatal(err)
		}
	}
	announces, _ := nc.SubscribeSync("slot.s1.announce")
	_ = nc.Flush()
	cfg := testConfig(t, url)
	cfg.NodeIP, cfg.BeaconAddr = "127.0.0.1", beaconAt.String()
	if cfg.APIListener, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	cfg.Game.HeartbeatEvery, cfg.Game.Watchdog = 100*time.Millisecond, 2*time.Second
	cfg.GamePorts[0] = testkit.FreePort(t) // 7001 may be another package's, whose tests run beside these
	a := run(t, cfg)
	game, err := mockgame.New(mockgame.Config{Level: 1, Ports: []int{cfg.GamePorts[0]}, Host: "127.0.0.1", DataDir: cfg.GameDir,
		AgentURL: "http://" + cfg.APIListener.Addr().String(), MatchDuration: time.Minute, AllocationWait: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Misbehave: mockgame.Misbehaviour{IgnoreKicks: true}}) // the agent ends a kicked player's voice, not the game's players/left
	if err != nil {
		t.Fatal(err)
	}
	ctx, stopGame := context.WithCancel(t.Context())
	defer stopGame()
	go play(ctx, t, game)
	for late := time.Now().Add(20 * time.Second); !nextAnnounce(t, announces).GetGame().GetReady(); {
		if time.Now().After(late) {
			t.Fatal("the game is not ready")
		}
	}

	seat := func(player, match string) string {
		s, _ := jointoken.Sign(key, "k1", jointoken.Claims{Issuer: jointoken.Issuer, Slot: "s1", Player: player, Match: match, Expires: time.Now().Add(time.Hour).Unix()})
		return s
	}
	var players []*natsapi.Player
	for i, id := range []string{"red1", "red2", "blue1"} {
		players = append(players, &natsapi.Player{PlayerId: id, Seat: seat(id, "m1"), Team: proto.Int32(int32(i / 2))}) //nolint:gosec // 0 or 1
	}
	b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: "m1", Port: 23411, ContainerPort: uint32(cfg.GamePorts[0]), MaxDurationS: 60,
		AllocatedAt: timestamppb.Now(), Players: players}})
	if m, err := nc.Request("slot.s1.allocate", b, 5*time.Second); err != nil || !strings.Contains(string(m.Data), "\x08\x01") {
		t.Fatalf("m1 not taken: %v", err)
	}

	ask := func(req *natsapi.CommsRequest) *natsapi.CommsReply {
		t.Helper()
		b, _ := proto.Marshal(req)
		m, err := nc.Request("slot.s1.comms", b, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var rep natsapi.CommsReply
		if err := proto.Unmarshal(m.Data, &rep); err != nil {
			t.Fatal(err)
		}
		return &rep
	}
	team := &natsapi.CommsModes{Voice: natsapi.CommsModes_MODE_TEAM, Text: natsapi.CommsModes_MODE_TEAM}
	off := &natsapi.CommsModes{Voice: natsapi.CommsModes_MODE_OFF}
	joinReq := func(match, player, token, offer string, pass time.Duration, modes *natsapi.CommsModes) *natsapi.CommsRequest {
		return &natsapi.CommsRequest{MatchId: match, Action: &natsapi.CommsRequest_Join_{Join: &natsapi.CommsRequest_Join{PlayerId: player, Seat: token,
			Offer: offer, Until: timestamppb.New(time.Now().Add(pass)), Modes: modes,
			Limits: &natsapi.CommsLimits{Players: 4, Voices: 2, Quiet: durationpb.New(time.Second), TextBytes: 100, TextQueueBytes: 1 << 16, Words: []string{"darn"}}}}}
	}
	k := newTalker(t)
	// In this order: an offer that is no good opens the room, with its modes.
	for _, c := range []struct {
		want string
		req  *natsapi.CommsRequest
	}{
		{"no_match", joinReq("m9", "red1", seat("red1", "m9"), k.offer, time.Minute, team)},
		{"not_seated", joinReq("m1", "red1", seat("red1", "m9"), k.offer, time.Minute, team)},
		{"off", joinReq("m1", "red1", seat("red1", "m1"), k.offer, time.Minute, off)},
		{"bad_offer", joinReq("m1", "red1", seat("red1", "m1"), "v=0", time.Minute, team)},
		{"bad_request", joinReq("m1", "red1", seat("red1", "m1"), k.offer, -time.Minute, team)},
	} {
		if rep := ask(c.req); rep.GetReason() != c.want || rep.GetAnswer() != "" {
			t.Errorf("refused with %q, want %q", rep.GetReason(), c.want)
		}
	}
	if rep := ask(joinReq("m1", "red1", seat("blue1", "m1"), k.offer, time.Minute, team)); rep.GetReason() != "not_seated" {
		t.Errorf("another player's token: %q", rep.GetReason())
	}

	reach := natsapi.CommsModes_MODE_TEAM // whom the room's text reaches now, whatever a later join asks for
	connect := func(player string, pass time.Duration) *talker {
		t.Helper()
		k := newTalker(t)
		rep := ask(joinReq("m1", player, seat(player, "m1"), k.offer, pass, team))
		if rep.GetReason() != "" || rep.GetModes().GetText() != reach {
			t.Fatalf("%s: %q, text reaches %v", player, rep.GetReason(), rep.GetModes().GetText())
		}
		if err := k.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: rep.GetAnswer()}); err != nil {
			t.Fatal(err)
		}
		await(t, player+" connected", k.open)
		time.Sleep(50 * time.Millisecond) // the agent's side of the channel opens a moment after
		return k
	}
	red1, red2, blue1 := connect("red1", time.Minute), connect("red2", time.Minute), connect("blue1", time.Minute)
	say := func(k *talker, text string) { t.Helper(); _ = k.chat.SendText(`{"id":"1","text":"` + text + `"}`) }
	say(red1, "darn, left")
	if got := await(t, "a team's message", red2.read); !strings.Contains(got, `"****, left"`) || !strings.Contains(got, `"from":"red1"`) || !strings.Contains(got, `"team":true`) {
		t.Errorf("red2 reads %s", got)
	}
	await(t, "the sender's own", red1.read)
	select {
	case got := <-blue1.read:
		t.Errorf("the other team reads %s", got)
	case <-time.After(200 * time.Millisecond):
	}
	api, err := agentapi.NewClientWithResponses("http://" + cfg.APIListener.Addr().String() + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	for match, want := range map[string]int{"m1": http.StatusNoContent, "m9": http.StatusNotFound} {
		if r, err := api.SetMatchCommsWithResponse(t.Context(), agentapi.MatchComms{MatchId: match, Voice: agentapi.ReachTeam, Text: agentapi.ReachAll}); err != nil || r.StatusCode() != want {
			t.Fatalf("the game changes %s: %v %v", match, r, err)
		}
	}
	for _, k := range []*talker{red1, red2, blue1} {
		if got := await(t, "the change", k.read); !strings.Contains(got, `"modes":{"voice":"team","text":"all"}`) {
			t.Errorf("told %s", got)
		}
	}
	reach = natsapi.CommsModes_MODE_ALL
	say(red1, "good game")
	for _, k := range []*talker{red1, red2, blue1} {
		if got := await(t, "everyone's message", k.read); !strings.Contains(got, "good game") {
			t.Errorf("reads %s", got)
		}
	}

	// A pass that is renewed lasts, one that is not ends; a player removed is off at once.
	red2 = connect("red2", 700*time.Millisecond)
	blue1 = connect("blue1", 700*time.Millisecond)
	renew := func(p string) string {
		return ask(&natsapi.CommsRequest{MatchId: "m1", Action: &natsapi.CommsRequest_Renew_{Renew: &natsapi.CommsRequest_Renew{PlayerId: p,
			Until: timestamppb.New(time.Now().Add(time.Minute))}}}).GetReason()
	}
	if r := renew("red2"); r != "" {
		t.Fatalf("renewed: %s", r)
	}
	await(t, "the pass's end", blue1.gone)
	if r := renew("blue1"); r != "not_seated" {
		t.Errorf("a pass that ended is renewed: %q", r)
	}
	select {
	case <-red2.gone:
		t.Error("the renewed one ended")
	default:
	}
	ask(&natsapi.CommsRequest{MatchId: "m1", Action: &natsapi.CommsRequest_Remove_{Remove: &natsapi.CommsRequest_Remove{PlayerId: "red2"}}})
	await(t, "the removed player cut off", red2.gone)

	// A kick from the match cuts the player off too, whatever the game does, and their token opens no other connection (arena plan P2.6 T17).
	blue1 = connect("blue1", time.Minute)
	b, _ = proto.Marshal(&natsapi.Control{Command: &natsapi.Control_Kick_{Kick: &natsapi.Control_Kick{MatchId: "m1", PlayerId: "blue1"}}})
	if m, err := nc.Request("slot.s1.control", b, 5*time.Second); err != nil {
		t.Fatal(err)
	} else if rep := (&natsapi.ControlReply{}); proto.Unmarshal(m.Data, rep) != nil || !rep.GetKick().GetTold() {
		t.Errorf("kicked: %v", rep)
	}
	await(t, "the kicked player cut off", blue1.gone)
	if rep := ask(joinReq("m1", "blue1", seat("blue1", "m1"), k.offer, time.Minute, team)); rep.GetReason() != "not_seated" {
		t.Errorf("the kicked player connects again: %q", rep.GetReason())
	}
	if red1.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
		t.Error("another player's connection ended with it")
	}

	// The beacon still answers on the same port.
	c, err := net.Dial("udp", node.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write([]byte("nonce-of-16-byte"))
	got := make([]byte, 64)
	if n, err := c.Read(got); err != nil || string(got[:n]) != "nonce-of-16-byte" {
		t.Errorf("the beacon answers %q %v", got[:n], err)
	}

	// The game stops, the watchdog ends its match, and the room ends with it.
	stopGame()
	await(t, "the match's end", red1.gone)
	if a.voice.room("m1") != nil {
		t.Error("the room is there after its match")
	}
}
