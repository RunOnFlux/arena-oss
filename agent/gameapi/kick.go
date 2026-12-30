package gameapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// Kicks (arena plan P2.6 D8, T17). A kicked player's seat in one match is taken back for the rest of it: the agent refuses
// them at players/joined, in the match's voice and text and when seats are given, across its own restarts. That needs
// nothing of the game. What removes a player who is connected is the game, which is told in up to two ways:
//
//   - the match's seats (GET /v1/match/seats) carry the kick, for a game whose hello declared contract 1.6 or later: an
//     earlier one would read the entry as a player joining;
//   - the control API's kick, for a game at level 2 or more with the capabilities kick and rooms.
//
// Told means that the game was handed the entry or answered the call, not that the player is gone: players/left says that.
//
// What can go wrong: the game reads no seats or its control API hangs (KickWithin ends the wait, NoAnswer; the entry stays
// and is read when the game next asks); the agent restarts between the two (the kick is saved before anything is told); the
// same kick again finds the player kicked, adds no second entry, and tells a game that was not told yet.

const (
	// Kicked is why a kicked player is refused, by players/joined (contract 1.6) and by AddSeats.
	Kicked = "kicked"
	// CannotTell and NoAnswer are why the game was not told of a kick (agent.v1.ControlReply.Kicked).
	CannotTell = "cannot"
	NoAnswer   = "no_answer"
)

// kicksSince is the minor version of contract 1 whose games read kicks among the seats.
const kicksSince = 6

// defaultControlPort is the control API's when hello names none (agent.yaml, Hello).
const defaultControlPort = 7071

// maxControlBody bounds what is read of a control API's answer.
const maxControlBody = 1 << 20

// kick is one player's in a match.
type kick struct {
	told bool
	// heard is closed once the game was handed the kick among the match's seats.
	heard chan struct{}
}

// hearing is how the game's process can be told of a kick, and of a match's end (endmatch.go), as its hello said.
type hearing struct {
	// Seats: it reads kicks among a match's seats.
	Seats bool `json:"seats,omitempty"`
	// ControlPort is its control API's port when that takes kicks, else 0.
	ControlPort int `json:"controlPort,omitempty"`
	// End: it reads the end of a match there too. RoomsPort is its control API's port when that ends rooms, else 0.
	End       bool `json:"end,omitempty"`
	RoomsPort int  `json:"roomsPort,omitempty"`
}

// kicks and ends report whether there is any way to tell the game of a kick, and to have it end one match.
func (h hearing) kicks() bool { return h.Seats || h.ControlPort > 0 }
func (h hearing) ends() bool  { return h.End || h.RoomsPort > 0 }

// hearingOf reads how a game hears of kicks and ends from its hello.
func hearingOf(h agentapi.Hello, accepted []string) hearing {
	_, rest, _ := strings.Cut(h.Contract, ".")
	minor, _, _ := strings.Cut(rest, ".")
	n, err := strconv.Atoi(minor)
	out := hearing{Seats: err == nil && n >= kicksSince, End: slices.Contains(accepted, testkit.MatchEnd)}
	if slices.Contains(accepted, "rooms") {
		out.RoomsPort = defaultControlPort
		if h.ControlPort != nil && *h.ControlPort > 0 {
			out.RoomsPort = *h.ControlPort
		}
		if slices.Contains(accepted, "kick") {
			out.ControlPort = out.RoomsPort
		}
	}
	return out
}

// ways are those the game can be told in at the level it runs at. s.mu is held.
func (s *Slot) ways() hearing {
	switch {
	case !s.helloed || s.level < 1:
		return hearing{}
	case s.level < 2: //nolint:mnd // the control API's level
		return hearing{Seats: s.hears.Seats, End: s.hears.End}
	}
	return s.hears
}

// kicks is what the agent announces of ways. s.mu is held.
func (s *Slot) kicks() natsapi.Game_Kicks {
	switch {
	case !s.helloed && !s.level0:
		return natsapi.Game_KICKS_UNSPECIFIED
	case !s.ways().kicks():
		return natsapi.Game_KICKS_NOT_TOLD
	}
	return natsapi.Game_KICKS_TOLD
}

// Kick takes playerID's seat in a match back: from its return on the player is refused. It answers "" or why nothing was
// done: NoMatch or BadRequest. It is saved before Kick returns; TellKick then has the game remove the player.
func (s *Slot) Kick(matchID, playerID, reason string) string {
	if matchID == "" || playerID == "" {
		return BadRequest
	}
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil {
		s.mu.Unlock()
		return NoMatch
	}
	if m.kicked[playerID] != nil {
		s.mu.Unlock()
		return ""
	}
	if m.kicked == nil {
		m.kicked = map[string]*kick{}
	}
	m.kicked[playerID] = &kick{heard: make(chan struct{})}
	delete(m.joined, playerID)
	if s.ways().Seats {
		yes := true
		n := agentapi.SeatNotice{Player: agentapi.Player{PlayerId: playerID}, Kicked: &yes, At: s.cfg.Now().UTC()}
		if reason != "" {
			n.Reason = &reason
		}
		m.seats = append(m.seats, n)
		s.wake()
	}
	s.mu.Unlock()
	s.save()
	return ""
}

// kickedOut reports whether the player was kicked from the match. s.mu is held.
func (m *match) kickedOut(playerID string) bool { return m.kicked[playerID] != nil }

// KickedOut reports whether the player was kicked from a match the slot holds.
func (s *Slot) KickedOut(matchID, playerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.matches[matchID]
	return m != nil && m.kickedOut(playerID)
}

// handed marks the kicks among the seats a game was just given, and reports whether there were any. s.mu is held.
func (m *match) handed(seats []agentapi.SeatNotice) bool {
	some := false
	for _, n := range seats {
		if n.Kicked == nil || !*n.Kicked {
			continue
		}
		if k := m.kicked[n.Player.PlayerId]; k != nil && !k.told {
			k.told, some = true, true
			close(k.heard)
		}
	}
	return some
}

// TellKick has the game remove a player Kick has taken the seat of, and answers whether it was told, or why not: CannotTell
// or NoAnswer, or NoMatch when the match has ended meanwhile. It waits KickWithin at most.
func (s *Slot) TellKick(ctx context.Context, matchID, playerID, reason string) (told bool, why string) {
	s.mu.Lock()
	m, ways, secret := s.matches[matchID], s.ways(), s.secret
	if m == nil || m.kicked[playerID] == nil {
		s.mu.Unlock()
		return false, NoMatch
	}
	k := m.kicked[playerID]
	told = k.told
	s.mu.Unlock()
	switch {
	case told:
		return true, ""
	case !ways.kicks():
		return false, CannotTell
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.KickWithin)
	defer cancel()
	var called chan error
	if ways.ControlPort > 0 {
		called = make(chan error, 1)
		go func() { called <- s.controlKick(ctx, ways.ControlPort, secret, matchID, playerID, reason) }()
	}
	for {
		select {
		case <-k.heard:
			return true, ""
		case err := <-called:
			if err == nil {
				s.mu.Lock()
				k.told = true // the entry, if the game reads it too, says the same
				s.mu.Unlock()
				s.save()
				return true, ""
			}
			s.cfg.Log.Warn("the game's control API did not take a kick", "match", matchID, "err", err)
			if called = nil; !ways.Seats {
				return false, NoAnswer
			}
		case <-ctx.Done():
			return false, NoAnswer
		}
	}
}

// controlClient calls the game's control API and nothing else: no proxy, and no redirect to somewhere the slot secret is
// not for.
var controlClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: (&net.Dialer{}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// controlKick has the game's control API kick the player from the match's room.
func (s *Slot) controlKick(ctx context.Context, port int, secret, matchID, playerID, reason string) error {
	room, err := s.controlRoom(ctx, port, secret, matchID)
	if err != nil {
		return err
	}
	body := controlapi.Kick{PlayerId: playerID}
	if reason != "" {
		body.Reason = &reason
	}
	return callControl(ctx, http.MethodPost, room+"/kick", secret, body, http.StatusNoContent, nil)
}

// controlRoom is the address of the match's room in the game's control API.
func (s *Slot) controlRoom(ctx context.Context, port int, secret, matchID string) (string, error) {
	if secret == "" || s.cfg.GameHost == "" {
		return "", errors.New("the slot's secret or the game's address is not known yet")
	}
	base := "http://" + net.JoinHostPort(s.cfg.GameHost, strconv.Itoa(port)) + "/v1/rooms"
	var rooms []controlapi.Room
	if err := callControl(ctx, http.MethodGet, base, secret, nil, http.StatusOK, &rooms); err != nil {
		return "", err
	}
	i := slices.IndexFunc(rooms, func(r controlapi.Room) bool { return r.MatchId != nil && *r.MatchId == matchID })
	if i < 0 {
		return "", errors.New("no room of the game is this match's")
	}
	return base + "/" + url.PathEscape(rooms[i].RoomId), nil
}

// callControl makes one control API call and reads its answer into out.
func callControl(ctx context.Context, method, addr, secret string, in any, want int, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, addr, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s answered %s", method, req.URL.Path, resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxControlBody)).Decode(out)
}

// defaultKickWithin is Config.KickWithin's.
const defaultKickWithin = 2 * time.Second
