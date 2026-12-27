package platform

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// ServerConfig is the game's server a Platform gives matches to.
type ServerConfig struct {
	// DataDir is the server's volume: the agent writes .arena/ there.
	DataDir string
	// Ports are the ports the server listens on, MatchPorts what each match gets of them, in groups in this order.
	// As on the platform, a match's only port is named game whatever its name here.
	Ports      []int
	MatchPorts []Port
	// Matches is how many matches it plays at once. A server whose hello says fewer gets fewer; one that says nothing
	// gets this many if Given, and else 1, as a build on the platform that says nothing.
	Matches int
	Given   bool
	// Ways are how players connect, in the order they try them.
	Ways []Way
	// MaxMatch is the longest a match may run (30 min).
	MaxMatch time.Duration
}

// Server is one run of the game's server, from its start to its end: its agent and the matches it holds.
type Server struct {
	p      *Platform
	c      ServerConfig
	id     string
	agent  *mockagent.Agent
	groups []*match // by group of ports: the match on it, or nil
	limit  int
	hello  bool
	ready  bool
	why    string // it is being stopped
	broken chan string
}

// match is one match, from its forming to its end.
type match struct {
	s         *Server
	id, queue string
	group     int
	at        time.Time
	expires   time.Time
	options   map[string]string
	seats     map[string]*seat
	confirmed bool
	voice     matchVoice
	lobby     *lobby // that started it, or nil: a queue's
}

type seat struct {
	token  string
	leftAt time.Time // when the game last said the player left
}

const (
	seatKey     = "arena-dev"
	heartbeatMs = 5000
)

// Serve makes the agent for a server about to start, and gives matches to that server once it is ready. The server before
// it must be closed.
func (p *Platform) Serve(c ServerConfig) (*Server, error) {
	if len(c.MatchPorts) == 0 {
		c.MatchPorts = []Port{{Protocol: "both"}}
	}
	if len(c.MatchPorts) == 1 {
		c.MatchPorts = []Port{{Name: "game", Protocol: c.MatchPorts[0].Protocol}}
	}
	if c.MaxMatch == 0 {
		c.MaxMatch = DefaultMaxMatch
	}
	if c.Matches < 1 || len(c.Ports) != c.Matches*len(c.MatchPorts) {
		return nil, fmt.Errorf("%d ports for %d matches of %d each", len(c.Ports), c.Matches, len(c.MatchPorts))
	}
	s := &Server{p: p, c: c, id: newID("slot"), groups: make([]*match, c.Matches), broken: make(chan string, 1)}
	public := make([]agentapi.PortMapping, len(c.Ports))
	for i, n := range c.Ports {
		public[i] = agentapi.PortMapping{ContainerPort: n, Port: n}
	}
	var err error
	s.agent, err = mockagent.New(mockagent.Config{SlotID: s.id, DataDir: c.DataDir, HeartbeatMs: heartbeatMs, On: s.on, VerifySeat: s.verify,
		Slot: &agentapi.Slot{SlotId: s.id, Region: Region, PublicPorts: public}})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.server != nil {
		return nil, errors.New("the server before is not closed")
	}
	p.server = s
	return s, nil
}

// Handler serves the agent API, which the server finds at AGENT_URL.
func (s *Server) Handler() http.Handler { return s.agent.Handler() }

// Broken tells why the server must be started again though it runs: it took a match and did not confirm it, or did not
// end one.
func (s *Server) Broken() <-chan string { return s.broken }

func (s *Server) breaks(why string) {
	select {
	case s.broken <- why:
	default:
	}
}

// SaidHello is whether the server has said hello.
func (s *Server) SaidHello() bool {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	return s.hello
}

// Drain gives the server no more matches: it is about to be stopped, for this reason, and so are the matches that it ends
// itself as it stops.
func (s *Server) Drain(reason string) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.ready, s.why = false, reason
}

// Close takes the server away: its process has ended. The matches on it are over, for this reason, and tickets whose match
// it never confirmed go back to their queue.
func (s *Server) Close(reason string) {
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.server != s {
		return
	}
	p.server = nil
	now := time.Now()
	for _, m := range s.groups {
		switch {
		case m == nil:
		case m.confirmed:
			m.end(reason, nil, true, now)
		default:
			m.drop(now)
		}
	}
}

// free is the server and a group of its ports with no match, while it takes one more.
func (s *Server) free() (*Server, int) {
	if s == nil || !s.ready {
		return nil, 0
	}
	held, group := 0, -1
	for i, m := range s.groups {
		if m != nil {
			held++
		} else if group < 0 {
			group = i
		}
	}
	if group < 0 || held >= s.limit {
		return nil, 0
	}
	return s, group
}

// on hears what the game does.
func (s *Server) on(o mockagent.Observations) {
	p, now := s.p, time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.server != s {
		return
	}
	for _, h := range o.Hellos {
		s.hello, s.limit = true, s.c.Matches
		switch {
		case o.Level == 0:
			s.limit = 0 // such a server says nothing of its matches: arena dev can't follow them
		case h.Body.Matches != nil:
			s.limit = min(s.limit, *h.Body.Matches)
		case !s.c.Given:
			s.limit = 1
		}
		p.c.On(Event{Type: Hello, Level: o.Level, Matches: s.limit})
	}
	for _, r := range o.Readies {
		if r.Body.MatchId == nil {
			if s.hello && !s.ready {
				s.ready = true
				p.c.On(Event{Type: Ready, Matches: s.limit})
			}
		} else if m := s.holds(*r.Body.MatchId); m != nil && !m.confirmed {
			m.confirm(now)
		}
	}
	for _, j := range o.Joins {
		r := j.Body.Request
		if j.Body.Verdict.Ok {
			if m := s.holds(r.MatchId); m != nil && m.seats[r.PlayerId] != nil {
				m.seats[r.PlayerId].leftAt = time.Time{}
			}
			p.c.On(Event{Type: Joined, MatchID: r.MatchId, Players: []string{r.PlayerId}})
		} else {
			p.c.On(Event{Type: Turned, MatchID: r.MatchId, Players: []string{r.PlayerId}, Reason: *j.Body.Verdict.Reason})
		}
	}
	for _, l := range o.Lefts {
		if m := s.holds(l.Body.MatchId); m != nil && m.seats[l.Body.PlayerId] != nil {
			m.seats[l.Body.PlayerId].leftAt = now
			m.voiceLeft(l.Body.PlayerId, value(l.Body.Reason))
		}
		p.c.On(Event{Type: Left, MatchID: l.Body.MatchId, Players: []string{l.Body.PlayerId}, Reason: value(l.Body.Reason)})
	}
	for _, c := range o.Comms {
		if m := s.holds(c.Body.MatchId); m != nil {
			m.voiceTold(comms.Modes{Voice: comms.Mode(c.Body.Voice), Text: comms.Mode(c.Body.Text)}) // the same words
		}
	}
	for _, e := range o.Ended {
		if m := s.holds(e.Body.MatchId); m != nil {
			reason := e.Body.Reason
			if s.why != "" && reason == stopping {
				reason = s.why
			}
			m.end(reason, value(e.Body.Results), badEnds[e.Body.Reason], now)
		}
	}
	if len(o.Logs) > 0 {
		lines := make([]string, len(o.Logs))
		for i, l := range o.Logs {
			b, _ := json.Marshal(l) // it came as JSON
			lines[i] = string(b)
		}
		p.c.On(Event{Type: Logged, Lines: lines})
	}
}

// stopping is why a server ends its matches when it is asked to stop.
const stopping = "server_shutdown"

// badEnds are the ends that are not the game's own.
var badEnds = map[string]bool{"crashed": true, "max_duration": true, stopping: true}

func value[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func (s *Server) holds(id string) *match {
	if m := s.p.matches[id]; m != nil && m.s == s {
		return m
	}
	return nil
}

// verify checks a join token as a slot's agent does.
func (s *Server) verify(matchID, playerID, token string) agentapi.JoinVerdict {
	_, err := jointoken.Verify(token, func(kid string) (json.RawMessage, bool) { return s.p.jwk, kid == seatKey },
		jointoken.Want{Slot: s.id, Match: matchID, Player: playerID, Now: time.Now()})
	if no := (*jointoken.Refused)(nil); errors.As(err, &no) {
		return agentapi.JoinVerdict{Reason: &no.Reason}
	}
	return agentapi.JoinVerdict{Ok: err == nil}
}

// place gives the server a match of the tickets.
func (s *Server) place(queue string, ts []*ticket, group int, now time.Time) {
	m := s.match(queue, group, comms.Modes{Voice: s.p.c.Voice, Text: s.p.c.Text}, now)
	var players []agentapi.Player
	for _, t := range ts {
		// An option is what the first player who chose it takes first.
		for name, choice := range t.Players[0].Options {
			if _, decided := m.options[name]; !decided {
				m.options[name] = choice.Values[0]
			}
		}
		players = append(players, m.seat(t.player(), t.Players[0].Attrs, nil))
	}
	for _, t := range ts {
		t.turn(matchFound, t.Reason, now)
		t.MatchID, t.Options = m.id, m.options
	}
	mc := agentapi.MatchContext{Players: players}
	if v, ok := m.options["mode"]; ok {
		mc.Mode = &v
	}
	if v, ok := m.options["map"]; ok {
		mc.Map = &v
	}
	late := map[string]any{"enabled": s.p.c.LateJoin}
	if s.p.c.LateJoin && s.p.c.MaxPlayers > 0 {
		late["max_players"] = s.p.c.MaxPlayers
	}
	mc.Config = &map[string]any{"arena": map[string]any{"queue": queue, "version": 0, "options": m.options,
		"policy": map[string]any{"late_join": late, "rejoin": map[string]any{"window_s": rejoinWindow.Seconds()}}}}
	m.give(mc)
}

// match is a new match on a group of the server's ports.
func (s *Server) match(queue string, group int, modes comms.Modes, now time.Time) *match {
	m := &match{s: s, voice: matchVoice{modes: modes}, id: newID("m"), queue: queue, group: group, at: now, expires: now.Add(s.c.MaxMatch),
		options: map[string]string{}, seats: map[string]*seat{}}
	s.groups[group], s.p.matches[m.id] = m, m
	return m
}

// give hands the match to the game's server, with who plays and what in mc.
func (m *match) give(mc agentapi.MatchContext) {
	s := m.s
	ports := m.ports()
	names := make([]agentapi.MatchPort, len(ports))
	for i, n := range ports {
		names[i] = agentapi.MatchPort{Name: s.c.MatchPorts[i].Name, Port: n, ContainerPort: n, Protocol: agentapi.MatchPortProtocol(s.c.MatchPorts[i].Protocol)}
	}
	region := Region
	mc.MatchId, mc.MatchToken, mc.Region, mc.Port, mc.ContainerPort, mc.Ports = m.id, newID("dev"), &region, ports[0], ports[0], &names
	mc.AllocatedAt, mc.MaxDurationS = m.at.UTC(), int(s.c.MaxMatch/time.Second)
	players := make([]string, len(mc.Players))
	for i, pl := range mc.Players {
		players[i] = pl.PlayerId
	}
	s.p.c.On(Event{Type: Formed, MatchID: m.id, Queue: m.queue, Players: players})
	if _, err := s.agent.Allocate(mc); err != nil {
		// The server has the match all the same, through GET /v1/allocation: only match.json was not written.
		s.p.c.On(Event{Type: Logged, Lines: []string{"arena dev: match.json was not written: " + err.Error()}})
	}
}

func (m *match) ports() []int {
	n := len(m.s.c.MatchPorts)
	return m.s.c.Ports[m.group*n : (m.group+1)*n]
}

// seat gives a player a seat, or a new token for the one they have.
func (m *match) seat(id string, a map[string]jsontext.Value, team *int) agentapi.Player {
	if m.seats[id] == nil {
		m.seats[id] = &seat{}
	}
	token, err := jointoken.Sign(m.s.p.seats, seatKey, jointoken.Claims{Issuer: jointoken.Issuer, Slot: m.s.id, Player: id, Match: m.id,
		IssuedAt: time.Now().Unix(), Expires: m.expires.Unix()})
	if err != nil {
		panic(err) // a good key signs
	}
	m.seats[id].token = token
	pl := agentapi.Player{PlayerId: id, Seat: token, Team: team}
	if len(a) > 0 {
		attrs := make(map[string]any, len(a))
		for k, v := range a {
			attrs[k] = json.RawMessage(v)
		}
		pl.Attrs = &attrs
	}
	return pl
}

// add seats a ticket's player in the match while it runs.
func (m *match) add(t *ticket, how string, now time.Time) {
	if !m.let(m.seat(t.player(), t.Players[0].Attrs, nil), how) {
		return // it is ending
	}
	t.MatchID, t.Options, t.Joined = m.id, m.options, how
	m.assign(t, now)
}

// let tells the match's server of a player who comes while it runs, or back; false when the match is ending.
func (m *match) let(pl agentapi.Player, how string) bool {
	if err := m.s.agent.AddSeats(m.id, []agentapi.Player{pl}, how == rejoin); err != nil {
		return false
	}
	m.s.p.c.On(Event{Type: Formed, MatchID: m.id, Queue: m.queue, Players: []string{pl.PlayerId}, How: how})
	return true
}

// confirm is the server's word that it has the match.
func (m *match) confirm(now time.Time) {
	m.confirmed = true
	for _, t := range m.tickets() {
		m.assign(t, now)
	}
	if m.lobby != nil {
		m.lobby.State = lobbyStarted
	}
}

// tickets are those that wait for the match's server.
func (m *match) tickets() []*ticket {
	var out []*ticket
	for _, t := range m.s.p.tickets {
		if t.State == matchFound && t.MatchID == m.id {
			out = append(out, t)
		}
	}
	return out
}

// assign tells a ticket where its match is.
func (m *match) assign(t *ticket, now time.Time) {
	t.turn(hostAssigned, t.Reason, now) // why it was requeued stays, as on the platform
	t.Assignment = m.assignment(t.player())
}

// assignment is where the match is, with one player's seat.
func (m *match) assignment(player string) *assignment {
	a := &assignment{MatchID: m.id, Region: Region, SlotID: m.s.id, ExpiresAt: m.expires.UTC(),
		Seats: []assignedSeat{{PlayerID: player, JoinToken: m.seats[player].token}}}
	for i, n := range m.ports() {
		port := m.s.c.MatchPorts[i]
		p := assignedPort{Name: port.Name, Host: loopback, Port: n, ContainerPort: n}
		if len(m.s.c.MatchPorts) > 1 { // the platform tells players the protocols of several ports, and not of one
			p.Protocol = port.Protocol
		}
		for _, w := range m.s.c.Ways {
			if i == 0 || port.carries(w) { // the first port has them all, as on the platform
				p.Transports = append(p.Transports, m.s.way(w, n))
			}
		}
		a.Ports = append(a.Ports, p)
	}
	a.Transports = a.Ports[0].Transports
	return a
}

// loopback is where the server's players connect. It is an address, as a node's is, and not a name.
const loopback = "127.0.0.1"

func (s *Server) way(w Way, port int) transport {
	at := net.JoinHostPort(loopback, strconv.Itoa(port))
	switch w.Type {
	case "webtransport":
		return transport{Type: w.Type, URL: "https://" + at + w.Path, CertSHA256: s.agent.CertSHA256()}
	case "ws":
		return transport{Type: w.Type, URL: "ws://" + at + w.Path}
	case "tcp-tls":
		return transport{Type: w.Type, Host: loopback, Port: port, CertSHA256: s.agent.CertSHA256()}
	}
	return transport{Type: w.Type, Host: loopback, Port: port}
}

// end is the match's end.
func (m *match) end(reason string, results map[string]any, bad bool, now time.Time) {
	m.forget()
	if !m.confirmed { // ended before it was confirmed: its players had no server
		for _, t := range m.tickets() {
			t.back(reasonNoServer, now)
		}
	}
	if m.lobby != nil {
		m.lobby.over(m.confirmed, now)
	}
	if results != nil && m.confirmed {
		if why := m.s.p.boards.apply(m.id, results, m.seats, now); why != "" {
			m.s.p.c.On(Event{Type: Logged, Lines: []string{"arena dev: the results of match " + m.id + " count on no leaderboard: " + why + " (docs/game-server.md, Results)"}})
		}
	}
	m.s.p.c.On(Event{Type: Ended, MatchID: m.id, Queue: m.queue, Reason: reason, Results: results, Bad: bad, DurationS: int(now.Sub(m.at) / time.Second)})
}

// drop takes back a match its server never confirmed.
func (m *match) drop(now time.Time) { m.end(reasonNoServer, nil, true, now) }

func (m *match) forget() {
	delete(m.s.p.matches, m.id)
	m.voiceEnds()
	m.s.groups[m.group] = nil
}

// overdue gives up on a server that did not confirm a match, or did not end one at its longest time.
func (p *Platform) overdue(now time.Time) {
	if p.server == nil {
		return
	}
	for _, m := range p.server.groups {
		switch {
		case m == nil:
		case !m.confirmed && now.Sub(m.at) >= p.c.ConfirmWait:
			p.server.ready = false
			p.server.breaks(fmt.Sprintf("it did not confirm match %s within %s: a server takes a match with GET /v1/allocation and answers POST /v1/ready with its matchId", m.id, p.c.ConfirmWait))
			m.drop(now)
		case m.confirmed && now.Sub(m.expires) >= overdueAfter:
			p.server.ready = false
			p.server.breaks(fmt.Sprintf("match %s has run past its longest time, %s, and it did not end it (POST /v1/match/ended)", m.id, p.server.c.MaxMatch))
			m.end("max_duration", nil, true, now)
		}
	}
}
