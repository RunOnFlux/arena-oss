package comms

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func (c *client) say(t testing.TB, id, text string) {
	t.Helper()
	select {
	case <-c.open:
	case <-time.After(5 * time.Second):
		t.Fatal("the chat never opened")
	}
	b, _ := json.Marshal(said{id, text})
	if err := c.chat.SendText(string(b)); err != nil {
		t.Fatal(err)
	}
}

// next is what the player gets next; nothing within a moment is an empty one.
func (c *client) next(within time.Duration) heard {
	select {
	case h := <-c.read:
		return h
	case <-time.After(within):
		return heard{}
	}
}

func TestText(t *testing.T) {
	host, _ := rig(t)
	l := Limits{Players: 5, Voices: 1, Quiet: 100 * time.Millisecond, TextBytes: 20, TextQueue: 1 << 16, Filter: Filter{Words: map[string]bool{"kek": true}}}
	r := host.Room(l, Modes{Voice: Off, Text: Team})
	defer r.Close()
	cs := map[string]*client{}
	for _, p := range []string{"a1", "a2", "b1"} {
		c, err := join(t, r, l.Voices, p, p[:1])
		if err != nil {
			t.Fatal(err)
		}
		<-c.open
		cs[p] = c
	}
	const soon, never = 5 * time.Second, 300 * time.Millisecond
	want := func(t *testing.T, who string, w heard) {
		t.Helper()
		g := cs[who].next(soon)
		for g.Type == typeSpeaker || g.Type == typeModes {
			g = cs[who].next(soon)
		}
		if g.Type == "message" && time.Since(g.At) > time.Minute {
			t.Errorf("%s got a message of %v", who, g.At)
		}
		g.At, w.Seq = time.Time{}, g.Seq
		if g != w {
			t.Errorf("%s got %+v, want %+v", who, g, w)
		}
	}
	none := func(t *testing.T, who string) {
		t.Helper()
		if g := cs[who].next(never); g != (heard{}) && g.Type != typeSpeaker && g.Type != typeModes {
			t.Errorf("%s got %+v, want nothing", who, g)
		}
	}
	t.Run("team", func(t *testing.T) {
		cs["a1"].say(t, "1", "go left")
		want(t, "a1", heard{Type: "message", ID: "1", From: "a1", Text: "go left", Team: true})
		want(t, "a2", heard{Type: "message", From: "a1", Text: "go left", Team: true})
		none(t, "b1")
	})
	t.Run("refused", func(t *testing.T) { // only the sender is told
		for text, why := range map[string]string{" \n": refusedForm, "a\x00b": refusedForm, strings.Repeat("x", 21): refusedLong} {
			cs["a1"].say(t, "2", text)
			want(t, "a1", heard{Type: "refused", ID: "2", Why: why})
		}
		if err := cs["a1"].chat.SendText("not JSON"); err != nil {
			t.Fatal(err)
		}
		want(t, "a1", heard{Type: "refused", Why: refusedForm})
		none(t, "a2")
	})
	t.Run("filter", func(t *testing.T) {
		cs["a1"].say(t, "3", "KEK, kekw kek")
		want(t, "a2", heard{Type: "message", From: "a1", Text: "***, kekw ***", Team: true})
		cs["a1"].next(soon)
	})
	t.Run("switched to all in the match", func(t *testing.T) {
		r.Set(Modes{Voice: All, Text: All})
		cs["b1"].say(t, "4", "gg")
		want(t, "b1", heard{Type: "message", ID: "4", From: "b1", Text: "gg"})
		want(t, "a1", heard{Type: "message", From: "b1", Text: "gg"})
		want(t, "a2", heard{Type: "message", From: "b1", Text: "gg"})
		cs["b1"].talk(9, 10)
		time.Sleep(100 * time.Millisecond)
		if n := cs["a1"].got(9); n < 8 {
			t.Errorf("a1 heard %d of 10 from the other team", n)
		}
	})
	t.Run("switched off", func(t *testing.T) {
		r.Set(Modes{Voice: Off, Text: Off})
		cs["a1"].say(t, "5", "hello?")
		want(t, "a1", heard{Type: "refused", ID: "5", Why: refusedOff})
		none(t, "a2")
		cs["a1"].talk(8, 10)
		time.Sleep(100 * time.Millisecond)
		if n := cs["a2"].got(8); n != 0 {
			t.Errorf("a2 heard %d with voice off", n)
		}
	})
	t.Run("rate", func(t *testing.T) { // over both connections of one who joins again
		r.Set(Modes{Voice: Off, Text: All})
		r.mu.Lock()
		r.limits.Texts, r.limits.TextEvery = 2, time.Hour
		r.mu.Unlock()
		cs["a1"].say(t, "6", "one")
		want(t, "a1", heard{Type: "message", ID: "6", From: "a1", Text: "one"})
		again, err := join(t, r, l.Voices, "a1", "a")
		if err != nil {
			t.Fatal(err)
		}
		cs["a1"] = again
		again.say(t, "7", "two")
		want(t, "a1", heard{Type: "message", ID: "7", From: "a1", Text: "two"})
		again.say(t, "8", "three")
		want(t, "a1", heard{Type: "refused", ID: "8", Why: refusedOften})
	})
	t.Run("a slow reader is cut off", func(t *testing.T) {
		r.mu.Lock()
		p := r.peers["b1"]
		r.limits.TextQueue = 1
		r.write(p, heard{Type: "message", Text: "long"})
		r.mu.Unlock()
		for end := time.Now().Add(soon); ; time.Sleep(20 * time.Millisecond) {
			r.mu.Lock()
			n := r.peers["b1"]
			r.mu.Unlock()
			if n == nil {
				break
			}
			if time.Now().After(end) {
				t.Fatal("b1 is still in the match")
			}
		}
	})
}

func TestFilterRefuses(t *testing.T) {
	f := Filter{Words: map[string]bool{"kek": true}, Refuse: true}
	if _, ok := f.apply("a kek"); ok {
		t.Error("taken")
	}
	if s, ok := f.apply("a kekw"); !ok || s != "a kekw" {
		t.Errorf("%q %v", s, ok)
	}
	f = Filter{Links: true}
	if s, ok := f.apply("see www.x.io now"); !ok || s != "see ******** now" {
		t.Errorf("a link: %q %v", s, ok)
	}
}

// TestPortForgets: an address of a connection that ended is the beacon's again, and does not stay for good.
func TestPortForgets(t *testing.T) {
	p := NewPort(nil, nil)
	a, b := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	media := []byte("media")
	if p.webrtc(media, a) {
		t.Error("an unknown address is WebRTC's")
	}
	p.know(a)
	if !p.webrtc(media, a) {
		t.Error("an address WebRTC answered is not its own")
	}
	p.peers[a].Add(-2 * gone.Milliseconds())
	if p.webrtc(media, a) {
		t.Error("a silent address is still WebRTC's")
	}
	if p.know(b); len(p.peers) != 1 {
		t.Errorf("%d addresses kept, want 1", len(p.peers))
	}
}
