package platform

import (
	"encoding/json/jsontext"
	"net/http"
	"slices"
	"time"
)

// A ticket's states (docs/player-flow.md). VOTING never comes here.
const (
	searching    = "TICKET_STATE_SEARCHING"
	matchFound   = "TICKET_STATE_MATCH_FOUND"
	hostAssigned = "TICKET_STATE_HOST_ASSIGNED"
	cancelled    = "TICKET_STATE_CANCELLED"
	failed       = "TICKET_STATE_FAILED"
)

// How a ticket joined a match that ran already.
const (
	lateJoin = "late_join"
	rejoin   = "rejoin"
)

// Why a ticket failed, or went back to its queue.
const (
	reasonExpired  = "expired"
	reasonNoServer = "no_ready_server"
)

// ticket is a ticket as the API answers it: its JSON leaves out what is empty, as the platform's does.
type ticket struct {
	TicketID   string            `json:"ticketId"`
	ProjectID  string            `json:"projectId"`
	Env        string            `json:"env"`
	Queue      string            `json:"queue"`
	Players    []ticketPlayer    `json:"players"`
	State      string            `json:"state"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
	MatchID    string            `json:"matchId,omitzero"`
	Assignment *assignment       `json:"assignment,omitzero"`
	Reason     string            `json:"reason,omitzero"`
	Requeued   bool              `json:"requeued,omitzero"`
	Options    map[string]string `json:"options,omitempty"`
	Joined     string            `json:"joined,omitzero"`
}

type ticketPlayer struct {
	PlayerID    string                    `json:"playerId"`
	Attrs       map[string]jsontext.Value `json:"attrs,omitempty"`
	LatenciesMS map[string]uint32         `json:"latenciesMs,omitempty"`
	Options     map[string]optionChoice   `json:"options,omitempty"`
}

type optionChoice struct {
	Values []string `json:"values"`
}

// assignment is where a match runs, with the seats of one ticket.
type assignment struct {
	MatchID    string         `json:"matchId"`
	Region     string         `json:"region"`
	SlotID     string         `json:"slotId"`
	Transports []transport    `json:"transports,omitempty"`
	Ports      []assignedPort `json:"ports"`
	Seats      []assignedSeat `json:"seats"`
	ExpiresAt  time.Time      `json:"expiresAt"`
}

type transport struct {
	Type       string `json:"type"`
	Host       string `json:"host,omitzero"`
	Port       int    `json:"port,omitzero"`
	URL        string `json:"url,omitzero"`
	CertSHA256 string `json:"certSha256,omitzero"`
}

type assignedPort struct {
	Name          string      `json:"name"`
	Host          string      `json:"host"`
	Port          int         `json:"port"`
	ContainerPort int         `json:"containerPort"`
	Protocol      string      `json:"protocol,omitzero"`
	Transports    []transport `json:"transports,omitempty"`
}

type assignedSeat struct {
	PlayerID  string `json:"playerId"`
	JoinToken string `json:"joinToken"`
}

func (t *ticket) player() string { return t.Players[0].PlayerID }

func (t *ticket) open() bool { return t.State == searching || t.State == matchFound }

// turn is the ticket's new state.
func (t *ticket) turn(state, reason string, now time.Time) {
	t.State, t.Reason, t.UpdatedAt = state, reason, now.UTC()
}

// back puts a ticket back in its queue: no server took its match.
func (t *ticket) back(reason string, now time.Time) {
	t.turn(searching, reason, now)
	t.Requeued, t.MatchID, t.Options = true, "", nil
}

func (p *Platform) createTicket(c caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Queue   string         `json:"queue"`
		Players []ticketPlayer `json:"players"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	switch {
	case in.Queue == "":
		return nil, invalid("queue is required")
	case len(in.Players) == 0:
		return nil, invalid("players are required")
	}
	seen := map[string]bool{}
	for _, pl := range in.Players {
		if pl.PlayerID == "" || seen[pl.PlayerID] {
			return nil, invalid("every player needs an ID of their own")
		}
		seen[pl.PlayerID] = true
	}
	switch {
	case in.Players[0].PlayerID != c.player:
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player queues as itself: the first player must be the caller")
	case len(in.Players) > 1:
		return nil, notPlayed("parties, a ticket with several players")
	}
	for name, choice := range in.Players[0].Options {
		if len(choice.Values) == 0 {
			return nil, refuse(http.StatusBadRequest, "option_not_allowed", "option %s: name at least one value, or leave the option out", name)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, id := range p.order {
		if t := p.tickets[id]; t.open() && t.player() == c.player {
			return nil, refuse(http.StatusTooManyRequests, "tickets_max_per_player", "player %s already has 1 open tickets, the most a player may have", c.player)
		}
	}
	t := &ticket{TicketID: newID("tkt"), ProjectID: p.sessions.project, Env: Env, Queue: in.Queue, Players: in.Players,
		State: searching, CreatedAt: now.UTC(), UpdatedAt: now.UTC()}
	p.tickets[t.TicketID] = t
	p.order = append(p.order, t.TicketID)
	p.rejoin(t, now)
	return p.shown(t), nil
}

// shown is a copy of a ticket, since the matchmaking goes on.
func (p *Platform) shown(t *ticket) map[string]ticket { return map[string]ticket{"ticket": *t} }

// own is the caller's ticket. Another's is answered as one that does not exist.
func (p *Platform) own(c caller, id string) (*ticket, *refusal) {
	t := p.tickets[id]
	if t == nil || t.player() != c.player {
		return nil, refuse(http.StatusNotFound, "not_found", "no ticket %s", id)
	}
	return t, nil
}

func (p *Platform) getTicket(c caller, r *http.Request, _ []byte) (any, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, no := p.own(c, r.PathValue("ticketId"))
	if no != nil {
		return nil, no
	}
	return p.shown(t), nil
}

func (p *Platform) cancelTicket(c caller, r *http.Request, _ []byte) (any, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, no := p.own(c, r.PathValue("ticketId"))
	switch {
	case no != nil:
		return nil, no
	case t.State == hostAssigned || t.State == failed:
		return nil, refuse(http.StatusBadRequest, "failed_precondition", "ticket %s is %s", t.TicketID, t.State)
	case t.State != cancelled:
		t.turn(cancelled, t.Reason, time.Now())
	}
	return nil, nil
}

// vote answers as the platform does for a ticket whose match has no vote, which is every ticket here.
func (p *Platform) vote(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		PlayerID string `json:"playerId"`
		Option   string `json:"option"`
		Value    string `json:"value"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t, no := p.own(c, r.PathValue("ticketId"))
	switch {
	case no != nil:
		return nil, no
	case in.PlayerID != "" && in.PlayerID != c.player:
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player votes as itself")
	}
	return nil, refuse(http.StatusBadRequest, "vote_closed", "ticket %s is %s, not VOTING: arena dev plays no votes, try them on staging", t.TicketID, t.State)
}

// searching are the tickets that wait in a queue, oldest first; in any queue for "".
func (p *Platform) searching(queue string) []*ticket {
	var out []*ticket
	for _, id := range p.order {
		if t := p.tickets[id]; t.State == searching && (queue == "" || t.Queue == queue) {
			out = append(out, t)
		}
	}
	return out
}

// tick moves everything that waits.
func (p *Platform) tick(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire(now)
	p.overdue(now)
	p.late(now)
	p.lobbies.tick(now)
	var queues []string
	for _, t := range p.searching("") {
		if !slices.Contains(queues, t.Queue) {
			queues = append(queues, t.Queue)
		}
	}
	for _, q := range queues {
		p.form(q, now)
	}
}

// expire fails the tickets that waited too long, and forgets those that ended long ago.
func (p *Platform) expire(now time.Time) {
	p.order = slices.DeleteFunc(p.order, func(id string) bool {
		t := p.tickets[id]
		switch {
		case t.State == searching && now.Sub(t.CreatedAt) >= p.c.TicketTTL:
			reason := reasonExpired
			if t.Requeued {
				reason = t.Reason
			}
			t.turn(failed, reason, now)
		case !t.open() && now.Sub(t.UpdatedAt) >= keepEnded:
			delete(p.tickets, id)
			return true
		}
		return false
	})
}

// form makes new matches of a queue's tickets, first come first served.
func (p *Platform) form(queue string, now time.Time) {
	for waiting := p.searching(queue); len(waiting) > 0; {
		n := 0
		switch {
		case len(waiting) >= p.c.Players:
			n = p.c.Players
		case p.c.MinPlayers > 0 && len(waiting) >= p.c.MinPlayers && now.Sub(waiting[0].CreatedAt) >= p.c.StartAfter:
			n = len(waiting)
		default:
			return
		}
		s, ports := p.server.free()
		if s == nil {
			for _, t := range waiting[:n] {
				if t.Reason != reasonNoServer {
					t.back(reasonNoServer, now)
				}
			}
			return
		}
		s.place(queue, waiting[:n], ports, now)
		waiting = waiting[n:]
	}
}

// late gives waiting players the free seats of the matches that run, the oldest match first.
func (p *Platform) late(now time.Time) {
	if !p.c.LateJoin {
		return
	}
	for _, m := range p.running() {
		for _, t := range p.searching(m.queue) {
			if m.seats[t.player()] == nil && (p.c.MaxPlayers == 0 || len(m.seats) < p.c.MaxPlayers) {
				m.add(t, lateJoin, now)
			}
		}
	}
}

// rejoin gives a new ticket's player their own seat back, in a match of the queue that runs, unless they left it too long
// ago.
func (p *Platform) rejoin(t *ticket, now time.Time) {
	for _, m := range p.running() {
		s := m.seats[t.player()]
		if m.queue == t.Queue && s != nil && (s.leftAt.IsZero() || now.Sub(s.leftAt) <= rejoinWindow) {
			m.add(t, rejoin, now)
			return
		}
	}
}

// running are the matches the server confirmed and has not ended, oldest first.
func (p *Platform) running() []*match {
	var out []*match
	for _, m := range p.matches {
		if m.confirmed {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b *match) int { return a.at.Compare(b.at) })
	return out
}
