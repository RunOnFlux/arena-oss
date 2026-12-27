package platform

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/framework/slot"
)

// voiced is a player joined to a match's voice and text with a browser's offer.
type voiced struct {
	chat *webrtc.DataChannel
	got  chan map[string]any
}

func (b *bed) voice(match, token string) (*voiced, map[string]any) {
	b.t.Helper()
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = pc.Close() })
	v := &voiced{got: make(chan map[string]any, 100)}
	open := make(chan struct{})
	if v.chat, err = pc.CreateDataChannel("chat", nil); err != nil {
		b.t.Fatal(err)
	}
	v.chat.OnOpen(func() { close(open) })
	v.chat.OnMessage(func(m webrtc.DataChannelMessage) {
		var e map[string]any
		if err := json.Unmarshal(m.Data, &e); err != nil {
			b.t.Error(err)
		}
		v.got <- e
	})
	for range 8 { // as the Web SDK
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
			b.t.Fatal(err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		b.t.Fatal(err)
	}
	ready := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		b.t.Fatal(err)
	}
	<-ready
	body, _ := json.Marshal(map[string]string{"joinToken": token, "offer": pc.LocalDescription().SDP})
	status, out, _ := b.call("POST", "/v1/matches/"+match+"/voice", "", string(body))
	if status != http.StatusOK {
		return nil, out
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: out["answer"].(string)}); err != nil {
		b.t.Fatal(err)
	}
	select {
	case <-open:
	case <-time.After(testWait):
		b.t.Fatal("voice and text not connected")
	}
	return v, out
}

func (v *voiced) event(t *testing.T, kind string) map[string]any {
	t.Helper()
	for late := time.After(testWait); ; {
		select {
		case e := <-v.got:
			if e["type"] == kind {
				return e
			}
		case <-late:
			t.Fatalf("no %s", kind)
		}
	}
}

func TestVoice(t *testing.T) {
	b := newBed(t, Config{Voice: comms.Team, Text: comms.All})
	g := b.game(ServerConfig{})
	ann, bob := b.guest("ann"), b.guest("bob")
	one, two := b.queue(ann), b.queue(bob)
	a, c := b.wait(ann, one), b.wait(bob, two)
	m, err := g.Join(t.Context(), a.MatchID, ann.id, a.Seat(ann.id))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Join(t.Context(), c.MatchID, bob.id, c.Seat(bob.id)); err != nil {
		t.Fatal(err)
	}
	for what, x := range map[string]struct{ match, token, code string }{
		"no such match": {"m_none", a.Seat(ann.id), "match_ended"},
		"no token":      {a.MatchID, "", "unauthenticated"},
		"a made-up one": {a.MatchID, a.Seat(ann.id)[:20], "unauthenticated"},
	} {
		if _, no := b.voice(x.match, x.token); no["code"] != x.code {
			t.Errorf("%s: %v", what, no)
		}
	}
	av, in := b.voice(a.MatchID, a.Seat(ann.id))
	bv, in2 := b.voice(c.MatchID, c.Seat(bob.id))
	if av == nil || bv == nil {
		t.Fatalf("not joined: %v %v", in, in2)
	}
	key := func(in map[string]any) any { return in["key"].(map[string]any)["everyone"] }
	if in["voice"] != "MATCH_REACH_TEAM" || in["text"] != "MATCH_REACH_ALL" || key(in) == nil || key(in) != key(in2) {
		t.Errorf("joined with %v and %v", in, in2)
	}
	if err := av.chat.SendText(`{"id":"1","text":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if e := bv.event(t, "message"); e["from"] != ann.id || e["text"] != "hello" {
		t.Errorf("bob reads %v", e)
	}

	// The game changes whom they reach, then throws bob out: ann gets another key, and bob does not come back.
	if err := m.Comms(t.Context(), slot.All, slot.Off); err != nil {
		t.Fatal(err)
	}
	if e := av.event(t, "modes"); e["modes"].(map[string]any)["text"] != "off" {
		t.Errorf("told of %v", e)
	}
	m.Leave(bob.id, "kicked")
	av.event(t, "renew")
	status, again, _ := b.call("POST", "/v1/matches/"+a.MatchID+"/voice/renew", "", `{"joinToken":"`+a.Seat(ann.id)+`"}`)
	if status != http.StatusOK || key(again) == key(in) {
		t.Errorf("renewed: %d %v", status, again)
	}
	if _, no := b.voice(c.MatchID, c.Seat(bob.id)); no["code"] != "permission_denied" {
		t.Errorf("bob is back: %v", no)
	}
	m.End("won", nil)
	b.event("the match's end", func(e Event) bool { return e.Type == Ended })
	if _, no := b.voice(a.MatchID, a.Seat(ann.id)); no["code"] != "match_ended" {
		t.Errorf("after the end: %v", no)
	}
}

func TestVoiceOff(t *testing.T) {
	b := newBed(t, Config{Players: 1})
	b.game(ServerConfig{})
	ann := b.guest("ann")
	a := b.wait(ann, b.queue(ann))
	if _, no := b.voice(a.MatchID, a.Seat(ann.id)); no["code"] != "comms_off" {
		t.Errorf("%v", no)
	}
}
