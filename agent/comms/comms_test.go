package comms

import (
	"bytes"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/runonflux/arena-oss/agent/beacon"
)

// rig is one agent's port with a beacon that echoes, and its host.
func rig(t testing.TB) (*Host, *net.UDPAddr) {
	t.Helper()
	b, err := beacon.Listen(":0", func() (int, int) { return 100, 100 }) // as the agent's: for IPv4 and IPv6
	if err != nil {
		t.Fatal(err)
	}
	c := b.Conn()
	p := NewPort(c, b.Answer)
	go func() { _ = p.Serve() }()
	t.Cleanup(func() { _ = p.Close() })
	h, err := NewHost(p, "")
	if err != nil {
		t.Fatal(err)
	}
	return h, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: c.LocalAddr().(*net.UDPAddr).Port}
}

// client is a player: it talks on mic and counts whose voice it hears, told by the payload's first byte.
type client struct {
	pc  *webrtc.PeerConnection
	mic *webrtc.TrackLocalStaticRTP

	seq uint16
	ts  uint32

	mu    sync.Mutex
	heard map[byte]int
	on    map[byte]string // the audio line each was last heard on
	jumps int             // numbers that went back or skipped far in one voice
	delay time.Duration

	chat *webrtc.DataChannel
	open chan struct{} // the chat is
	read chan heard
}

func join(t testing.TB, r *Room, voices int, player, channel string) (*client, error) {
	t.Helper()
	var refused error
	c := joinBy(t, voices, func(offer string) (string, error) {
		a, err := r.Join(player, channel, offer, 0)
		refused = err
		return a, err
	})
	return c, refused
}

// joinBy connects a player whose offer answer answers; nil when it is refused.
func joinBy(t testing.TB, voices int, answer func(offer string) (string, error)) *client {
	t.Helper()
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(n string) bool { return n == "lo" })
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se), func(a *webrtc.API) {
		m := &webrtc.MediaEngine{}
		_ = m.RegisterDefaultCodecs()
		webrtc.WithMediaEngine(m)(a)
	}).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c := &client{pc: pc, heard: map[byte]int{}, on: map[byte]string{}, open: make(chan struct{}), read: make(chan heard, 100)}
	if c.chat, err = pc.CreateDataChannel(textLabel, nil); err != nil {
		t.Fatal(err)
	}
	c.chat.OnOpen(func() { close(c.open) })
	c.chat.OnMessage(func(m webrtc.DataChannelMessage) {
		var h heard
		if err := json.Unmarshal(m.Data, &h); err != nil {
			t.Error(err)
		}
		c.read <- h
	})
	c.mic, _ = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "mic", "player")
	if _, err := pc.AddTransceiverFromTrack(c.mic); err != nil {
		t.Fatal(err)
	}
	for range voices - 1 {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	pc.OnTrack(func(tr *webrtc.TrackRemote, rc *webrtc.RTPReceiver) {
		mid := ""
		for _, x := range pc.GetTransceivers() {
			if x.Receiver() == rc {
				mid = x.Mid()
			}
		}
		var last uint16
		for first := true; ; first = false {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			c.mu.Lock()
			if len(pkt.Payload) > 9 {
				c.heard[pkt.Payload[0]]++
				c.on[pkt.Payload[0]] = mid
				var at time.Time
				if at.UnmarshalBinary(pkt.Payload[1:16]) == nil {
					c.delay = max(c.delay, time.Since(at))
				}
			}
			if !first && pkt.SequenceNumber-last > 50 {
				c.jumps++
			}
			last = pkt.SequenceNumber
			c.mu.Unlock()
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	ready := webrtc.GatheringCompletePromise(pc)
	up := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(up) })
		}
	})
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-ready
	ans, err := answer(pc.LocalDescription().SDP)
	if err != nil {
		return nil
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: ans}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-up:
	case <-time.After(10 * time.Second):
		t.Fatal("not connected")
	}
	return c
}

// talk sends n frames of 20 ms, 60 bytes each (24 kbps), marked with who.
func (c *client) talk(who byte, n int) { c.talkIn(who, n, 1) }

// talkIn speaks n packets of k frames (20 ms) each.
func (c *client) talkIn(who byte, n, k int) {
	tick := time.NewTicker(time.Duration(k) * 20 * time.Millisecond)
	defer tick.Stop()
	for range n {
		<-tick.C
		c.seq++
		c.ts += frame * uint32(k)
		pay := make([]byte, 60*k)
		pay[0] = who
		at, _ := time.Now().MarshalBinary()
		copy(pay[1:], at)
		_ = c.mic.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: c.seq, Timestamp: c.ts}, Payload: pay})
	}
}

func (c *client) got(who byte) int { c.mu.Lock(); defer c.mu.Unlock(); return c.heard[who] }

func TestRoom(t *testing.T) {
	h, addr := rig(t)
	l := Limits{Players: 5, Voices: 2, Quiet: 100 * time.Millisecond, TextQueue: 1 << 16}
	r := h.Room(l, Modes{Team, Team})
	defer r.Close()
	cs := map[string]*client{}
	for _, p := range []string{"a1", "a2", "a3", "a4", "b1"} {
		c, err := join(t, r, l.Voices, p, p[:1])
		if err != nil {
			t.Fatal(err)
		}
		cs[p] = c
	}
	if _, err := join(t, r, l.Voices, "a5", "a"); err != ErrFull {
		t.Errorf("a sixth connection: %v", err)
	}

	t.Run("team only", func(t *testing.T) {
		cs["a1"].talk(1, 25)
		time.Sleep(100 * time.Millisecond)
		if n := cs["a2"].got(1); n < 20 {
			t.Errorf("a2 heard %d of 25", n)
		}
		if n := cs["b1"].got(1) + cs["a1"].got(1); n != 0 {
			t.Errorf("the other team or the speaker heard %d", n)
		}
	})
	whole := t // whose end closes a client, not a part's
	// speaker is the next a player is told of; whose, and on which line.
	speaker := func(t *testing.T, c *client, from string, who byte) {
		t.Helper()
		g := c.next(5 * time.Second)
		c.mu.Lock()
		defer c.mu.Unlock()
		if g.Type != typeSpeaker || g.From != from || g.Voice == "" || (c.on[who] != "" && g.Voice != c.on[who]) {
			t.Errorf("told of %+v, want %s on %q", g, from, c.on[who])
		}
	}
	t.Run("who speaks", func(t *testing.T) {
		speaker(t, cs["a2"], "a1", 1)
		again, err := join(whole, r, l.Voices, "a3", "a") // a1's voice is still a1's
		if err != nil {
			t.Fatal(err)
		}
		cs["a3"] = again
		speaker(t, again, "a1", 0)
		if g := cs["b1"].next(200 * time.Millisecond); g != (heard{}) {
			t.Errorf("the other team is told %+v", g)
		}
		r.Rekey()
		for _, p := range []string{"a2", "b1"} {
			if g := cs[p].next(5 * time.Second); g != (heard{Type: typeRenew}) {
				t.Errorf("%s is told %+v, want to renew", p, g)
			}
		}
	})
	t.Run("one voice after another", func(t *testing.T) { // each takes a free voice, and the numbers go on
		for i, p := range []string{"a1", "a3", "a4"} {
			cs[p].talk(byte(10+i), 10)
			time.Sleep(150 * time.Millisecond)
		}
		for w := byte(10); w < 13; w++ {
			if n := cs["a2"].got(w); n < 8 {
				t.Errorf("a2 heard %d of 10 from %d", n, w)
			}
		}
		if cs["a2"].jumps > 0 {
			t.Errorf("%d jumps in a voice's numbers", cs["a2"].jumps)
		}
	})
	t.Run("no more than the limit at once", func(t *testing.T) {
		var wg sync.WaitGroup
		for i, p := range []string{"a1", "a3", "a4"} {
			wg.Go(func() { cs[p].talk(byte(20+i), 25) })
		}
		wg.Wait()
		time.Sleep(100 * time.Millisecond)
		n := 0
		for w := byte(20); w < 23; w++ {
			if cs["a2"].got(w) > 0 {
				n++
			}
		}
		if n != l.Voices {
			t.Errorf("a2 heard %d voices at once, want %d", n, l.Voices)
		}
	})
	t.Run("the beacon beside it", func(t *testing.T) {
		c, err := net.DialUDP("udp4", nil, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		nonce := []byte("0123456789abcdef")
		_, _ = c.Write(nonce)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b := make([]byte, 64)
		if n, err := c.Read(b); err != nil || !bytes.Equal(b[:n], nonce) {
			t.Errorf("%q %v", b[:n], err)
		}
	})
	t.Run("joined again", func(t *testing.T) { // the newer connection wins, and its numbers start anew
		again, err := join(t, r, l.Voices, "a3", "a")
		if err != nil {
			t.Fatal(err)
		}
		again.seq = 40000
		again.talk(40, 10)
		time.Sleep(100 * time.Millisecond)
		if n := cs["a2"].got(40); n < 8 || cs["a2"].jumps > 0 {
			t.Errorf("a2 heard %d of 10, %d jumps", n, cs["a2"].jumps)
		}
	})
	t.Run("removed", func(t *testing.T) {
		r.Remove("a2")
		time.Sleep(200 * time.Millisecond)
		before := cs["a2"].got(30)
		cs["a1"].talk(30, 10)
		if n := cs["a2"].got(30) - before; n != 0 {
			t.Errorf("heard %d after it was removed", n)
		}
	})
	r.Close()
	if _, err := join(t, r, l.Voices, "a1", "a"); err != ErrClosed {
		t.Errorf("a join after the end: %v", err)
	}
}

// TestShare (arena plan P2.8 container lending T34): the rooms of one game container share its voices.
func TestShare(t *testing.T) {
	var s Share
	a, b := &Room{}, &Room{}
	now := time.Now()
	hear := func(r *Room, n int, at time.Duration) bool {
		return s.hear(talk{r, "0", n}, 2, time.Second, now.Add(at))
	}
	if !hear(a, 0, 0) || !hear(b, 0, 0) || !hear(a, 0, time.Millisecond) {
		t.Fatal("two voices of two are not heard")
	}
	if hear(b, 1, 500*time.Millisecond) {
		t.Error("a third is heard while two talk")
	}
	if !hear(b, 1, 1500*time.Millisecond) {
		t.Error("a voice is not heard when the others are quiet")
	}
	if !hear(a, 1, 1600*time.Millisecond) || hear(b, 0, 1600*time.Millisecond) {
		t.Error("the places are not two again")
	}
	s.leave(a)
	if !hear(b, 0, 1600*time.Millisecond) {
		t.Error("a room that closed keeps its place")
	}
	if !s.hear(talk{a, "1", 5}, 0, time.Second, now) {
		t.Error("a voice is not heard with no limit")
	}
}

// TestWithoutModule: a room whose limits have no voice, or no text, says that it is off, whatever the match or its game asks for.
func TestWithoutModule(t *testing.T) {
	h, _ := rig(t)
	for name, c := range map[string]struct {
		l    Limits
		want Modes
	}{
		"text alone":  {Limits{Players: 2, TextBytes: 20, TextQueue: 1 << 16}, Modes{Voice: Off, Text: All}},
		"voice alone": {Limits{Players: 2, Voices: 1, TextQueue: 1 << 16}, Modes{Voice: All, Text: Off}},
	} {
		r := h.Room(c.l, Modes{Voice: All, Text: All})
		if r.Modes() != c.want {
			t.Errorf("%s: opened with %v", name, r.Modes())
		}
		r.Set(Modes{Voice: Off, Text: Off})
		if r.Set(Modes{Voice: All, Text: All}); r.Modes() != c.want {
			t.Errorf("%s: the game sets %v", name, r.Modes())
		}
		r.Close()
	}
}
