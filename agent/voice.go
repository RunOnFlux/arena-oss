package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/beacon"
	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// The voice and text of the slot's matches (arena plan P2.4 voice D1, D12), on the beacon's port. A match has none until
// allocator asks for a player's on slot.<id>.comms: its room opens then, with what the request says of it, and ends with it.

// Why a comms request is refused, beside gameapi's NoMatch and BadRequest.
const (
	commsNotSeated   = "not_seated"
	commsOff         = "off"
	commsFull        = "full"
	commsBadOffer    = "bad_offer"
	commsUnavailable = "unavailable"
)

// voice is the agent's rooms, by match.
type voice struct {
	mu     sync.Mutex
	port   *comms.Port // nil without a beacon
	host   *comms.Host // made for the first room
	public uint16      // the port players reach port at, as fleet says; 0: none
	rooms  map[string]room
}

// room is a match's, and the container that plays it.
type room struct {
	*comms.Room
	of *unit
}

// at takes the port players reach the agent at from the slot config. It does not change while a slot lives.
func (v *voice) at(public uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.public = uint16(public) //nolint:gosec // a port
}

// serve reads the beacon's port until ctx ends.
func (v *voice) serve(ctx context.Context, b *beacon.Beacon) {
	p := comms.NewPort(b.Conn(), b.Answer)
	v.mu.Lock()
	v.port, v.rooms = p, map[string]room{}
	v.mu.Unlock()
	go func() { _ = p.Serve() }()
	go func() {
		<-ctx.Done()
		v.mu.Lock()
		rooms := v.rooms
		v.rooms = map[string]room{}
		v.port = nil
		v.mu.Unlock()
		for _, r := range rooms {
			r.Close()
		}
		_ = p.Close()
	}()
}

func (v *voice) room(match string) *comms.Room {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.rooms[match].Room
}

// open is the match's room, made with m and l when it has none; ErrFull when u has as many as it may.
func (v *voice) open(match string, m comms.Modes, l comms.Limits, u *unit) (*comms.Room, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r := v.rooms[match].Room; r != nil {
		return r, nil
	}
	if v.port == nil || v.public == 0 {
		return nil, errors.New("no beacon port that players reach")
	}
	if most := u.a.settings().commsRooms; most > 0 {
		n := 0
		for _, r := range v.rooms {
			if r.of == u {
				n++
			}
		}
		if n >= most {
			return nil, comms.ErrFull
		}
	}
	if v.host == nil {
		v.port.Public(v.public)
		h, err := comms.NewHost(v.port, u.a.cfg.NodeIP)
		if err != nil {
			return nil, err
		}
		v.host = h
	}
	r := v.host.Shared(l, m, &u.talk, func() int { return u.a.settings().commsVoices })
	v.rooms[match] = room{r, u}
	return r, nil
}

// end closes the match's room.
func (v *voice) end(match string) {
	v.mu.Lock()
	r := v.rooms[match].Room
	delete(v.rooms, match)
	v.mu.Unlock()
	if r != nil {
		go r.Close() // not in the way of the event that ended the match
	}
}

// leave closes every room of a container whose game leaves. Its matches have ended and their rooms with them; none is left
// to the next game for a reason nobody thought of.
func (v *voice) leave(u *unit) {
	v.mu.Lock()
	var rs []*comms.Room
	for id, r := range v.rooms {
		if r.of == u {
			rs = append(rs, r.Room)
			delete(v.rooms, id)
		}
	}
	v.mu.Unlock()
	for _, r := range rs {
		r.Close()
	}
}

// event ends a match's room with the match, and a player's connection when they leave the game.
func (v *voice) event(e *natsapi.MatchEvent) {
	switch {
	case e.GetEnded() != nil, e.GetFailed() != nil:
		v.end(e.GetMatchId())
	case e.GetLeft() != nil:
		if r := v.room(e.GetMatchId()); r != nil {
			go r.Remove(e.GetLeft().GetPlayerId())
		}
	}
}

// kick ends a kicked player's connection. They get no other: the slot refuses their token (commsJoin).
func (v *voice) kick(match, player string) {
	if r := v.room(match); r != nil {
		r.Remove(player)
	}
}

// told changes a match's room as its game says, if it is open; a room opened later asks the slot (commsJoin).
func (v *voice) told(c agentapi.MatchComms) {
	if r := v.room(c.MatchId); r != nil {
		r.Set(comms.Modes{Voice: comms.Mode(c.Voice), Text: comms.Mode(c.Text)}) // the same words
	}
}

// comms answers a CommsRequest.
func (a *Agent) comms(msg *nats.Msg) {
	var req natsapi.CommsRequest
	rep := &natsapi.CommsReply{Reason: gameapi.BadRequest}
	if err := proto.Unmarshal(msg.Data, &req); err == nil && req.GetMatchId() != "" {
		rep = a.commsReply(&req)
	}
	if rep.GetReason() != "" {
		a.logOf(a.holding(req.GetMatchId())).Info("voice and text", "match", req.GetMatchId(), "refused", rep.GetReason())
	}
	a.respond(msg, rep)
}

func (a *Agent) commsReply(req *natsapi.CommsRequest) *natsapi.CommsReply {
	id := req.GetMatchId()
	refused := func(reason string) *natsapi.CommsReply { return &natsapi.CommsReply{Reason: reason} }
	r := a.voice.room(id)
	switch do := req.GetAction().(type) {
	case *natsapi.CommsRequest_Join_:
		return a.commsJoin(id, do.Join)
	case *natsapi.CommsRequest_Renew_:
		if r == nil || !r.Renew(do.Renew.GetPlayerId(), time.Until(do.Renew.GetUntil().AsTime())) {
			return refused(commsNotSeated)
		}
	case *natsapi.CommsRequest_Remove_:
		if r != nil {
			r.Remove(do.Remove.GetPlayerId())
		}
	case *natsapi.CommsRequest_Modes:
		if r != nil {
			r.Set(modesOf(do.Modes))
		}
		return &natsapi.CommsReply{Modes: do.Modes}
	case *natsapi.CommsRequest_Rekey_:
		if r != nil {
			r.Rekey()
		}
	default:
		return refused(gameapi.BadRequest)
	}
	return &natsapi.CommsReply{}
}

func (a *Agent) commsJoin(match string, j *natsapi.CommsRequest_Join) *natsapi.CommsReply {
	refused := func(reason string) *natsapi.CommsReply { return &natsapi.CommsReply{Reason: reason} }
	pass := time.Until(j.GetUntil().AsTime())
	if j.GetPlayerId() == "" || j.GetOffer() == "" || j.GetUntil() == nil || pass <= 0 {
		return refused(gameapi.BadRequest)
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.RequestTimeout)
	defer cancel()
	team, reason := "", gameapi.NoMatch
	var in *unit
	for _, u := range a.units {
		if team, reason = u.slot.Seated(ctx, match, j.GetPlayerId(), j.GetSeat()); reason != gameapi.NoMatch {
			in = u
			break
		}
	}
	switch reason {
	case "":
	case gameapi.NoMatch:
		return refused(reason)
	default:
		return refused(commsNotSeated)
	}
	modes := modesOf(j.GetModes())
	if r := a.voice.room(match); r != nil {
		modes = r.Modes()
	} else if c := in.slot.Comms(match); c != nil {
		modes = comms.Modes{Voice: comms.Mode(c.Voice), Text: comms.Mode(c.Text)}
	}
	if modes.Voice == comms.Off && modes.Text == comms.Off {
		return refused(commsOff)
	}
	r, err := a.voice.open(match, modes, commsLimits(j.GetLimits()), in)
	if errors.Is(err, comms.ErrFull) {
		return refused(commsFull)
	}
	if err != nil {
		a.logOf(in).Warn("voice and text", "match", match, "err", err)
		return refused(commsUnavailable)
	}
	if !in.slot.Holds(match) { // it ended meanwhile, perhaps before its room was there to close
		a.voice.end(match)
		return refused(gameapi.NoMatch)
	}
	answer, err := r.Join(j.GetPlayerId(), team, j.GetOffer(), pass)
	switch {
	case errors.Is(err, comms.ErrFull):
		return refused(commsFull)
	case errors.Is(err, comms.ErrClosed):
		return refused(gameapi.NoMatch)
	case err != nil:
		a.logOf(in).Debug("a player's offer", "match", match, "err", err)
		return refused(commsBadOffer)
	}
	if in.slot.KickedOut(match, j.GetPlayerId()) { // while they joined
		r.Remove(j.GetPlayerId())
		return refused(commsNotSeated)
	}
	a.logOf(in).Info("voice and text joined", slog.String("match", match), slog.Int("players", r.Players()))
	return &natsapi.CommsReply{Answer: answer, Modes: protoModes(r.Modes())}
}

func modeOf(m natsapi.CommsModes_Mode) comms.Mode {
	switch m {
	case natsapi.CommsModes_MODE_TEAM:
		return comms.Team
	case natsapi.CommsModes_MODE_ALL:
		return comms.All
	}
	return comms.Off
}

func modesOf(m *natsapi.CommsModes) comms.Modes {
	return comms.Modes{Voice: modeOf(m.GetVoice()), Text: modeOf(m.GetText())}
}

func protoModes(m comms.Modes) *natsapi.CommsModes {
	of := map[comms.Mode]natsapi.CommsModes_Mode{comms.Off: natsapi.CommsModes_MODE_OFF, comms.Team: natsapi.CommsModes_MODE_TEAM,
		comms.All: natsapi.CommsModes_MODE_ALL}
	return &natsapi.CommsModes{Voice: of[m.Voice], Text: of[m.Text]}
}

func commsLimits(l *natsapi.CommsLimits) comms.Limits {
	out := comms.Limits{Players: int(l.GetPlayers()), Voices: int(l.GetVoices()), Quiet: l.GetQuiet().AsDuration(),
		TextBytes: int(l.GetTextBytes()), Texts: int(l.GetTexts()), TextEvery: l.GetTextsEvery().AsDuration(), TextQueue: int(l.GetTextQueueBytes()),
		Filter: comms.Filter{Words: make(map[string]bool, len(l.GetWords())), Links: l.GetLinks(), Refuse: l.GetRefuse()}}
	for _, w := range l.GetWords() {
		out.Filter.Words[w] = true
	}
	return out
}
