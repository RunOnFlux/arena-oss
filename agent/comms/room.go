// Package comms carries a match's voice and text between its players, beside the game (arena plan P2.4 voice): one
// WebRTC connection a player, Opus forwarded and never mixed or decoded, and a data channel for text. A match has none
// until its room asks for it.
//
// A listener has a fixed number of voices it can hear at once (Limits.Voices). Whoever starts to talk takes a free one,
// so nobody's connection is renegotiated when a player joins, and a match's traffic has a ceiling.
package comms

import (
	"errors"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Limits are a room's, from the platform's settings.
type Limits struct {
	Players int           // connections in one match
	Voices  int           // who may talk at once in one channel
	Quiet   time.Duration // how long after a voice's last packet another may take its place
}

// Errors a join answers.
var (
	ErrFull   = errors.New("comms: the match has no room for another connection")
	ErrClosed = errors.New("comms: the match has ended")
)

// Room is one match's.
type Room struct {
	api    *webrtc.API
	limits Limits
	now    func() time.Time

	mu     sync.RWMutex
	closed bool
	peers  map[string]*peer
	// voices are who talks, per channel (a team, or "" for everyone).
	voices map[string][]voice
}

type voice struct {
	player string
	heard  time.Time
}

type peer struct {
	id, channel string
	pc          *webrtc.PeerConnection
	out         []*slot
}

// slot is one voice a listener hears: a track whose numbers go on when the speaker behind it changes.
type slot struct {
	mu      sync.Mutex
	track   *webrtc.TrackLocalStaticRTP
	from    *peer // a connection, not a player: one that joins again counts anew
	seq, ts shifted
}

// shifted keeps the number last sent and the shift from the speaker's own to it.
type shifted struct{ last, shift uint32 }

// Join answers a player's offer, which has one audio line to send on and Limits.Voices to hear on. A second connection
// of the player replaces the first.
func (r *Room) Join(player, channel, offer string) (string, error) {
	pc, err := r.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	p := &peer{id: player, channel: channel, pc: pc}
	fail := func(err error) (string, error) { _ = pc.Close(); return "", err }
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(err)
	}
	for range r.limits.Voices {
		t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "voice", "arena")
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

	r.mu.Lock()
	old := r.peers[player]
	switch {
	case r.closed:
		err = ErrClosed
	case old == nil && len(r.peers) >= r.limits.Players:
		err = ErrFull
	default:
		r.peers[player] = p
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

// forward gives one packet of p's voice to everyone else in its channel.
func (r *Room) forward(p *peer, pkt *rtp.Packet) {
	r.mu.Lock()
	n, ok := r.take(p)
	r.mu.Unlock()
	if !ok {
		return // too many talk already
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, q := range r.peers {
		if q != p && q.channel == p.channel {
			q.out[n].send(p, pkt)
		}
	}
}

// take finds the voice p talks on, or a free one. With r.mu held.
func (r *Room) take(p *peer) (int, bool) {
	now := r.now()
	vs := r.voices[p.channel]
	if vs == nil {
		vs = make([]voice, r.limits.Voices)
		r.voices[p.channel] = vs
	}
	free := -1
	for i := range vs {
		if vs[i].player == p.id {
			vs[i].heard = now
			return i, true
		}
		if free < 0 && now.Sub(vs[i].heard) > r.limits.Quiet {
			free = i
		}
	}
	if free < 0 {
		return 0, false
	}
	vs[free] = voice{p.id, now}
	return free, true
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
}

// Remove cuts a player off.
func (r *Room) Remove(player string) {
	r.mu.RLock()
	p := r.peers[player]
	r.mu.RUnlock()
	if p != nil {
		r.drop(p)
		_ = p.pc.Close()
	}
}

// Close ends the match's voice.
func (r *Room) Close() {
	r.mu.Lock()
	r.closed = true
	ps := r.peers
	r.peers = map[string]*peer{}
	r.mu.Unlock()
	for _, p := range ps {
		_ = p.pc.Close()
	}
}

// Host makes the rooms of one agent, all on its one port.
type Host struct{ api *webrtc.API }

// NewHost runs WebRTC on port. publicIP is the address players reach the node at.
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
func (h *Host) Room(l Limits) *Room {
	return &Room{api: h.api, limits: l, now: time.Now, peers: map[string]*peer{}, voices: map[string][]voice{}}
}
