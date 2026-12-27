package platform

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Lobbies, as the platform's lobby module keeps them (docs/web-sdk.md, Lobbies), at the values a game starts with. A lobby's
// match goes to the same server as the queues' matches.

const (
	lobbyOpen     = "LOBBY_STATE_OPEN"
	lobbyStarting = "LOBBY_STATE_STARTING"
	lobbyStarted  = "LOBBY_STATE_STARTED"
	lobbyClosed   = "LOBBY_STATE_CLOSED"

	accessPublic   = "ACCESS_PUBLIC"
	accessPassword = "ACCESS_PASSWORD" //nolint:gosec // an access's name
	accessPrivate  = "ACCESS_PRIVATE"

	lobbyTTL         = time.Minute
	lobbyKept        = 10 * time.Minute // once closed
	seatReserved     = 30 * time.Second
	lobbyPlayers     = 128
	lobbiesPerPlayer = 3
	lobbyInvites     = 200
	lobbyName        = 64
	lobbyMetadata    = 4096
	lobbyAttrs       = 2048
	lobbyConfig      = 16 << 10
	lobbyPassword    = 64
	lobbyTries       = 5
	lobbyFilters     = 10
	startWait        = 20 * time.Second
)

type object = map[string]jsontext.Value

type lobbyMember struct {
	PlayerID      string            `json:"playerId"`
	Confirmed     bool              `json:"confirmed,omitzero"`
	ReservedUntil time.Time         `json:"reservedUntil,omitzero"`
	Team          *int              `json:"team,omitzero"`
	Attrs         object            `json:"attrs,omitempty"`
	LatenciesMS   map[string]uint32 `json:"latenciesMs,omitempty"`
}

type matchComms struct {
	Voice string `json:"voice,omitzero"`
	Text  string `json:"text,omitzero"`
}

type lobby struct {
	LobbyID       string        `json:"lobbyId"`
	ProjectID     string        `json:"projectId"`
	Env           string        `json:"env"`
	Name          string        `json:"name,omitzero"`
	Owner         string        `json:"ownerPlayerId"`
	Access        string        `json:"access"`
	State         string        `json:"state"`
	Mode          string        `json:"mode,omitzero"`
	Region        string        `json:"region,omitzero"`
	MaxPlayers    int           `json:"maxPlayers"`
	Members       []lobbyMember `json:"members,omitempty"`
	Metadata      object        `json:"metadata,omitempty"`
	CreatedAt     time.Time     `json:"createdAt"`
	LastHeartbeat time.Time     `json:"lastHeartbeat"`
	Assignment    *assignment   `json:"assignment,omitzero"`
	Invited       []string      `json:"invited,omitempty"`
	StartError    string        `json:"startError,omitzero"`
	Comms         *matchComms   `json:"comms,omitzero"`

	password string
	tries    map[string]int
	match    *match
	closedAt time.Time
}

type lobbies []*lobby // oldest first

func (l *lobby) member(player string) *lobbyMember {
	i := slices.IndexFunc(l.Members, func(m lobbyMember) bool { return m.PlayerID == player })
	if i < 0 {
		return nil
	}
	return &l.Members[i]
}

func (l *lobby) remove(player string) {
	l.Members = slices.DeleteFunc(l.Members, func(m lobbyMember) bool { return m.PlayerID == player })
}

// seated is whether the player has a seat in the match.
func (l *lobby) seated(player string) bool { return l.match != nil && l.match.seats[player] != nil }

// full counts the players who left the lobby and still hold their seat in its match too.
func (l *lobby) full() bool {
	n := len(l.Members)
	if l.match != nil {
		for id := range l.match.seats {
			if l.member(id) == nil {
				n++
			}
		}
	}
	return n >= l.MaxPlayers
}

func (l *lobby) close(now time.Time) { l.State, l.closedAt = lobbyClosed, now }

// over is the end of its match: of one that never ran, the lobby is open again.
func (l *lobby) over(ran bool, now time.Time) {
	if ran {
		l.close(now)
		return
	}
	l.State, l.StartError, l.match = lobbyOpen, reasonNoServer, nil
	l.LastHeartbeat = now.UTC()
}

// view is the lobby as a player sees it.
func (l *lobby) view(player string) map[string]lobby {
	out := *l
	out.Members = slices.Clone(l.Members)
	for i := range out.Members {
		if out.Members[i].PlayerID != player {
			out.Members[i].LatenciesMS = nil
		}
	}
	out.Invited = slices.Clone(l.Invited)
	if l.Owner != player {
		out.Invited = nil
	}
	if (l.State == lobbyStarted || l.State == lobbyClosed) && l.seated(player) {
		out.Assignment = l.match.assignment(player)
	}
	return map[string]lobby{"lobby": out}
}

// tick ends reservations, lobbies whose owner is gone, and what was kept of closed ones.
func (ls *lobbies) tick(now time.Time) {
	*ls = slices.DeleteFunc(*ls, func(l *lobby) bool {
		l.Members = slices.DeleteFunc(l.Members, func(m lobbyMember) bool { return !m.Confirmed && now.After(m.ReservedUntil) })
		return l.State == lobbyOpen && now.Sub(l.LastHeartbeat) > lobbyTTL || l.State == lobbyClosed && now.Sub(l.closedAt) > lobbyKept
	})
}

func (ls lobbies) of(player string) (n int) {
	for _, l := range ls {
		if l.State != lobbyClosed && l.member(player) != nil {
			n++
		}
	}
	return n
}

func precondition(code, format string, a ...any) *refusal {
	return refuse(http.StatusBadRequest, code, format, a...)
}

func closed() *refusal { return precondition("lobby_closed", "the lobby is closed") }
func starting() *refusal {
	return precondition("lobby_starting", "the lobby is getting its server: try again in a moment")
}

// lobbyOf reads the lobby a call names; one the player may not know of does not exist. With p.mu held.
func (p *Platform) lobbyOf(c caller, r *http.Request, owned bool) (*lobby, *refusal) {
	l := p.lobbyByID(r)
	if l == nil || l.Access == accessPrivate && l.Owner != c.player && l.member(c.player) == nil && !l.seated(c.player) && !slices.Contains(l.Invited, c.player) {
		return nil, noLobby()
	}
	if owned && l.Owner != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "only the lobby's owner may do this")
	}
	return l, nil
}

func noLobby() *refusal { return refuse(http.StatusNotFound, "not_found", "no such lobby") }

func (p *Platform) lobbyByID(r *http.Request) *lobby {
	id := r.PathValue("lobbyId")
	i := slices.IndexFunc(p.lobbies, func(l *lobby) bool { return l.LobbyID == id })
	if i < 0 {
		return nil
	}
	return p.lobbies[i]
}

// fits refuses a JSON object that is too large.
func fits(name string, o object, most int) *refusal {
	b, err := json.Marshal(o)
	if err != nil || len(b) > most {
		return invalid("%s is a JSON object of at most %d bytes", name, most)
	}
	return nil
}

func (p *Platform) listLobbies(_ caller, r *http.Request, _ []byte) (any, *refusal) {
	q := r.URL.Query()
	filters := q["filter"]
	if len(filters) > lobbyFilters {
		return nil, invalid("at most %d filters are taken", lobbyFilters)
	}
	for _, f := range filters {
		if k, _, ok := strings.Cut(f, "="); !ok || k == "" {
			return nil, invalid("filter %q is not key=value", f)
		}
	}
	var out struct {
		Lobbies []lobby `json:"lobbies,omitempty"`
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range slices.Backward(p.lobbies) {
		if l.State != lobbyOpen || l.Access == accessPrivate || q.Get("mode") != "" && q.Get("mode") != l.Mode || q.Get("region") != "" && q.Get("region") != l.Region ||
			slices.ContainsFunc(filters, func(f string) bool { k, v, _ := strings.Cut(f, "="); return !says(l.Metadata[k], v) }) {
			continue
		}
		x := l.view("")["lobby"]
		for i := range x.Members {
			x.Members[i].Attrs = nil
		}
		out.Lobbies = append(out.Lobbies, x)
	}
	return out, nil
}

// says is whether a JSON value is the text of a filter.
func says(v jsontext.Value, text string) bool {
	switch v.Kind() {
	case '"':
		var s string
		return json.Unmarshal(v, &s) == nil && s == text
	case '0':
		a, err := strconv.ParseFloat(text, 64)
		b, berr := strconv.ParseFloat(string(v), 64)
		return err == nil && berr == nil && a == b
	case 't', 'f':
		return string(v) == text
	}
	return false
}

func (p *Platform) createLobby(c caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Name        string            `json:"name"`
		Access      string            `json:"access"`
		Password    string            `json:"password"`
		Mode        string            `json:"mode"`
		Region      string            `json:"region"`
		MaxPlayers  int               `json:"maxPlayers"`
		Metadata    object            `json:"metadata"`
		Attrs       object            `json:"attrs"`
		LatenciesMS map[string]uint32 `json:"latenciesMs"`
		Comms       *matchComms       `json:"comms"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	switch {
	case utf8.RuneCountInString(in.Name) > lobbyName || utf8.RuneCountInString(in.Mode) > lobbyName:
		return nil, invalid("name and mode have at most %d characters", lobbyName)
	case in.Access != accessPublic && in.Access != accessPrivate && in.Access != accessPassword:
		return nil, invalid("access is one of ACCESS_PUBLIC, ACCESS_PASSWORD and ACCESS_PRIVATE")
	case (in.Access == accessPassword) != (in.Password != ""):
		return nil, invalid("a lobby with ACCESS_PASSWORD needs a password, and no other takes one")
	case len(in.Password) > lobbyPassword:
		return nil, invalid("a password has at most %d bytes", lobbyPassword)
	case in.MaxPlayers < 1 || in.MaxPlayers > lobbyPlayers:
		return nil, invalid("maxPlayers is 1 to %d in this game", lobbyPlayers)
	case in.Region != "" && in.Region != Region:
		return nil, invalid("region %q is not switched on in this environment: arena dev has only %q", in.Region, Region)
	}
	if in.Comms != nil {
		for _, reach := range []string{in.Comms.Voice, in.Comms.Text} {
			if _, ok := reaches[reach]; !ok {
				return nil, invalid("comms: %q is not one of MATCH_REACH_OFF, _TEAM and _ALL", reach)
			}
		}
	}
	if no := fits("metadata", in.Metadata, lobbyMetadata); no != nil {
		return nil, no
	}
	if no := fits("attrs", in.Attrs, lobbyAttrs); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if no := p.lobbies.room(c.player); no != nil {
		return nil, no
	}
	now := time.Now().UTC()
	l := &lobby{LobbyID: newID("lby"), ProjectID: p.sessions.project, Env: Env, Name: in.Name, Owner: c.player, Access: in.Access, State: lobbyOpen, Mode: in.Mode,
		Region: in.Region, MaxPlayers: in.MaxPlayers, Metadata: in.Metadata, CreatedAt: now, LastHeartbeat: now, Comms: in.Comms, password: in.Password, tries: map[string]int{},
		Members: []lobbyMember{{PlayerID: c.player, Confirmed: true, Attrs: in.Attrs, LatenciesMS: in.LatenciesMS}}}
	p.lobbies = append(p.lobbies, l)
	return l.view(c.player), nil
}

func (ls lobbies) room(player string) *refusal {
	if n := ls.of(player); n >= lobbiesPerPlayer {
		return full("lobbies_max_per_player", "you have a seat in %d lobbies, the most a player may have", n)
	}
	return nil
}

// reaches are the words of the API for whom voice and text reach.
var reaches = map[string]comms.Mode{"": comms.Off, "MATCH_REACH_UNSPECIFIED": comms.Off, "MATCH_REACH_OFF": comms.Off, "MATCH_REACH_TEAM": comms.Team, "MATCH_REACH_ALL": comms.All}

func (p *Platform) getLobby(c caller, r *http.Request, _ []byte) (any, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, false)
	if no != nil {
		return nil, no
	}
	return l.view(c.player), nil
}

func (p *Platform) heartbeatLobby(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Metadata object `json:"metadata"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if no := fits("metadata", in.Metadata, lobbyMetadata); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, true)
	switch {
	case no != nil:
		return nil, no
	case l.State == lobbyClosed:
		return nil, closed()
	}
	l.LastHeartbeat = time.Now().UTC()
	if in.Metadata != nil {
		l.Metadata = in.Metadata
	}
	return nil, nil
}

func (p *Platform) inviteToLobby(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		PlayerIDs []string `json:"playerIds"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if len(in.PlayerIDs) == 0 || slices.ContainsFunc(in.PlayerIDs, func(id string) bool { return id == "" || len(id) > lobbyName }) {
		return nil, invalid("playerIds names the players to invite, each of at most %d characters", lobbyName)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, true)
	switch {
	case no != nil:
		return nil, no
	case l.State == lobbyClosed:
		return nil, closed()
	case l.Access != accessPrivate:
		return nil, precondition("lobby_not_private", "only a private lobby takes invites: anyone may join this one, with its password if it has one")
	}
	invited := slices.Clone(l.Invited)
	for _, id := range in.PlayerIDs {
		if !slices.Contains(invited, id) {
			invited = append(invited, id)
		}
	}
	if len(invited) > lobbyInvites {
		return nil, full("lobby_invites_max", "a lobby invites at most %d players", lobbyInvites)
	}
	l.Invited = invited
	return nil, nil
}

func (p *Platform) joinLobby(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Password    string            `json:"password"`
		Team        *int              `json:"team"`
		Attrs       object            `json:"attrs"`
		LatenciesMS map[string]uint32 `json:"latenciesMs"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if no := fits("attrs", in.Attrs, lobbyAttrs); no != nil {
		return nil, no
	}
	if in.Team != nil && *in.Team < 0 {
		return nil, invalid("team must not be negative")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.lobbyByID(r)
	if l == nil {
		return nil, noLobby()
	}
	x := lobbyMember{PlayerID: c.player, Team: in.Team, Attrs: in.Attrs, LatenciesMS: in.LatenciesMS}
	if l.member(c.player) == nil && !l.seated(c.player) && l.Owner != c.player {
		if no := l.admit(c.player, in.Password); no != nil {
			return nil, no
		}
	}
	switch {
	case l.State == lobbyClosed:
		return nil, closed()
	case l.State == lobbyStarted:
		return l.enter(x)
	case l.member(c.player) != nil:
		return l.view(c.player), nil
	case l.State == lobbyStarting:
		return nil, starting()
	case l.full():
		return nil, fullLobby()
	}
	if no := p.lobbies.room(c.player); no != nil {
		return nil, no
	}
	x.ReservedUntil = time.Now().Add(seatReserved).UTC()
	l.Members = append(l.Members, x)
	return l.view(c.player), nil
}

func fullLobby() *refusal { return precondition("lobby_full", "the lobby is full") }

// admit refuses a new player a private lobby they are not invited to, and a password lobby without its password.
func (l *lobby) admit(player, password string) *refusal {
	switch {
	case l.Access == accessPrivate && !slices.Contains(l.Invited, player):
		return refuse(http.StatusForbidden, "lobby_not_invited", "the lobby is private: its owner must invite you")
	case l.Access != accessPassword || password == l.password && l.tries[player] < lobbyTries:
		delete(l.tries, player)
		return nil
	case l.tries[player] >= lobbyTries:
		return full("lobby_password_tries", "too many tries of this lobby's password: try again later")
	case password != "":
		l.tries[player]++
	}
	return refuse(http.StatusForbidden, "lobby_password_wrong", "the lobby's password is needed, and this is not it")
}

// enter gives a player a seat in the match that runs, or the one they have there again.
func (l *lobby) enter(x lobbyMember) (any, *refusal) {
	how := lateJoin
	if l.seated(x.PlayerID) {
		how = rejoin
	} else if l.member(x.PlayerID) == nil && l.full() {
		return nil, fullLobby()
	}
	if !l.match.let(l.match.seat(x.PlayerID, x.Attrs, x.Team), how) {
		return nil, closed()
	}
	if how == lateJoin {
		x.Confirmed = true
		l.remove(x.PlayerID)
		l.Members = append(l.Members, x)
	}
	return l.view(x.PlayerID), nil
}

func (p *Platform) confirmLobbySeat(c caller, r *http.Request, body []byte) (any, *refusal) {
	if no := decode(body, &struct{}{}); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, false)
	if no != nil {
		return nil, no
	}
	x := l.member(c.player)
	switch {
	case l.State == lobbyClosed:
		return nil, closed()
	case x == nil:
		return nil, precondition("lobby_no_seat", "you have no seat in the lobby, or it was not confirmed in time: join it again")
	case x.Confirmed:
	case l.State == lobbyStarting:
		return nil, starting()
	case l.State == lobbyStarted:
		return l.enter(*x)
	}
	x.Confirmed, x.ReservedUntil = true, time.Time{}
	return l.view(c.player), nil
}

func (p *Platform) leaveLobby(c caller, r *http.Request, body []byte) (any, *refusal) {
	if no := decode(body, &struct{}{}); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, false)
	switch {
	case no != nil:
		return nil, no
	case l.State == lobbyClosed:
	case l.Owner == c.player && l.State == lobbyStarting:
		return nil, starting()
	case l.Owner == c.player:
		l.close(time.Now())
	default:
		l.remove(c.player)
	}
	return nil, nil
}

// startLobby gives the lobby's confirmed players a match, and answers once the server has it, as the platform does.
func (p *Platform) startLobby(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Config object `json:"config"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if no := fits("config", in.Config, lobbyConfig); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, no := p.lobbyOf(c, r, true)
	switch {
	case no != nil:
		return nil, no
	case l.State == lobbyClosed:
		return nil, closed()
	case l.State != lobbyOpen:
		return l.view(c.player), nil // pressed twice
	}
	if no := l.start(p.server, in.Config, time.Now()); no != nil {
		return nil, no
	}
	for end := time.Now().Add(startWait); l.State == lobbyStarting && time.Now().Before(end) && r.Context().Err() == nil; {
		p.mu.Unlock()
		time.Sleep(tickEvery)
		p.mu.Lock()
	}
	if l.State == lobbyOpen {
		return nil, noServer()
	}
	return l.view(c.player), nil
}

func noServer() *refusal {
	return refuse(http.StatusConflict, reasonNoServer, "no server is free for the match: arena dev runs one, which may be starting or playing already")
}

func (l *lobby) start(s *Server, config object, now time.Time) *refusal {
	if !slices.ContainsFunc(l.Members, func(m lobbyMember) bool { return m.Confirmed }) {
		return precondition("lobby_empty", "nobody has a confirmed seat in the lobby")
	}
	l.LastHeartbeat, l.StartError = now.UTC(), ""
	s, group := s.free()
	if s == nil {
		l.StartError = reasonNoServer
		return noServer()
	}
	var modes matchComms
	if l.Comms != nil {
		modes = *l.Comms
	}
	m := s.match("", group, comms.Modes{Voice: reaches[modes.Voice], Text: reaches[modes.Text]}, now)
	m.lobby, l.match, l.State = l, m, lobbyStarting
	mc := agentapi.MatchContext{}
	for _, x := range l.Members {
		if x.Confirmed {
			mc.Players = append(mc.Players, m.seat(x.PlayerID, x.Attrs, x.Team))
		}
	}
	if l.Mode != "" {
		mc.Mode = &l.Mode
	}
	if config != nil {
		c := make(map[string]any, len(config))
		for k, v := range config {
			c[k] = v
		}
		mc.Config = &c
	}
	m.give(mc)
	return nil
}
