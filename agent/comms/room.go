// Package comms carries a match's voice and text between its players, beside the game (arena plan P2.4 voice): one
// WebRTC connection a player, Opus forwarded and never mixed or decoded, and a data channel for text. A match has none
// until its room asks for it.
//
// A listener has a fixed number of voices it can hear at once (Limits.Voices). Whoever starts to talk takes a free one,
// so nobody's connection is renegotiated when a player joins, and a match's traffic has a ceiling.
package comms

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Limits are a room's, from the platform's settings.
type Limits struct {
	Players int           // connections in one match
	Voices  int           // who may talk at once in one channel
	Quiet   time.Duration // how long after a voice's last packet another may take its place

	TextBytes int           // the longest message
	Texts     int           // messages a player sends per TextWindow; 0 is no limit
	TextEvery time.Duration // the window Texts counts in
	TextQueue int           // bytes waiting for a player who reads slowly, past which their connection is closed
	Filter    Filter
}

// allow is m with voice off in a room that may have none, and text the same: players are told what they have, not what a game
// asked for without the module.
func (l Limits) allow(m Modes) Modes {
	if l.Voices <= 0 {
		m.Voice = Off
	}
	if l.TextBytes <= 0 {
		m.Text = Off
	}
	return m
}

// Mode is who a player's voice or text reaches.
type Mode string

// The modes of voice and of text, each on its own.
const (
	Off  Mode = "off"
	Team Mode = "team" // the player's own team; everyone, for a player without one
	All  Mode = "all"
)

// Modes are a match's now: a game may change them while it is played.
type Modes struct {
	Voice Mode `json:"voice"`
	Text  Mode `json:"text"`
}

// Errors a join answers.
var (
	ErrFull   = errors.New("comms: the match has no room for another connection")
	ErrClosed = errors.New("comms: the match has ended")
)

// Room is one match's.
type Room struct {
	share  *Share     // with the container's other rooms; nil: none
	most   func() int // who may talk at once in all of them, 0 for no limit
	api    *webrtc.API
	limits Limits
	now    func() time.Time

	mu     sync.RWMutex
	closed bool
	modes  Modes
	peers  map[string]*peer
	// voices are who talks, per channel (a team, or "" for everyone).
	voices map[string][]voice
	// sent counts a player's messages, over all their connections.
	sent map[string]*window
	last uint64 // the newest message's number
}

type voice struct {
	player string
	heard  time.Time
}

type peer struct {
	id, team string
	pc       *webrtc.PeerConnection
	out      []*slot
	text     atomic.Pointer[webrtc.DataChannel] // set once it is open
	ends     *time.Timer                        // closes the connection when its pass runs out; nil: it has none
}

// reaches is the channel p is on in a mode; false when there is none.
func (m Mode) reaches(p *peer) (string, bool) {
	switch m {
	case Team:
		return p.team, true
	case All:
		return "", true
	}
	return "", false
}

// slot is one voice a listener hears: a track whose numbers go on when the speaker behind it changes.
type slot struct {
	mid     string // the audio line's, which the player's browser knows the voice by
	mu      sync.Mutex
	track   *webrtc.TrackLocalStaticRTP
	from    *peer // a connection, not a player: one that joins again counts anew
	seq, ts shifted
}

// shifted keeps the number last sent and the shift from the speaker's own to it.
type shifted struct{ last, shift uint32 }

// Join answers a player's offer, which has one audio line to send on and Limits.Voices to hear on. A second connection
// of the player replaces the first. Text takes a data channel named "chat" of the player's (text.go). The connection ends
// after pass, unless Renew gives it longer; 0 is no end but the match's.
func (r *Room) Join(player, team, offer string, pass time.Duration) (string, error) {
	pc, err := r.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	p := &peer{id: player, team: team, pc: pc}
	fail := func(err error) (string, error) { _ = pc.Close(); return "", err }
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(err)
	}
	for i := range r.limits.Voices {
		id := "voice" + strconv.Itoa(i) // its own: a browser refuses two lines with one track
		t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, id, id)
		if err != nil {
			return fail(err)
		}
		if _, err := pc.AddTrack(t); err != nil {
			return fail(err)
		}
		p.out = append(p.out, &slot{track: t})
	}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			r.forward(p, pkt)
		}
	})
	pc.OnDataChannel(func(d *webrtc.DataChannel) { r.chat(p, d) })
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			r.drop(p)
		}
	})
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(ans); err != nil {
		return fail(err)
	}
	<-gathered // host candidates only: at once
	for _, tr := range pc.GetTransceivers() {
		for _, o := range p.out {
			if s := tr.Sender(); s != nil && s.Track() == o.track {
				o.mid = tr.Mid()
			}
		}
	}

	r.mu.Lock()
	old := r.peers[player]
	switch {
	case r.closed:
		err = ErrClosed
	case old == nil && len(r.peers) >= r.limits.Players:
		err = ErrFull
	default:
		r.peers[player] = p
		if pass > 0 {
			p.ends = time.AfterFunc(pass, func() { r.cut(p) })
		}
	}
	r.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	if old != nil {
		_ = old.pc.Close()
	}
	return pc.LocalDescription().SDP, nil
}

// Set changes who hears and reads whom from now on.
func (r *Room) Set(m Modes) {
	m = r.limits.allow(m)
	r.mu.Lock()
	defer r.mu.Unlock()
	if m.Voice != r.modes.Voice {
		clear(r.voices)
	}
	if m == r.modes {
		return
	}
	r.modes = m
	for _, q := range r.peers {
		r.write(q, heard{Type: typeModes, Modes: &m})
	}
}

// forward gives one packet of p's voice to everyone else in its channel.
func (r *Room) forward(p *peer, pkt *rtp.Packet) {
	r.mu.Lock()
	mode := r.modes.Voice
	channel, on := mode.reaches(p)
	n, ok := 0, false
	if on && r.peers[p.id] == p {
		fresh := false
		if n, fresh, ok = r.take(p, channel); fresh {
			for _, q := range r.peers {
				if c, _ := mode.reaches(q); q != p && c == channel {
					r.write(q, heard{Type: typeSpeaker, From: p.id, Voice: q.out[n].mid})
				}
			}
		}
	}
	r.mu.Unlock()
	if !ok {
		return // voice is off, or too many talk already
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, q := range r.peers {
		if c, _ := mode.reaches(q); q != p && c == channel {
			q.out[n].send(p, pkt)
		}
	}
}

// take finds the voice p talks on in channel, or a free one, which is fresh. With r.mu held.
func (r *Room) take(p *peer, channel string) (n int, fresh, ok bool) {
	now := r.now()
	vs := r.voices[channel]
	if vs == nil {
		vs = make([]voice, r.limits.Voices)
		r.voices[channel] = vs
	}
	free := -1
	for i := range vs {
		if vs[i].player == p.id {
			if !r.shares(channel, i, now) {
				return 0, false, false
			}
			vs[i].heard = now
			return i, false, true
		}
		if free < 0 && now.Sub(vs[i].heard) > r.limits.Quiet {
			free = i
		}
	}
	if free < 0 || !r.shares(channel, free, now) {
		return 0, false, false
	}
	vs[free] = voice{p.id, now}
	return free, true, true
}

// shares asks the rooms beside this one for a voice.
func (r *Room) shares(channel string, n int, now time.Time) bool {
	return r.share == nil || r.share.hear(talk{r, channel, n}, r.most(), r.limits.Quiet, now)
}

// frame is 20 ms of Opus in its 48 kHz clock: the step left between two speakers.
const frame = 960

// send writes pkt with the slot's own numbers, which never jump back when the speaker changes.
func (s *slot) send(from *peer, pkt *rtp.Packet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := pkt.Header
	if s.from != from {
		s.from = from
		s.seq.shift = s.seq.last + 1 - uint32(h.SequenceNumber)
		s.ts.shift = s.ts.last + frame - h.Timestamp
		h.Marker = true
	}
	h.SequenceNumber = uint16(uint32(h.SequenceNumber) + s.seq.shift) //nolint:gosec // wraps, as RTP's does
	h.Timestamp += s.ts.shift
	h.Extension, h.Extensions, h.CSRC = false, nil, nil
	s.seq.last, s.ts.last = uint32(h.SequenceNumber), h.Timestamp
	_ = s.track.WriteRTP(&rtp.Packet{Header: h, Payload: pkt.Payload})
}

// drop forgets p, unless a newer connection of the player took its place.
func (r *Room) drop(p *peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peers[p.id] == p {
		delete(r.peers, p.id)
	}
	if p.ends != nil {
		p.ends.Stop()
	}
}

// Renew lets a connected player's connection last for pass from now, and reports whether there is one.
func (r *Room) Renew(player string, pass time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.peers[player]
	if p == nil || (p.ends != nil && !p.ends.Stop()) {
		return false // gone, or ending now
	}
	p.ends = time.AfterFunc(pass, func() { r.cut(p) })
	return true
}

// Remove cuts a player off.
func (r *Room) Remove(player string) {
	r.mu.RLock()
	p := r.peers[player]
	r.mu.RUnlock()
	if p != nil {
		r.cut(p)
	}
}

func (r *Room) cut(p *peer) {
	r.drop(p)
	_ = p.pc.Close()
}

// Rekey tells every player to renew: the voices' keys changed.
func (r *Room) Rekey() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.peers {
		r.write(q, heard{Type: typeRenew})
	}
}

// greet tells a player whose channel just opened who has the voices now.
func (r *Room) greet(p *peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, on := r.modes.Voice.reaches(p)
	if !on || r.peers[p.id] != p {
		return
	}
	for n, v := range r.voices[c] {
		if v.player != "" && v.player != p.id {
			r.write(p, heard{Type: typeSpeaker, From: v.player, Voice: p.out[n].mid})
		}
	}
}

// Modes are the room's now.
func (r *Room) Modes() Modes {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.modes
}

// Players counts the connections.
func (r *Room) Players() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.peers)
}

// Close ends the match's voice and text.
func (r *Room) Close() {
	r.mu.Lock()
	r.closed = true
	ps := r.peers
	r.peers = map[string]*peer{}
	r.mu.Unlock()
	if r.share != nil {
		r.share.leave(r)
	}
	for _, p := range ps {
		if p.ends != nil {
			p.ends.Stop()
		}
		_ = p.pc.Close()
	}
}

// Host makes the rooms of one agent, all on its one port.
type Host struct{ api *webrtc.API }

// NewHost runs WebRTC on port. publicIP is the address players reach the node at, whose port is Port.Public.
func NewHost(port *Port, publicIP string) (*Host, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus,
		ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1;usedtx=1"}, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetLite(true) // the player reaches us, never the other way round
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEUDPMux(webrtc.NewICEUDPMux(nil, port))
	se.SetIncludeLoopbackCandidate(true)
	if publicIP != "" {
		se.SetNAT1To1IPs([]string{publicIP}, webrtc.ICECandidateTypeHost) //nolint:staticcheck // what v4.2 has for one address
	}
	return &Host{api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))}, nil
}

// Room opens a match's.
func (h *Host) Room(l Limits, m Modes) *Room { return h.Shared(l, m, nil, nil) }

// Shared opens a match's room, which shares what s has with its others: at most most() players talk at once in all of them.
func (h *Host) Shared(l Limits, m Modes, s *Share, most func() int) *Room {
	return &Room{share: s, most: most, api: h.api, limits: l, modes: l.allow(m), now: time.Now, peers: map[string]*peer{}, voices: map[string][]voice{}, sent: map[string]*window{}}
}
