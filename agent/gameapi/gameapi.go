// Package gameapi is the agent's side of the game server contract (arena plan P1.2 T04; FluxArena Architecture ›
// The agent, steps 3 and 5–8): it serves the agent API to the game, hands it matches through the long-poll and
// .arena/match.json, checks joining players' seats, watches heartbeats, and runs a level 0 game through files and
// port probes. What it learns about matches it reports as agent.v1.MatchEvent values, which the agent publishes on
// slot.<id>.match.
package gameapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// Port is one match port: players reach Container at Public.
type Port struct{ Public, Container int }

// Config configures a Slot. Zero values take the defaults named on each field; the tunable ones are the defaults of
// settings that fleet sends in the slot config and Apply puts in force (arena plan P1.2 D5, D27).
type Config struct {
	SlotID string
	// DataDir is the game's volume as the agent sees it (/game in a slot); .arena/ is made there.
	DataDir string
	// StateDir, when set, is the agent's own volume (/var/lib/agent), where it keeps the matches it holds so that it
	// re-adopts them after a restart (state.go); empty keeps nothing.
	StateDir string
	// GameHost is where the game container answers (GAME_HOST, fluxgame_<app>); level 0 readiness probes it.
	GameHost string
	// Ports are the slot's match ports.
	Ports []Port
	// HeartbeatEvery is the interval the hello reply asks for (default 5 s).
	HeartbeatEvery time.Duration
	// Watchdog is how long a game holding a match may go without a heartbeat (default 15 s, three heartbeats).
	Watchdog time.Duration
	// ConfirmWithin is how long the game has to confirm a match (default 30 s).
	ConfirmWithin time.Duration
	// HelloWithin is how long after the agent starts a game may say hello; without one it runs at level 0
	// (default 60 s; Architecture › Game server contract, Versioning).
	HelloWithin time.Duration
	// MaxWait caps a long-poll (default 30 s).
	MaxWait time.Duration
	// ProbeEvery is the wait between level 0 checks and port probes (default 1 s); ProbeTimeout bounds one probe
	// (default 300 ms).
	ProbeEvery, ProbeTimeout time.Duration
	// KickWithin is how long the game has to hear of a kicked player (default 2 s).
	KickWithin time.Duration
	// EndWithin is how long the game has to end a match it was asked to end (default 30 s; endmatch.go).
	EndWithin time.Duration
	// EventsPerSecond caps POST /v1/events (default 100).
	EventsPerSecond int
	// LogDir and DumpDir are GAME_LOG_DIR and GAME_DUMP_DIR, relative to the volume (default logs and crash).
	LogDir, DumpDir string
	// LogBytesPerMinute caps the log bytes sent per minute per match (default 1 MiB), LogLineBytes a line (8 KiB),
	// LogMaxFiles the files followed (32); LogFlush is how often the logs are read and sent (1 s).
	LogBytesPerMinute, LogLineBytes, LogMaxFiles int
	LogFlush                                     time.Duration
	// DumpScan is how often crash dumps are looked for (10 s); DumpHashMax the largest hashed (256 MiB).
	DumpScan    time.Duration
	DumpHashMax int64
	// ExpiryMargin is the time a match may need beyond the build's maximum before the term ends (15 min).
	ExpiryMargin time.Duration
	// Keys returns the join-token key named kid, asking allocator again for one it does not have.
	Keys func(ctx context.Context, kid string) (json.RawMessage, bool)
	// Events receives every match event; Changed is called whenever what the agent announces changes.
	Events  func(*natsapi.MatchEvent)
	Changed func()
	// Logs receives each batch of log lines and crash dumps, for slot.<id>.logs.
	Logs func(*natsapi.LogBatch)
	// Restart has the launcher of a runtime image start the game again, unless its process has ended since: a level 0 game
	// there reads no restart file (exit.go). Nil on an image's slot.
	Restart func(since time.Time)
	// Comms is told when the game changes whom a match's voice and text reach.
	Comms func(agentapi.MatchComms)
	Now   func() time.Time
	Log   *slog.Logger
}

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.HeartbeatEvery, 5*time.Second)
	def(&c.Watchdog, 15*time.Second)
	def(&c.ConfirmWithin, 30*time.Second)
	def(&c.HelloWithin, time.Minute)
	def(&c.MaxWait, 30*time.Second)
	def(&c.ProbeEvery, time.Second)
	def(&c.ProbeTimeout, 300*time.Millisecond)
	def(&c.LogFlush, time.Second)
	def(&c.DumpScan, 10*time.Second)
	def(&c.ExpiryMargin, 15*time.Minute)
	def(&c.KickWithin, defaultKickWithin)
	def(&c.EndWithin, 30*time.Second)
	num := func(n *int, v int) {
		if *n == 0 {
			*n = v
		}
	}
	num(&c.EventsPerSecond, 100)
	num(&c.LogBytesPerMinute, 1<<20)
	num(&c.LogLineBytes, 8<<10)
	num(&c.LogMaxFiles, 32)
	if c.DumpHashMax == 0 {
		c.DumpHashMax = 256 << 20
	}
	if c.LogDir == "" {
		c.LogDir = "logs"
	}
	if c.DumpDir == "" {
		c.DumpDir = "crash"
	}
	if c.Logs == nil {
		c.Logs = func(*natsapi.LogBatch) {}
	}
	if c.Keys == nil {
		c.Keys = func(context.Context, string) (json.RawMessage, bool) { return nil, false }
	}
	if c.Events == nil {
		c.Events = func(*natsapi.MatchEvent) {}
	}
	if c.Restart == nil {
		c.Restart = func(time.Time) {}
	}
	if c.Changed == nil {
		c.Changed = func() {}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// The reasons Allocate refuses a match (agent.v1.AllocateReply).
const (
	NotReady   = "not_ready"
	Draining   = "draining"
	PortBusy   = "port_busy"
	NoConfig   = "no_config"
	Duplicate  = "duplicate"
	BadRequest = "bad_request"
	// TermEnding: the match could outlast the slot's term; Cancelling: fleet marked the slot for cancellation
	// (Architecture › The agent, step 11).
	TermEnding = "term_ending"
	Cancelling = "cancelling"
	// Full: the slot holds as many matches as it may at once (limit; arena plan P2.11 D3, D4).
	Full = "full"
)

// match is a match the slot holds, from allocation to its end.
type match struct {
	ctx       agentapi.MatchContext
	confirmed bool
	taken     bool // the game took it through GET /v1/allocation
	players   int
	timer     *time.Timer // fails the match when it is not confirmed in time; nil when taken back confirmed
	restored  bool        // taken back after a restart; the game's first heartbeat has not listed it yet (state.go)
	// seats are the seats given in the match after its allocation, in order (contract 1.2, GET /v1/match/seats).
	seats []agentapi.SeatNotice
	// comms are whom the match's voice and text reach, once its game said so (contract 1.5).
	comms *agentapi.MatchComms
	// joined are the players whose seats were checked and whom the game has not reported as left.
	joined map[string]bool
	// kicked are the players kicked from it, who do not come back to it (kick.go).
	kicked map[string]*kick
	// ending is the request to end it, nil for none (endmatch.go).
	ending *ending
	// confirmedAt is when the game confirmed it, and emptySince since when nobody is in it, zero while somebody is (empty.go).
	confirmedAt, emptySince time.Time
}

// Slot is the game's side of one slot.
type Slot struct {
	cfg     Config
	handler http.Handler
	started time.Time
	root    *os.Root // the game's volume; see volume.go

	logs *logs // the game's logs and crash dumps; see logs.go

	saveMu sync.Mutex // orders the writes of the state file (state.go)

	mu       sync.Mutex
	tun      tunables            // the settings in force
	sc       *natsapi.SlotConfig // nil until fleet sent it, or the one saved before a restart until fleet sends it
	applied  bool                // fleet sent the slot config since the agent started: the slot may take matches
	uid, gid int                 // the game's user, who owns .arena/
	helloed  bool                // a game process said hello
	level    int                 // the level accepted at the last hello
	// gameMatches is the most matches the game said it runs at once in its last hello (contract 1.3); 0 when it did not.
	gameMatches int
	hears       hearing // how the last hello's game hears of kicks and ends (kick.go)
	secret      string  // the slot secret in .arena/, which the control API is called with; empty until it was written
	level0      bool    // no hello came in time: the game runs at level 0
	gameReady   bool    // the game can take a match: ready at level 1+, its ports or ready file at level 0
	awaitExit   bool    // level 0: a match ended; the game exits before it is ready again
	matches     map[string]*match
	// counted and checked: in this tenancy the game has counted a player in a match, and had a seat checked. dropping are the
	// matches the agent ended, as empty or on request, that its heartbeat still lists (empty.go, endmatch.go).
	counted, checked bool
	dropping         map[string]*match
	// helloedAt is when the last process said hello, and awaitFrom since when a level 0 game's exit is waited for.
	helloedAt, awaitFrom time.Time
	pending              []agentapi.MatchContext // allocations the game has not taken through GET /v1/allocation
	offered              chan struct{}           // closed and replaced when an allocation is queued
	seated               chan struct{}           // closed and replaced when a seat is given in a held match, or a match ends
	seq                  int64
	drain                bool
	restart              bool // asked the game to exit with code 0 after its matches
	lastBeat             time.Time
	tripped              bool // the watchdog fired for the current silence
	events               []time.Time
	saver                saver
	// restoredAt is when matches were taken back after a restart, which the watchdog counts from; adopting is true
	// until the game's first heartbeat since then (state.go).
	restoredAt time.Time
	adopting   bool
	// testing holds the slot not Ready while its test-node check runs or after it failed (arena plan P2.2 D3, T05):
	// the suite's own matches go through Allocate, fleet's never arrive, since the slot does not announce Ready.
	testing bool
	// codeHold holds the slot not Ready while its code is not running, or a new version waits to start (arena plan
	// P2.8 D13; agent/code).
	codeHold bool
	// tenancy: the slot runs code on a runtime (arena plan P2.8 Q16 A): .arena/ and its folders stay root's and only
	// the files the agent writes are the tenancy's user's (uid, gid); .arena/code/ is root's throughout.
	tenancy bool
}

// New returns the slot's game side; it serves nothing until Handler is mounted and Run runs.
func New(cfg Config) (*Slot, error) {
	cfg.defaults()
	if cfg.SlotID == "" || cfg.DataDir == "" || len(cfg.Ports) == 0 {
		return nil, errors.New("gameapi: SlotID, DataDir and Ports are required")
	}
	if err := os.MkdirAll(cfg.DataDir, dirMode); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s := &Slot{cfg: cfg, started: cfg.Now(), root: root, matches: map[string]*match{}, dropping: map[string]*match{}, offered: make(chan struct{}),
		seated: make(chan struct{}), tun: cfg.tunables()}
	s.restore()
	// The drain flag a previous agent left for the game is not in force until fleet says so again (P2.2 Q17).
	if err := s.flagFile(drainFile, false, ""); err != nil {
		cfg.Log.Warn("gameapi: the old drain flag was not removed", "err", err)
	}
	s.logs = newLogs(s)
	s.handler = agentapi.HandlerFromMuxWithBaseURL(agentapi.NewStrictHandler(&server{s: s}, nil), http.NewServeMux(), "/v1")
	return s, nil
}

// NoHello runs the game at level 0 now, as if HelloWithin had passed: the conformance suite, which keeps its own
// hello deadline, says so in the agent's driver mode.
func (s *Slot) NoHello() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.helloed {
		s.level0 = true
	}
}

// Close releases the game's volume.
func (s *Slot) Close() error { return s.root.Close() }

// Handler serves the agent API under /v1, as at AGENT_URL.
func (s *Slot) Handler() http.Handler { return s.handler }

// Apply sets the slot's config from fleet (arena plan P1.2 D23): it gives .arena/ to the game's user, puts the
// agent's settings in force at once (D27; a new heartbeat interval reaches a game at its next hello, which is the
// only time the contract tells it), and lets the slot take matches.
func (s *Slot) Apply(sc *natsapi.SlotConfig) error {
	if err := s.prepareVolume(int(sc.GetGameUid()), int(sc.GetGameGid())); err != nil {
		return err
	}
	s.mu.Lock()
	s.sc, s.applied = sc, true
	s.tun = s.cfg.tunables().with(sc.GetSettings())
	// A game that said hello before the config came, at a level above what its build's check certified (arena plan
	// P2.2 D5), runs at the certified level and is asked to restart once its matches end, so its next hello is
	// answered with that level.
	capped := s.helloed && sc.MaxLevel != nil && s.level > int(sc.GetMaxLevel())
	if capped {
		s.level = int(sc.GetMaxLevel())
	}
	s.mu.Unlock()
	if capped {
		s.cfg.Log.Info("the game's level is above its build's certified level; it restarts", "level", sc.GetMaxLevel())
		return s.RequestRestart(false)
	}
	s.changed()
	return nil
}

// changed saves the slot's state for a restart and announces it.
func (s *Slot) changed() {
	s.save()
	s.cfg.Changed()
}

// Allocate hands m to the game, or says why not: one of the reasons above. The game takes it through GET
// /v1/allocation or .arena/match.json; its confirmation, or its failure after ConfirmWithin, arrives as a match
// event. An accepted match is saved before Allocate returns, so an agent that restarts at once still holds it.
func (s *Slot) Allocate(m *natsapi.Match) (agentapi.MatchContext, string) {
	ctx, reason, err := s.allocate(m)
	if err != nil { // logged without s.mu: the agent's log is the slot's too, and AddLog takes it
		s.cfg.Log.Warn("gameapi: a match is refused", "match", ctx.MatchId, "reason", reason, "err", err)
	}
	if reason == "" {
		s.save()
		go s.cfg.Changed()
	}
	return ctx, reason
}

// allocate is Allocate but for what is done without s.mu; err is why, where the reason alone does not say.
func (s *Slot) allocate(m *natsapi.Match) (agentapi.MatchContext, string, error) {
	ctx, err := contextOf(m)
	if err != nil {
		return ctx, BadRequest, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.applied:
		return ctx, NoConfig, nil
	case s.drain:
		return ctx, Draining, nil
	case s.termGuard(ctx.MaxDurationS) != "":
		return ctx, s.termGuard(ctx.MaxDurationS), nil
	case s.restart || !s.gameReady || s.codeHold || s.goesOn() || (s.level0 && len(s.matches) > 0): // a level 0 game reads one match.json
		return ctx, NotReady, nil
	case s.matches[ctx.MatchId] != nil:
		return ctx, Duplicate, nil
	}
	if err := s.checkPorts(&ctx); err != nil {
		return ctx, BadRequest, err
	}
	if g, _ := s.groupOf(Port{ctx.Port, ctx.ContainerPort}); s.holder(g) != nil {
		return ctx, PortBusy, nil
	}
	if len(s.matches)+len(s.dropping) >= s.limit() {
		return ctx, Full, nil
	}
	s.seq++
	ctx.Seq, ctx.SlotId, ctx.Contract = s.seq, s.cfg.SlotID, testkit.Contract
	s.onePort(&ctx)
	if err := s.writeMatch(ctx); err != nil {
		return ctx, NotReady, fmt.Errorf("match.json: %w", err)
	}
	id := ctx.MatchId
	s.matches[id] = &match{ctx: ctx, timer: time.AfterFunc(s.tun.confirm, func() { s.unconfirmed(id) })}
	s.pending = append(s.pending, ctx)
	close(s.offered)
	s.offered = make(chan struct{})
	return ctx, "", nil
}

// The reasons AddSeats refuses (agent.v1.AddSeatsReply).
const (
	// NoMatch: the slot does not hold the match, or was asked to end it.
	NoMatch = "no_match"
)

// AddSeats tells the game about seats given in a match the slot holds, after its allocation (contract 1.2; arena
// plan P2.3 T06, Q16): new players (late join), or with rejoin players who held a seat and dropped, given it again
// with a fresh token. The game reads them through GET /v1/match/seats; one that does not still admits the players by
// their seats. It answers "" or why not: NoMatch, BadRequest or Kicked. The seats are saved before AddSeats returns.
func (s *Slot) AddSeats(matchID string, players []*natsapi.Player, rejoin bool) string {
	if matchID == "" || len(players) == 0 {
		return BadRequest
	}
	notices := make([]agentapi.SeatNotice, 0, len(players))
	at := s.cfg.Now().UTC()
	for _, p := range players {
		pl, err := playerOf(p)
		if err != nil || pl.PlayerId == "" || pl.Seat == "" {
			return BadRequest
		}
		notices = append(notices, agentapi.SeatNotice{Player: pl, Rejoin: rejoin, At: at})
	}
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil || m.ending != nil { // nobody comes to a match that ends
		s.mu.Unlock()
		return NoMatch
	}
	if slices.ContainsFunc(notices, func(n agentapi.SeatNotice) bool { return m.kickedOut(n.Player.PlayerId) }) {
		s.mu.Unlock()
		return Kicked
	}
	m.seats = append(m.seats, notices...)
	m.emptySince = time.Time{} // they are on their way
	s.wake()
	s.mu.Unlock()
	s.save()
	s.cfg.Log.Info("seats given in a running match", "match", matchID, "players", len(notices), "rejoin", rejoin)
	return ""
}

// wake ends the waits of GET /v1/match/seats, which look again. s.mu is held.
func (s *Slot) wake() {
	close(s.seated)
	s.seated = make(chan struct{})
}

// playerOf is p as the contract's Player.
func playerOf(p *natsapi.Player) (agentapi.Player, error) {
	pl := agentapi.Player{PlayerId: p.GetPlayerId(), Seat: p.GetSeat()}
	if p.GetPartyId() != "" {
		party := p.GetPartyId()
		pl.PartyId = &party
	}
	if p.Team != nil {
		t := int(p.GetTeam())
		pl.Team = &t
	}
	if len(p.GetAttrsJson()) > 0 {
		var a map[string]any
		if err := json.Unmarshal(p.GetAttrsJson(), &a); err != nil {
			return pl, fmt.Errorf("player %s attrs: %w", p.GetPlayerId(), err)
		}
		pl.Attrs = &a
	}
	return pl, nil
}

// contextOf is m as the contract's match context, without the fields the agent adds.
func contextOf(m *natsapi.Match) (agentapi.MatchContext, error) {
	if m.GetMatchId() == "" || m.GetPort() == 0 || m.GetContainerPort() == 0 || m.GetMaxDurationS() == 0 {
		return agentapi.MatchContext{}, errors.New("a match needs an ID, ports and a maximum duration")
	}
	c := agentapi.MatchContext{MatchId: m.GetMatchId(), MatchToken: m.GetMatchToken(), Port: int(m.GetPort()),
		ContainerPort: int(m.GetContainerPort()), Ports: portsOf(m.GetPorts()), MaxDurationS: int(m.GetMaxDurationS()),
		AllocatedAt: m.GetAllocatedAt().AsTime().UTC(), Players: []agentapi.Player{}}
	str := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	c.Build, c.Region, c.Mode, c.Map = str(m.GetBuild()), str(m.GetRegion()), str(m.GetMode()), str(m.GetMap())
	if m.GetBackfill() {
		b := true
		c.Backfill = &b
	}
	if len(m.GetConfigJson()) > 0 {
		var cfg map[string]any
		if err := json.Unmarshal(m.GetConfigJson(), &cfg); err != nil {
			return c, fmt.Errorf("config: %w", err)
		}
		c.Config = &cfg
	}
	for _, p := range m.GetPlayers() {
		pl, err := playerOf(p)
		if err != nil {
			return c, err
		}
		c.Players = append(c.Players, pl)
	}
	if m.GetAllocatedAt() == nil {
		c.AllocatedAt = time.Now().UTC()
	}
	return c, nil
}

// SetDrain starts or stops draining: the game finishes its matches and takes no more (the heartbeat flag, and
// .arena/drain for a level 0 game).
func (s *Slot) SetDrain(on bool) error {
	s.mu.Lock()
	s.drain = on
	s.mu.Unlock()
	defer s.changed()
	return s.flagFile(drainFile, on, "")
}

// RequestRestart asks the game to exit with code 0: after its matches, or at once with now (the heartbeat flag, and
// .arena/restart, holding "now" when now is set). A level 0 game on a runtime has its launcher end it instead, once it holds
// no match (level0Tick), and gets no file: its next process would read it too, before the agent knows of the exit.
func (s *Slot) RequestRestart(now bool) error {
	s.mu.Lock()
	s.toRestart()
	s.mu.Unlock()
	return s.tellRestart(now)
}

// toRestart has the slot take no match until its game has started again. s.mu is held.
func (s *Slot) toRestart() {
	s.restart = true
	if !s.awaitExit {
		s.awaitFrom = s.cfg.Now() // an exit from here on is this restart
	}
}

// tellRestart tells the game of toRestart.
func (s *Slot) tellRestart(now bool) error {
	s.mu.Lock()
	launcher := s.level0 && s.tenancy
	s.mu.Unlock()
	defer s.changed()
	if launcher {
		return nil
	}
	content := ""
	if now {
		content = "now"
	}
	return s.flagFile(restartFile, true, content)
}

// confirm marks matchID confirmed by the game.
func (s *Slot) confirm(matchID string) {
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil || m.confirmed {
		s.mu.Unlock()
		return
	}
	m.confirmed, m.confirmedAt = true, s.cfg.Now()
	if m.timer != nil {
		m.timer.Stop()
	}
	s.mu.Unlock()
	s.save() // before the event: an agent that restarts after reporting it knows it too
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Confirmed_{Confirmed: &natsapi.MatchEvent_Confirmed{}}})
	s.cfg.Changed()
}

// unconfirmed fails matchID if the game has not confirmed it.
func (s *Slot) unconfirmed(matchID string) {
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil || m.confirmed {
		s.mu.Unlock()
		return
	}
	s.forget(matchID)
	within := s.tun.confirm
	s.mu.Unlock()
	s.cfg.Log.Warn("the game did not confirm a match", "match", matchID, "within", within)
	s.save()
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Failed_{Failed: &natsapi.MatchEvent_Failed{Reason: "not_confirmed"}}})
	s.cfg.Changed()
}

// end ends matchID and reports it.
func (s *Slot) end(matchID, reason string, durationS int, results json.RawMessage, next string) {
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil {
		s.mu.Unlock()
		return
	}
	if m.ending != nil && slices.Contains([]string{GameRestarted, AgentRestarted, Exited, Empty}, reason) { // not its game's word
		reason = EndedByRequest
	}
	s.forget(matchID)
	s.mu.Unlock()
	s.save() // before the event, so an agent that restarts after reporting the end does not hold the match again
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Ended_{Ended: &natsapi.MatchEvent_Ended{
		Reason: reason, DurationS: uint32(max(durationS, 0)), ResultsJson: results, Next: next}}})
	s.cfg.Changed()
}

// forget drops matchID from what the slot holds, from the long-poll queue and from match.json. s.mu is held.
func (s *Slot) forget(matchID string) {
	if m := s.matches[matchID]; m != nil && m.timer != nil {
		m.timer.Stop()
	}
	delete(s.matches, matchID)
	s.pending = slices.DeleteFunc(s.pending, func(c agentapi.MatchContext) bool { return c.MatchId == matchID })
	s.removeMatch(matchID)
	s.wake() // a wait for the match's seats ends with 404
}

func (s *Slot) emit(matchID string, e *natsapi.MatchEvent) {
	e.SlotId, e.MatchId, e.At = s.cfg.SlotID, matchID, timestamppb.New(s.cfg.Now())
	s.cfg.Events(e)
}

// next is what the game does after a match: restart when asked to, exit when draining or when the build recycles
// by exit, reset otherwise (Architecture › The agent, step 8). s.mu is held.
func (s *Slot) next() agentapi.MatchEndedReplyNext {
	switch {
	case s.restart:
		return agentapi.Restart
	case s.drain, s.sc.GetRecycle() == natsapi.SlotConfig_RECYCLE_EXIT:
		return agentapi.Exit
	}
	return agentapi.Reset
}

// State is the game's state as the agent announces it.
func (s *Slot) State() *natsapi.Game {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &natsapi.Game{Level: int32(s.level), Draining: s.drain, Kicks: s.kicks(), Ends: s.ends()}
	if s.applied { // a config saved before a restart is not announced as the one in force
		g.ConfigVersion = s.sc.GetVersion()
		g.PortsPerMatch = uint32(s.portsPerMatch()) //nolint:gosec // 1 to 5
	}
	if !s.lastBeat.IsZero() {
		g.LastHeartbeat = timestamppb.New(s.lastBeat)
	}
	for _, m := range s.matches {
		g.Matches = append(g.Matches, &natsapi.RunningMatch{MatchId: m.ctx.MatchId, PublicPort: uint32(m.ctx.Port),
			Players: uint32(m.players), Confirmed: m.confirmed, Seated: uint32(len(m.joined))})
	}
	slices.SortFunc(g.Matches, func(a, b *natsapi.RunningMatch) int { return int(a.PublicPort) - int(b.PublicPort) })
	free := len(s.matches)+len(s.dropping) < s.limit()
	if s.helloed || s.level0 {
		g.MaxMatches = uint32(s.limit()) //nolint:gosec // at most the slot's ports
	}
	g.Ready = s.applied && s.gameReady && !s.drain && !s.restart && free && s.termGuard(0) == "" && !s.testing && !s.codeHold && !s.goesOn()
	return g
}

// Testing holds the slot from announcing itself Ready while on (arena plan P2.2 T05): its test-node check runs, or
// failed.
func (s *Slot) Testing(on bool) {
	s.mu.Lock()
	changed := s.testing != on
	s.testing = on
	s.mu.Unlock()
	if changed {
		s.cfg.Changed()
	}
}

// CodeHold holds the slot from announcing itself Ready while on: its code is not running, or a new version waits for
// the slot's matches to end (arena plan P2.8 D13).
func (s *Slot) CodeHold(on bool) {
	s.mu.Lock()
	changed := s.codeHold != on
	s.codeHold = on
	if changed && !on && s.tenancy && !s.helloed { // its process starts now: it has its whole HelloWithin
		s.started = s.cfg.Now()
	}
	s.mu.Unlock()
	if changed {
		s.cfg.Changed()
	}
}

// Idle reports whether the slot holds no match.
func (s *Slot) Idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.matches) == 0
}

// Tenancy makes the slot one that runs code on a runtime (arena plan P2.8 Q16 A): the files the agent writes in
// .arena/ (the secret, the TLS pair, match.json) become uid's and gid's, the tenancy's, while .arena/ and its folders
// stay root's, so the game reads what is its own and writes nothing there; .arena/code/ is root's throughout.
func (s *Slot) Tenancy(uid, gid int) error {
	s.mu.Lock()
	s.tenancy = true
	s.mu.Unlock()
	return s.prepareVolume(uid, gid)
}

// IsTesting reports whether the slot is held for its check.
func (s *Slot) IsTesting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.testing
}

// Config is the slot config last applied, or nil.
func (s *Slot) Config() *natsapi.SlotConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.applied {
		return nil
	}
	return s.sc
}

// Helloed reports whether the game said hello.
func (s *Slot) Helloed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.helloed
}

// Draining reports whether fleet asked the slot to drain.
func (s *Slot) Draining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drain
}

// Started is when the agent began serving the game.
func (s *Slot) Started() time.Time { return s.started }

// termGuard says why the slot takes no match of maxDurationS seconds now, or "": fleet marked it for
// cancellation, or the match could outlast its term, which only a confirmed extension allows (Architecture › The
// agent, step 11). The match may take the build's maximum match length, or its own maximum when the build sets
// none, plus the expiry margin. s.mu is held.
func (s *Slot) termGuard(maxDurationS int) string {
	switch {
	case s.sc.GetCancelling():
		return Cancelling
	case s.sc.GetTermEnd() == nil || s.sc.GetExtensionConfirmed():
		return ""
	}
	length := time.Duration(s.sc.GetMaxMatchS()) * time.Second
	if length == 0 {
		length = time.Duration(maxDurationS) * time.Second
	}
	if s.cfg.Now().Add(length + s.tun.expiryMargin).After(s.sc.GetTermEnd().AsTime()) {
		return TermEnding
	}
	return ""
}

// limit is the most matches the slot holds at once (arena plan P2.11 D3): the lowest of its groups of ports, its build's
// matches per server and what the game said in hello, each where told, and one at level 0, whose game reads one
// match.json. s.mu is held.
func (s *Slot) limit() int {
	if s.level0 {
		return 1
	}
	n := len(s.cfg.Ports) / s.portsPerMatch()
	for _, l := range []int{int(s.sc.GetMatchesPerServer()), s.gameMatches} {
		if l > 0 {
			n = min(n, l)
		}
	}
	return n
}

// FreePorts are the public ports the slot takes a match on: those of groups no match holds, or none once it holds as many
// matches as it may (limit). Below its limit it answers every free port, so an idle slot answers them all.
func (s *Slot) FreePorts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.matches)+len(s.dropping) >= s.limit() {
		return nil
	}
	var free []int
	for i, p := range s.cfg.Ports {
		if s.holder(i/s.portsPerMatch()) == nil {
			free = append(free, p.Public)
		}
	}
	return free
}
