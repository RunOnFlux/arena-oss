package platform

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/agent/comms"
)

// A match's voice and text, on the module the platform's agents run (agent/comms). A match has no teams here, so a team is
// everyone.

const (
	// passTime is how long a voice connection lasts before it is renewed.
	passTime     = 10 * time.Minute
	voicePlayers = 100
	voiceLines   = 4
	voiceQuiet   = 300 * time.Millisecond
	textBytes    = 500
	textQueue    = 1 << 16
)

// voice is the socket all matches' voices share, opened when a player first asks for it.
type voice struct {
	port *comms.Port
	host *comms.Host
	over bool
}

func (v *voice) open() (*comms.Host, error) {
	if v.over {
		return nil, net.ErrClosed
	}
	if v.host != nil {
		return v.host, nil
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(loopback)})
	if err != nil {
		return nil, err
	}
	port := comms.NewPort(c, func([]byte, netip.AddrPort) {})
	h, err := comms.NewHost(port, loopback)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	go func() { _ = port.Serve() }()
	v.port, v.host = port, h
	return h, nil
}

// matchVoice is one match's: whom it reaches, and its room once somebody joined.
type matchVoice struct {
	modes  comms.Modes
	room   *comms.Room
	secret []byte
	epoch  uint32
	out    map[string]bool // whom the game threw out
}

func (m *match) voiceTold(modes comms.Modes) {
	m.voice.modes = modes
	if m.voice.room != nil {
		m.voice.room.Set(modes)
	}
}

// voiceLeft cuts off a player who left the game, and changes the keys of those who stay.
func (m *match) voiceLeft(player, reason string) {
	if reason == "kicked" || reason == "banned" {
		if m.voice.out == nil {
			m.voice.out = map[string]bool{}
		}
		m.voice.out[player] = true
	}
	if r := m.voice.room; r != nil {
		m.voice.epoch++
		go func() { r.Remove(player); r.Rekey() }()
	}
}

func (m *match) voiceEnds() {
	if r := m.voice.room; r != nil {
		go r.Close()
	}
}

func (v *voice) close() {
	v.over = true
	if v.port != nil {
		_ = v.port.Close()
	}
}

// key is the voices' now, as the platform gives it.
func (m *match) voiceKey() map[string]any {
	h := hmac.New(sha256.New, m.voice.secret)
	_, _ = fmt.Fprintf(h, "all/%d", m.voice.epoch)
	return map[string]any{"epoch": m.voice.epoch, "everyone": h.Sum(nil)[:16]}
}

// voiceSeat is the match and the player a join token proves. With p.mu held.
func (p *Platform) voiceSeat(matchID, token string) (*match, string, *refusal) {
	m := p.matches[matchID]
	if m == nil || !m.confirmed {
		return nil, "", refuse(http.StatusConflict, "match_ended", "the match has ended")
	}
	for id := range m.seats {
		if token != "" && m.s.verify(matchID, id, token).Ok {
			if m.voice.out[id] {
				return nil, "", refuse(http.StatusForbidden, "permission_denied", "the player was removed from the match")
			}
			return m, id, nil
		}
	}
	return nil, "", unauthenticated("the join token is not one of this match, or has expired")
}

func reach(m comms.Mode) string { return "MATCH_REACH_" + strings.ToUpper(string(m)) }

func (p *Platform) joinVoice(_ caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		JoinToken string `json:"joinToken"`
		Offer     string `json:"offer"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if in.Offer == "" {
		return nil, invalid("offer is a WebRTC offer (SDP)")
	}
	p.mu.Lock()
	m, player, no := p.voiceSeat(r.PathValue("matchId"), in.JoinToken)
	if no != nil {
		p.mu.Unlock()
		return nil, no
	}
	v := &m.voice
	if v.modes.Voice == comms.Off && v.modes.Text == comms.Off {
		p.mu.Unlock()
		return nil, refuse(http.StatusConflict, "comms_off", "the match has neither voice nor text: start arena dev with --voice or --text")
	}
	if v.room == nil {
		h, err := p.voice.open()
		if err != nil {
			p.mu.Unlock()
			return nil, refuse(http.StatusConflict, "comms_unavailable", "arena dev can't carry voice: %v", err)
		}
		v.secret = make([]byte, sha256.Size)
		_, _ = rand.Read(v.secret) // never fails
		v.room = h.Room(comms.Limits{Players: voicePlayers, Voices: voiceLines, Quiet: voiceQuiet, TextBytes: textBytes, TextQueue: textQueue}, v.modes)
	}
	room, key := v.room, m.voiceKey()
	p.mu.Unlock()

	answer, err := room.Join(player, "", in.Offer, passTime)
	switch {
	case errors.Is(err, comms.ErrClosed):
		return nil, refuse(http.StatusConflict, "match_ended", "the match has ended")
	case errors.Is(err, comms.ErrFull):
		return nil, refuse(http.StatusTooManyRequests, "comms_full", "the match's voice and text have no room for another player")
	case err != nil:
		return nil, invalid("the offer is not one the server can answer: an audio line for each voice, and a data channel named chat")
	}
	modes := room.Modes()
	return map[string]any{"answer": answer, "voice": reach(modes.Voice), "text": reach(modes.Text), "key": key, "expiresAt": time.Now().Add(passTime).UTC()}, nil
}

func (p *Platform) renewVoice(_ caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		JoinToken string `json:"joinToken"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m, player, no := p.voiceSeat(r.PathValue("matchId"), in.JoinToken)
	switch {
	case no != nil:
		return nil, no
	case m.voice.room == nil || !m.voice.room.Renew(player, passTime):
		return nil, refuse(http.StatusNotFound, "not_found", "the player is not connected: join again")
	}
	return map[string]any{"key": m.voiceKey(), "expiresAt": time.Now().Add(passTime).UTC()}, nil
}
