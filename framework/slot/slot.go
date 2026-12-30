// Package slot runs the Arena Contract at level 1 for a game server (arena plan P2.5 T01; docs/game-server.md): it says
// hello to the agent, sends heartbeats, takes matches, checks each player's seat, reports who left and how each match
// ended, and stops the process when the agent or the platform asks. It knows no player protocol: the game brings its
// own, or takes framework/transport.
//
//	s := slot.New(slot.Options{AgentURL: os.Getenv("AGENT_URL")}, game)
//	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
//	defer stop()
//	// listen for players first, then:
//	if err := s.Run(ctx); err != nil { log.Fatal(err) }
//
// A player is in a match only after Join answered without an error: the agent checks the seat, and a player whose seat
// could not be checked is refused, never let in.
package slot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/framework/transport"
)

// What the hello declares. A game that does not remove kicked players says the version before kicks, so that the platform
// knows and says so, rather than that the game was told. Every game ends one match when asked to: that is a capability of its
// own (contract 1.7), so an agent of any version reads the two apart.
const (
	contractVersion = "1.7"
	beforeKicks     = "1.5"
	matchEnd        = "match.end"
)

// The defaults of Options.
const (
	DefaultMatches       = 1
	DefaultPollWait      = 30 * time.Second
	DefaultRetryEvery    = time.Second
	DefaultJoinWait      = 5 * time.Second
	DefaultEarlyJoinWait = 3 * time.Second
	DefaultClockSkew     = time.Minute
	DefaultEndWarning    = 30 * time.Second
	DefaultShutdownWait  = 8 * time.Second
)

// Why a match ended, as match/ended carries it, when the game did not name a reason of its own.
const (
	Completed   = "completed"
	MaxDuration = "max_duration"
	Shutdown    = "server_shutdown"
	// EndedByRequest: the studio, or the game's backend, ended this one match.
	EndedByRequest = "ended_by_request"
	// Empty: nobody was in the match for as long as the platform allows, and it ended the match.
	Empty = "empty"
)

// Why a join is refused, besides the agent's own reasons (docs/player-flow.md).
const (
	NoMatch          = "no_match"
	AgentUnavailable = "agent_unavailable"
	// Kicked: the player was kicked from this match and does not come back to it.
	Kicked = "kicked"
)

// Refused is Join's error: why the player may not play.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "slot: join refused: " + r.Reason }

// Reason is what to tell a player whom Join refused.
func Reason(err error) string {
	if r := (*Refused)(nil); errors.As(err, &r) {
		return r.Reason
	}
	return "refused"
}

// Handler is the game. Its methods are called from the slot's own goroutines, one at a time for one match; a game that
// holds several matches is called for them at the same time.
type Handler interface {
	// MatchStarted gives the game a match. Players can join once it returns.
	MatchStarted(m *Match)
	// MatchEnded comes once the match is over, for any reason: tell its players, hang up on them, and drop its state.
	// The match is reported to the agent after it returns.
	MatchEnded(m *Match, reason string)
}

// SeatHandler is a Handler that wants to hear of players given a seat after the start: late joiners and players coming
// back. They join as any other; the news only lets the game show who is coming.
type SeatHandler interface {
	SeatGiven(m *Match, p agentapi.Player, rejoin bool)
}

// KickHandler is a Handler that removes a player who was kicked from a match, by the studio or its backend: tell them, hang
// up, and drop what the match has of them. The player may not be connected. The framework reports the leave once it returns,
// and lets the player in no more. A player whose Join had just been answered may not be in your state yet: have what puts
// them there look at Match.Kicked, under the same lock. reason is the words of whoever kicked them, and may be empty.
//
// The platform is told that a game without one cannot remove a connected player.
type KickHandler interface {
	PlayerKicked(m *Match, playerID, reason string)
}

// EndWarner is a Handler told that a match is about to reach its longest time, after which it is ended whatever it does.
type EndWarner interface {
	MatchEnding(m *Match, in time.Duration)
}

// Options are what a studio may change; zero values take the defaults.
type Options struct {
	// AgentURL is the agent's address, which the platform sets in AGENT_URL.
	AgentURL string
	// SDK names the server in the hello, for logs; "arena-framework/<contract>" by default.
	SDK string
	// Matches is how many matches the process holds at once, each on ports of its own: 1, or 5 with NewPerMatch. The
	// agent is told, and gives no more.
	Matches int
	// Kicks says that each match of a NewPerMatch game is a MatchKickHandler. New sees for itself that its Handler is a
	// KickHandler.
	Kicks bool
	// PollWait is how long one wait for a match lasts (30 s); RetryEvery the time between tries while the agent does
	// not answer (1 s).
	PollWait, RetryEvery time.Duration
	// JoinWait is how long a seat check may take before the player is refused (5 s); EarlyJoinWait how long a player who
	// connects before the server has the match is held (3 s).
	JoinWait, EarlyJoinWait time.Duration
	// ClockSkew is how far this machine's clock may be from the allocation's time before a match is timed from its
	// arrival instead (1 min).
	ClockSkew time.Duration
	// EndWarning is how long before a match's longest time EndWarner is told (30 s).
	EndWarning time.Duration
	// ShutdownWait is how long a stop may take to end the matches and report them (8 s): the platform kills the process
	// about 10 s after it asks.
	ShutdownWait time.Duration
	// TickMs, when set, is the game's latest tick length in milliseconds, sent with each heartbeat.
	TickMs func() float32
	// Listener serves the build's ports, for Match.Listener: set it in a game whose build gives each match several ports.
	Listener *transport.Listener
	Log      *slog.Logger
}

func def[T comparable](v *T, d T) {
	var zero T
	if *v == zero {
		*v = d
	}
}

// Slot is the game server's side of the contract.
type Slot struct {
	o     Options
	h     Handler
	agent *agentapi.ClientWithResponses

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced when the fields below change
	matches  map[string]*Match
	ending   map[string]bool // over, but match/ended is not answered yet: heartbeats still list them
	draining bool
	leaving  bool               // the agent asked for a restart, or a match's end said to exit
	stopAsk  context.CancelFunc // ends the call that waits for a match
}

// New prepares a slot; Run starts it.
func New(o Options, h Handler) *Slot {
	def(&o.SDK, "arena-framework/"+contractVersion)
	def(&o.Matches, DefaultMatches)
	def(&o.PollWait, DefaultPollWait)
	def(&o.RetryEvery, DefaultRetryEvery)
	def(&o.JoinWait, DefaultJoinWait)
	def(&o.EarlyJoinWait, DefaultEarlyJoinWait)
	def(&o.ClockSkew, DefaultClockSkew)
	def(&o.EndWarning, DefaultEndWarning)
	def(&o.ShutdownWait, DefaultShutdownWait)
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if _, each := h.(perMatch); !each {
		_, o.Kicks = h.(KickHandler)
	}
	return &Slot{o: o, h: h, changed: make(chan struct{}), matches: map[string]*Match{}, ending: map[string]bool{}}
}

// Match is one match the slot holds.
type Match struct {
	agentapi.MatchContext
	s *Slot
	h MatchHandler // with NewPerMatch
	// base outlives the match's players: calls about it are made under it.
	base context.Context //nolint:containedctx // the slot's, ended when its process stops

	once    sync.Once
	over    chan struct{}
	reason  string
	results map[string]any

	mu      sync.Mutex
	players map[string]bool
	kicked  map[string]bool // who does not come back
	soFar   map[string]any  // SetResults
	lefts   sync.WaitGroup  // players/left calls under way: the match is reported ended after them
	// taken are the ports Listener took for the match; portsGone, that they were given back.
	taken     map[int]*transport.Port
	portsGone bool
}

// End ends the match, with a reason and what the game wants kept of it; the first call counts. An empty reason is
// Completed.
func (m *Match) End(reason string, results map[string]any) {
	m.once.Do(func() {
		def(&reason, Completed)
		m.reason, m.results = reason, results
		close(m.over)
	})
}

// SetResults keeps what the game wants kept of the match so far, for an end that is not the game's own: the longest
// time reached, the match ended from outside, or the server stopped. The results of End, if any, count instead. MatchEnded
// may still call it.
func (m *Match) SetResults(results map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.soFar = results
}

// Done is closed once the match is over.
func (m *Match) Done() <-chan struct{} { return m.over }

// Players are the IDs of those in the match now, sorted.
func (m *Match) Players() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.players))
}

// Leave says a player is gone. A player who joined again on a new connection has not left: do not call it for the old
// one. The call to the agent is made in the background; once the match is over none is needed. A kicked player is reported
// as Kicked, whatever reason says.
func (m *Match) Leave(playerID, reason string) {
	def(&reason, "disconnected")
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.players[playerID] {
		return
	}
	delete(m.players, playerID)
	if m.kicked[playerID] {
		reason = Kicked
	}
	select {
	case <-m.over:
		return
	default:
	}
	m.lefts.Go(func() {
		ctx, cancel := context.WithTimeout(m.base, m.s.o.JoinWait)
		defer cancel()
		if _, err := m.s.agent.PlayerLeftWithResponse(ctx, agentapi.PlayerLeft{MatchId: m.MatchId, PlayerId: playerID, Reason: &reason}); err != nil {
			m.s.o.Log.Warn("players/left was not sent", "match", m.MatchId, "err", err)
		}
	})
}

// Kicked reports whether the player was kicked from the match (KickHandler).
func (m *Match) Kicked(playerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kicked[playerID]
}

// kick has the game remove a kicked player, and reports them gone.
func (m *Match) kick(playerID, reason string) {
	m.mu.Lock()
	if m.kicked == nil {
		m.kicked = map[string]bool{}
	}
	m.kicked[playerID] = true
	m.mu.Unlock()
	if h, ok := m.s.h.(KickHandler); ok {
		h.PlayerKicked(m, playerID, reason)
	}
	m.Leave(playerID, Kicked)
}

// Reach is whom something of a player's reaches in a match: nobody, their own team (everyone, for a player without one),
// or everyone.
type Reach = agentapi.Reach

// The reaches.
const (
	Off  = agentapi.ReachOff
	Team = agentapi.ReachTeam
	All  = agentapi.ReachAll
)

// Comms changes whom the players' voice and text reach from now on (contract 1.5), such as the team only during a round and
// everyone after it. Until then it is what the match's queue, lobby or allocation says. The game must have Voice or Chat
// enabled, or that one stays off.
func (m *Match) Comms(ctx context.Context, voice, text Reach) error {
	r, err := m.s.agent.SetMatchCommsWithResponse(ctx, agentapi.MatchComms{MatchId: m.MatchId, Voice: voice, Text: text})
	if err == nil && r.StatusCode() != http.StatusNoContent {
		err = fmt.Errorf("slot: match/comms: %s", r.Status())
	}
	return err
}

// Join asks the agent whether the player's seat is good and puts the player in the match. Its error is a *Refused with
// the reason to tell the player.
func (s *Slot) Join(ctx context.Context, matchID, playerID, seat string) (*Match, error) {
	m := s.await(ctx, matchID)
	if m == nil {
		return nil, &Refused{NoMatch}
	}
	ctx, cancel := context.WithTimeout(ctx, s.o.JoinWait)
	defer cancel()
	resp, err := s.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: matchID, PlayerId: playerID, Seat: seat})
	switch {
	case err != nil || resp.JSON200 == nil:
		s.o.Log.Warn("a seat could not be checked: the player is refused", "match", matchID, "err", err)
		return nil, &Refused{AgentUnavailable}
	case !resp.JSON200.Ok:
		reason := "refused"
		if resp.JSON200.Reason != nil {
			reason = *resp.JSON200.Reason
		}
		return nil, &Refused{reason}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.over: // it ended meanwhile
		return nil, &Refused{NoMatch}
	default:
	}
	if m.kicked[playerID] { // meanwhile too
		return nil, &Refused{Kicked}
	}
	m.players[playerID] = true
	return m, nil
}

// await is the match by its ID, waited for a moment when the player came before it.
func (s *Slot) await(ctx context.Context, id string) *Match {
	t := time.NewTimer(s.o.EarlyJoinWait)
	defer t.Stop()
	for {
		s.mu.Lock()
		m, over, ch := s.matches[id], s.ending[id], s.changed
		s.mu.Unlock()
		if m != nil || over {
			return m
		}
		select {
		case <-ch:
		case <-t.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// change edits the slot's state and wakes those who wait on it.
func (s *Slot) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	if s.leaving && s.stopAsk != nil { // else the process would stay for the rest of the wait
		s.stopAsk()
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// Run plays matches until the agent asks the process to exit, or ctx ends (SIGTERM); every match held is then ended and
// reported first. After nil, exit with code 0: the platform reads another code as a crash. It returns an error only when
// the server can't work at all: no agent address, or an agent of another contract.
func (s *Slot) Run(ctx context.Context) error {
	if s.o.AgentURL == "" {
		return errors.New("slot: no agent address: the platform sets it in AGENT_URL")
	}
	client := &http.Client{Transport: retrying{next: http.DefaultTransport, every: s.o.RetryEvery}}
	var err error
	if s.agent, err = agentapi.NewClientWithResponses(strings.TrimSuffix(s.o.AgentURL, "/")+"/v1", agentapi.WithHTTPClient(client)); err != nil {
		return err
	}
	// Calls about matches outlive ctx by ShutdownWait, so a stopped server still reports them.
	base, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() {
		s.mu.Lock()
		held := slices.Collect(maps.Values(s.matches))
		s.mu.Unlock()
		for _, m := range held {
			m.End(Shutdown, nil)
		}
		time.AfterFunc(s.o.ShutdownWait, cancel)
	})()

	reply, err := s.hello(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	go s.heartbeats(base, time.Duration(reply.HeartbeatMs)*time.Millisecond)
	if _, err := s.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil && ctx.Err() == nil {
		return fmt.Errorf("slot: ready: %w", err)
	}
	s.o.Log.Info("ready for matches", "level", reply.Level)

	var playing sync.WaitGroup
	defer playing.Wait()
	for s.free(ctx) {
		m := s.take(ctx, base)
		if m == nil {
			continue
		}
		playing.Go(func() { s.play(m) })
	}
	return nil
}

// free waits until the slot may take one more match; false once it must stop.
func (s *Slot) free(ctx context.Context) bool {
	for {
		s.mu.Lock()
		held, draining, leaving, ch := len(s.matches)+len(s.ending), s.draining, s.leaving, s.changed
		s.mu.Unlock()
		switch {
		case ctx.Err() != nil || leaving:
			return false
		case !draining && held < s.o.Matches:
			return true
		}
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
}

// hello declares level 1; the agent may start after the game, so it is waited for.
func (s *Slot) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	contract := beforeKicks
	if s.o.Kicks {
		contract = contractVersion
	}
	for {
		resp, err := s.agent.HelloWithResponse(ctx, agentapi.Hello{Contract: contract, Level: 1, Sdk: &s.o.SDK, Matches: &s.o.Matches,
			Capabilities: &[]string{matchEnd}})
		switch {
		case err != nil:
			return nil, err // ctx ended: an unreachable agent is retried below this call
		case resp.JSON200 != nil:
			return resp.JSON200, nil
		case resp.StatusCode() == http.StatusConflict:
			return nil, errors.New("slot: the agent does not take contract " + contract)
		case resp.StatusCode() < http.StatusInternalServerError:
			return nil, fmt.Errorf("slot: hello: %s", resp.Status())
		}
		if err := sleep(ctx, s.o.RetryEvery); err != nil {
			return nil, err
		}
	}
}

// heartbeats lists the matches held every interval, on their own goroutine so a busy game can't hold them up, and keeps
// the agent's flags. Each has one interval to be answered; a lost one is not sent again.
func (s *Slot) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hb := agentapi.Heartbeat{Matches: []agentapi.MatchLoad{}} // the list is required, even empty
		s.mu.Lock()
		for id, m := range s.matches {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: id, Players: len(m.Players())})
		}
		for id := range s.ending {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: id})
		}
		s.mu.Unlock()
		if s.o.TickMs != nil {
			ms := s.o.TickMs()
			hb.TickMs = &ms
		}
		call, cancel := context.WithTimeout(ctx, every)
		resp, err := s.agent.HeartbeatWithResponse(call, hb)
		cancel()
		if err != nil || resp.JSON200 == nil {
			if ctx.Err() == nil {
				s.o.Log.Warn("the agent did not answer a heartbeat", "err", err)
			}
			continue
		}
		s.change(func() {
			s.draining = resp.JSON200.Drain
			s.leaving = s.leaving || resp.JSON200.Restart
		})
	}
}

// take waits once for a match and confirms it; nil when none came.
func (s *Slot) take(ctx, base context.Context) *Match {
	wait := int(s.o.PollWait.Seconds())
	ask, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	s.stopAsk = stop
	leaving := s.leaving
	s.mu.Unlock()
	if leaving {
		return nil
	}
	resp, err := s.agent.GetAllocationWithResponse(ask, &agentapi.GetAllocationParams{Wait: &wait})
	if err != nil {
		return nil // ctx ended, or the process is to exit
	}
	if resp.JSON200 == nil {
		if resp.StatusCode() != http.StatusNoContent {
			s.o.Log.Warn("asking for a match", "answer", resp.Status())
			_ = sleep(ctx, s.o.RetryEvery)
		}
		return nil
	}
	s.mu.Lock()
	draining := s.draining
	s.mu.Unlock()
	if draining { // it was sent as the drain began
		return nil
	}
	m := &Match{MatchContext: *resp.JSON200, s: s, base: base, over: make(chan struct{}), players: map[string]bool{}}
	s.h.MatchStarted(m)
	s.change(func() { s.matches[m.MatchId] = m })
	id := m.MatchId
	if r, err := s.agent.ReadyWithResponse(base, agentapi.Ready{MatchId: &id}); err != nil || r.StatusCode() >= http.StatusBadRequest {
		s.o.Log.Warn("a match was not confirmed: it is dropped", "match", id, "err", err)
		m.End("not_confirmed", nil)
	}
	if ctx.Err() != nil { // the stop came between the two: it did not see this match
		m.End(Shutdown, nil)
	}
	s.o.Log.Info("match started", "match", id, "players", len(m.MatchContext.Players))
	return m
}

// play waits for the match's end, tells the game and the agent, and keeps what the agent says to do next.
func (s *Slot) play(m *Match) {
	seats, stop := context.WithCancel(m.base)
	defer stop()
	go s.seats(seats, m)
	// A match ends no later than maxDurationS after its allocation, by the control plane's clock; from its arrival when
	// the two clocks are too far apart to compare.
	from := m.AllocatedAt
	if off := time.Since(from); off > s.o.ClockSkew || off < -s.o.ClockSkew {
		s.o.Log.Warn("this machine's clock is off: the match is timed from its arrival", "match", m.MatchId, "by", off)
		from = time.Now()
	}
	end := from.Add(time.Duration(m.MaxDurationS) * time.Second)
	last := time.NewTimer(time.Until(end))
	defer last.Stop()
	if h, ok := s.h.(EndWarner); ok {
		if in := time.Until(end) - s.o.EndWarning; in > 0 {
			defer time.AfterFunc(in, func() { h.MatchEnding(m, s.o.EndWarning) }).Stop()
		}
	}
	select {
	case <-m.over:
	case <-last.C:
		m.End(MaxDuration, nil)
	}
	<-m.over // End was called: reason and results are set

	s.change(func() { delete(s.matches, m.MatchId); s.ending[m.MatchId] = true })
	s.h.MatchEnded(m, m.reason)
	m.releasePorts()
	m.mu.Lock() // no Leave adds a call after this
	results := m.results
	if results == nil {
		results = m.soFar
	}
	m.mu.Unlock()
	m.lefts.Wait()
	durationS := int(time.Since(from).Seconds())
	body := agentapi.MatchEnded{MatchId: m.MatchId, Reason: m.reason, DurationS: &durationS}
	if results != nil {
		body.Results = &results
	}
	next := agentapi.Reset
	resp, err := s.agent.MatchEndedWithResponse(m.base, body)
	switch {
	case err != nil:
		s.o.Log.Error("a match's end was not reported", "match", m.MatchId, "err", err)
	case resp.JSON200 == nil:
		s.o.Log.Error("a match's end was refused", "match", m.MatchId, "answer", resp.Status())
	default:
		next = resp.JSON200.Next
	}
	s.o.Log.Info("match ended", "match", m.MatchId, "reason", m.reason, "next", next)
	s.change(func() {
		delete(s.ending, m.MatchId)
		s.leaving = s.leaving || next != agentapi.Reset
	})
}

// seats reads the seats given after the start until the match is over, and passes them on to a game that wants them, and
// the players kicked from it, and ends the match when it is ended from outside. It reads them for every game: FluxArena's
// build check expects it. An agent before contract 1.2 has none.
func (s *Slot) seats(ctx context.Context, m *Match) {
	h, _ := s.h.(SeatHandler)
	after, wait := 0, int(s.o.PollWait.Seconds())
	for ctx.Err() == nil {
		resp, err := s.agent.GetSeatsWithResponse(ctx, &agentapi.GetSeatsParams{MatchId: m.MatchId, After: &after, Wait: &wait})
		switch {
		case err != nil:
			return
		case resp.StatusCode() == http.StatusNotFound:
			// The agent has ended the match. An agent that has lost it says the same, and one from before 1.2 knows no such call:
			// players who are in it play on.
			if e := resp.JSON404; e != nil && e.Error.Code == NoMatch && ctx.Err() == nil && len(m.Players()) == 0 {
				m.End(Empty, nil)
			}
			return
		case resp.StatusCode() == http.StatusNoContent:
			continue
		case resp.JSON200 == nil:
			_ = sleep(ctx, s.o.RetryEvery)
			continue
		}
		for _, x := range resp.JSON200.Seats {
			if x.Kicked != nil && *x.Kicked {
				reason := ""
				if x.Reason != nil {
					reason = *x.Reason
				}
				m.kick(x.Player.PlayerId, reason)
				continue
			}
			if h != nil {
				h.SeatGiven(m, x.Player, x.Rejoin)
			}
		}
		if e := resp.JSON200.End; e != nil {
			def(&e.Reason, EndedByRequest)
			m.End(e.Reason, nil)
			return
		}
		after = resp.JSON200.Next
	}
}

// retrying sends a call to the agent again while it does not reach it (refused, reset, cut off before its answer),
// until its context ends: the agent's container may restart while the game plays. Heartbeats are not sent again.
type retrying struct {
	next  http.RoundTripper
	every time.Duration
}

func (t retrying) RoundTrip(r *http.Request) (*http.Response, error) {
	for {
		resp, err := t.next.RoundTrip(r)
		if err == nil || r.Context().Err() != nil || strings.HasSuffix(r.URL.Path, "/heartbeat") {
			return resp, err
		}
		again := r.Clone(r.Context())
		if r.Body != nil && r.Body != http.NoBody {
			if r.GetBody == nil {
				return resp, err
			}
			body, berr := r.GetBody()
			if berr != nil {
				return resp, err
			}
			again.Body = body
		}
		r = again
		if serr := sleep(r.Context(), t.every); serr != nil {
			return nil, serr
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
