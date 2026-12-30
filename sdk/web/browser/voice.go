package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/agent/comms"
)

// voice stands in for the API's calls to join a match's voice, on the agent's own module (agent/comms). A join token is the
// player's name, whose first letter is their team. The tests change the room through /voice/{what}.
type voice struct {
	host *comms.Host
	room *comms.Room

	mu    sync.Mutex
	epoch int
	off   bool // the match has neither voice nor text
	pass  time.Duration
	out   map[string]bool
}

func newVoice() (*voice, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	port := comms.NewPort(c, func([]byte, netip.AddrPort) {})
	go func() { _ = port.Serve() }()
	h, err := comms.NewHost(port, "127.0.0.1")
	if err != nil {
		return nil, err
	}
	v := &voice{host: h, pass: time.Hour, out: map[string]bool{}}
	v.open()
	return v, nil
}

func (v *voice) open() {
	v.room = v.host.Room(comms.Limits{Players: 10, Voices: 4, Quiet: 300 * time.Millisecond, TextBytes: 100, TextQueue: 1 << 16,
		Filter: comms.Filter{Words: map[string]bool{"darn": true}}}, comms.Modes{Voice: comms.Team, Text: comms.All})
}

// key is the player's now. One whose name ends in x gets another's: what the server would hear.
func (v *voice) key(player string) map[string]any {
	of := func(channel string) []byte {
		if strings.HasSuffix(player, "x") {
			channel = "wrong"
		}
		s := sha256.Sum256(fmt.Appendf(nil, "%s/%d", channel, v.epoch))
		return s[:16]
	}
	return map[string]any{"epoch": v.epoch, "everyone": of("all"), "team": of(player[:1])}
}

type ask struct{ JoinToken, Offer string }

func (v *voice) answer(w http.ResponseWriter, r *http.Request, fn func(ask) (map[string]any, int, string)) {
	var a ask
	_ = json.NewDecoder(r.Body).Decode(&a)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.out[a.JoinToken] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"permission_denied"}`))
		return
	}
	body, status, code := fn(a)
	if code != "" {
		body = map[string]any{"code": code}
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (v *voice) join(w http.ResponseWriter, r *http.Request) {
	v.answer(w, r, func(a ask) (map[string]any, int, string) {
		if v.off {
			return nil, http.StatusConflict, "comms_off"
		}
		sdp, err := v.room.Join(a.JoinToken, a.JoinToken[:1], a.Offer, v.pass)
		if err != nil {
			return nil, http.StatusConflict, "match_ended"
		}
		m := v.room.Modes()
		return map[string]any{"answer": sdp, "voice": "MATCH_REACH_" + strings.ToUpper(string(m.Voice)), "text": "MATCH_REACH_" + strings.ToUpper(string(m.Text)),
			"key": v.key(a.JoinToken), "expiresAt": time.Now().Add(v.pass)}, http.StatusOK, ""
	})
}

func (v *voice) renew(w http.ResponseWriter, r *http.Request) {
	v.answer(w, r, func(a ask) (map[string]any, int, string) {
		if !v.room.Renew(a.JoinToken, v.pass) {
			return nil, http.StatusNotFound, "not_found"
		}
		return map[string]any{"key": v.key(a.JoinToken), "expiresAt": time.Now().Add(v.pass)}, http.StatusOK, ""
	})
}

// told does what the platform or the game would: rekey, all, out?player=, drop?player=, short (passes of 2 s), off, end, new.
func (v *voice) told(_ http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := r.URL.Query().Get("player")
	switch r.PathValue("what") {
	case "rekey":
		v.epoch++
		v.room.Rekey()
	case "all":
		v.room.Set(comms.Modes{Voice: comms.All, Text: comms.All})
	case "out":
		v.out[p] = true
		v.room.Remove(p)
	case "drop":
		v.room.Remove(p)
	case "short":
		v.pass = 2 * time.Second
	case "off":
		v.off = true
	case "end":
		v.room.Close()
	case "new":
		v.room.Close()
		v.epoch, v.off, v.pass, v.out = 0, false, time.Hour, map[string]bool{}
		v.open()
	}
}
