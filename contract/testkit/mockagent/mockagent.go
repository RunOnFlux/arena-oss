// Package mockagent is an agent for testing games (arena plan P1.0 T08): it serves the agent API (contract/agentapi),
// writes the level 0 files into the shared volume, calls the game's control API (contract/controlapi) with the slot
// secret, and records everything the game does, with times, for tests and the conformance suite (arena plan P1.2 T02)
// to check. It talks to no central service: allocations, drains and restarts come from the test.
package mockagent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// Config configures the mock agent. Zero values take the defaults named on each field.
type Config struct {
	// SlotID is the slot's ID (default "slot-mock").
	SlotID string
	// DataDir is the game's volume as the agent sees it (/game in a slot). When set, the agent writes .arena/secret,
	// .arena/match.json, .arena/drain and .arena/restart there, as for a level 0 game.
	DataDir string
	// Secret is the slot secret; default 32 random bytes, hex-encoded.
	Secret string
	// HeartbeatMs is the heartbeat interval the agent asks for in its hello reply (default 5000).
	HeartbeatMs int
	// Next answers every match/ended: "reset" (default), "exit" or "restart".
	Next agentapi.MatchEndedReplyNext
	// VerifySeat decides players/joined; default: ok when the seat is Seat(matchID, playerID).
	VerifySeat func(matchID, playerID, seat string) agentapi.JoinVerdict
	// MaxWait caps a long-poll's wait (default 30 s).
	MaxWait time.Duration
	// Config is what GET /v1/config serves (default: empty, as the agent serves until milestone 2.1).
	Config *agentapi.GameConfig
	// Slot is what GET /v1/slot serves (default: SlotID, region "mock", no ports).
	Slot *agentapi.Slot
	// EventsPerSecond is the events rate limit (default 100).
	EventsPerSecond int
	// GameUID and GameGID, when GameUID is set, own .arena/ and every file the agent writes there, so a game that
	// runs as that user reads its secret and certificate (mode 0600) and writes ready and ended (plan P1.2 D16).
	GameUID, GameGID *int
	// On, when set, is told each thing the game does as it happens, as Observations holding that one alone. The agent then
	// keeps none: Observed stays empty and WaitFor never holds, so an agent that runs for hours does not grow.
	On func(Observations)
}

// Seat is the seat token the default VerifySeat accepts for a player of a match.
func Seat(matchID, playerID string) string { return "seat:" + matchID + ":" + playerID }

// Timed is an observation with the time the agent received it.
type Timed[T any] struct {
	At   time.Time
	Body T
}

// Join is a players/joined call and the agent's verdict.
type Join struct {
	Request agentapi.PlayerJoined
	Verdict agentapi.JoinVerdict
}

// Observations is everything the game did, in order.
type Observations struct {
	Hellos     []Timed[agentapi.Hello]
	HelloRaw   []json.RawMessage // each hello body as sent, for checking it against the schema
	Level      int               // the level accepted at the last hello; 0 without one
	Readies    []Timed[agentapi.Ready]
	Taken      []Timed[string] // the match IDs the game took through GET /v1/allocation
	Heartbeats []Timed[agentapi.Heartbeat]
	Joins      []Timed[Join]
	Lefts      []Timed[agentapi.PlayerLeft]
	Ended      []Timed[agentapi.MatchEnded]
	Logs       []agentapi.LogLine
	Events     []agentapi.Event
	Capacity   []Timed[agentapi.Capacity]
	// Comms are whom the game said a held match's voice and text reach (contract 1.5).
	Comms []Timed[agentapi.MatchComms]
	// SeatReads are the game's GET /v1/match/seats calls that answered seats (contract 1.2).
	SeatReads []Timed[SeatRead]
}

// SeatRead is one answered GET /v1/match/seats: the match, the after the game sent, and the seats it got.
type SeatRead struct {
	MatchID string
	After   int
	Seats   []agentapi.SeatNotice
}

// Agent is a running mock agent.
type Agent struct {
	cfg     Config
	handler http.Handler

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every observation
	obs     Observations
	seq     int64
	pending []agentapi.MatchContext // allocations not yet taken by GET /v1/allocation
	offered chan struct{}           // closed and replaced when an allocation is queued
	// held are the matches handed out and not ended; seats the seats given in each after its allocation (contract
	// 1.2); seated is closed and replaced when either changes.
	held    map[string]bool
	seats   map[string][]agentapi.SeatNotice
	seated  chan struct{}
	kicked  map[string]map[string]bool // the players kicked from each held match (contract 1.6)
	ends    map[string]ending          // the ends asked for (contract 1.7)
	drain   bool
	restart bool
	events  []time.Time

	certSHA256 string
}

// New returns a mock agent; it writes the slot secret to DataDir when that is set.
func New(cfg Config) (*Agent, error) {
	if cfg.SlotID == "" {
		cfg.SlotID = "slot-mock"
	}
	if cfg.HeartbeatMs == 0 {
		cfg.HeartbeatMs = 5000
	}
	if cfg.Next == "" {
		cfg.Next = agentapi.Reset
	}
	if cfg.VerifySeat == nil {
		cfg.VerifySeat = func(matchID, playerID, seat string) agentapi.JoinVerdict {
			if seat == Seat(matchID, playerID) {
				return agentapi.JoinVerdict{Ok: true}
			}
			reason := "bad_signature"
			return agentapi.JoinVerdict{Ok: false, Reason: &reason}
		}
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 30 * time.Second
	}
	if cfg.EventsPerSecond == 0 {
		cfg.EventsPerSecond = 100
	}
	if cfg.Secret == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		cfg.Secret = hex.EncodeToString(b)
	}
	a := &Agent{cfg: cfg, changed: make(chan struct{}), offered: make(chan struct{}), held: map[string]bool{},
		seats: map[string][]agentapi.SeatNotice{}, seated: make(chan struct{}), kicked: map[string]map[string]bool{}, ends: map[string]ending{}}
	if cfg.DataDir != "" {
		if err := os.MkdirAll(a.arena(), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(a.arena(), "secret"), []byte(cfg.Secret), 0o600); err != nil {
			return nil, err
		}
		tlsDir := filepath.Join(a.arena(), "tls")
		var err error
		if a.certSHA256, err = mockwire.WriteSlotCert(tlsDir); err != nil {
			return nil, err
		}
		for _, p := range []string{a.arena(), filepath.Join(a.arena(), "secret"), tlsDir,
			filepath.Join(tlsDir, mockwire.CertFile), filepath.Join(tlsDir, mockwire.KeyFile)} {
			if err := a.own(p); err != nil {
				return nil, err
			}
		}
	}
	a.handler = a.recordHello(agentapi.HandlerFromMuxWithBaseURL(agentapi.NewStrictHandler(&server{a: a}, nil), http.NewServeMux(), "/v1"))
	return a, nil
}

// recordHello keeps each hello body as sent, since the decoded Hello no longer shows what the game left out.
func (a *Agent) recordHello(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/hello" {
			b, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			a.note(func(o *Observations) { o.HelloRaw = append(o.HelloRaw, json.RawMessage(b)) })
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		next.ServeHTTP(w, r)
	})
}

// maxBody caps a recorded request body (Architecture › Security, limits and failures: bodies are capped at 1 MB).
const maxBody = 1 << 20

// Handler serves the agent API under /v1, as at AGENT_URL.
func (a *Agent) Handler() http.Handler { return a.handler }

// own gives path to the game's user (Config.GameUID), if set.
func (a *Agent) own(path string) error {
	if a.cfg.GameUID == nil {
		return nil
	}
	gid := *a.cfg.GameUID
	if a.cfg.GameGID != nil {
		gid = *a.cfg.GameGID
	}
	return os.Lchown(path, *a.cfg.GameUID, gid)
}

// CertSHA256 is the SHA-256 (hex) of the slot certificate the agent wrote to .arena/tls, which clients pin.
func (a *Agent) CertSHA256() string { return a.certSHA256 }

// Secret is the slot secret the agent wrote and sends to the control API.
func (a *Agent) Secret() string { return a.cfg.Secret }

func (a *Agent) arena() string { return filepath.Join(a.cfg.DataDir, ".arena") }

// note records an observation and wakes WaitFor.
func (a *Agent) note(f func(*Observations)) {
	if a.cfg.On != nil {
		var o Observations
		f(&o)
		a.cfg.On(o)
		return
	}
	a.mu.Lock()
	f(&a.obs)
	close(a.changed)
	a.changed = make(chan struct{})
	a.mu.Unlock()
}

// Observed returns a copy of everything observed so far.
func (a *Agent) Observed() Observations {
	a.mu.Lock()
	defer a.mu.Unlock()
	o := a.obs
	o.Hellos, o.Readies, o.Heartbeats = slices.Clone(o.Hellos), slices.Clone(o.Readies), slices.Clone(o.Heartbeats)
	o.HelloRaw, o.Taken = slices.Clone(o.HelloRaw), slices.Clone(o.Taken)
	o.Joins, o.Lefts, o.Ended = slices.Clone(o.Joins), slices.Clone(o.Lefts), slices.Clone(o.Ended)
	o.Logs, o.Events, o.Capacity = slices.Clone(o.Logs), slices.Clone(o.Events), slices.Clone(o.Capacity)
	o.SeatReads, o.Comms = slices.Clone(o.SeatReads), slices.Clone(o.Comms)
	return o
}

// WaitFor returns once cond holds for the observations, or with ctx's error.
func (a *Agent) WaitFor(ctx context.Context, cond func(Observations) bool) error {
	for {
		a.mu.Lock()
		ch := a.changed
		a.mu.Unlock()
		if cond(a.Observed()) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("mockagent: %w", ctx.Err())
		case <-ch:
		}
	}
}

// Allocate hands m to the game: through the next GET /v1/allocation and, with DataDir, as .arena/match.json (written
// to match.json.tmp, then renamed). It fills in the slot ID, the contract version and the next seq, and returns the
// context as handed over. It does not wait for the confirmation: see Confirmed.
func (a *Agent) Allocate(m agentapi.MatchContext) (agentapi.MatchContext, error) {
	a.mu.Lock()
	a.seq++
	m.Seq, m.SlotId, m.Contract = a.seq, a.cfg.SlotID, testkit.Contract
	if m.AllocatedAt.IsZero() {
		m.AllocatedAt = time.Now().UTC()
	}
	a.pending = append(a.pending, m)
	a.held[m.MatchId] = true
	close(a.offered)
	a.offered = make(chan struct{})
	a.mu.Unlock()
	if a.cfg.DataDir != "" {
		b, err := json.Marshal(m)
		if err != nil {
			return m, err
		}
		tmp := filepath.Join(a.arena(), "match.json.tmp")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return m, err
		}
		if err := a.own(tmp); err != nil {
			return m, err
		}
		if err := os.Rename(tmp, filepath.Join(a.arena(), "match.json")); err != nil {
			return m, err
		}
	}
	return m, nil
}

// AddSeats gives seats in the held match matchID after its allocation (contract 1.2): new players, or with rejoin
// players given their seats again. The game reads them through GET /v1/match/seats.
func (a *Agent) AddSeats(matchID string, players []agentapi.Player, rejoin bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.held[matchID] {
		return fmt.Errorf("mockagent: match %s is not held", matchID)
	}
	at := time.Now().UTC()
	for _, p := range players {
		if a.kicked[matchID][p.PlayerId] {
			return fmt.Errorf("mockagent: %s was kicked from match %s", p.PlayerId, matchID)
		}
	}
	for _, p := range players {
		a.seats[matchID] = append(a.seats[matchID], agentapi.SeatNotice{Player: p, Rejoin: rejoin, At: at})
	}
	a.wakeSeats()
	return nil
}

// Kick takes playerID's seat in the held match matchID back (contract 1.6): players/joined refuses them from now on with
// `kicked`, and the game reads the kick through GET /v1/match/seats. Kicking them again changes nothing. A game whose hello
// declared an earlier contract is given the entry too: whoever tests such a game does not call this.
func (a *Agent) Kick(matchID, playerID, reason string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.held[matchID] {
		return fmt.Errorf("mockagent: match %s is not held", matchID)
	}
	if a.kicked[matchID][playerID] {
		return nil
	}
	if a.kicked[matchID] == nil {
		a.kicked[matchID] = map[string]bool{}
	}
	a.kicked[matchID][playerID] = true
	yes := true
	n := agentapi.SeatNotice{Player: agentapi.Player{PlayerId: playerID}, Kicked: &yes, At: time.Now().UTC()}
	if reason != "" {
		n.Reason = &reason
	}
	a.seats[matchID] = append(a.seats[matchID], n)
	a.wakeSeats()
	return nil
}

// EndMatch asks the game to end the held match matchID (contract 1.7), as the agent does when the match is ended from outside:
// the game reads it through GET /v1/match/seats, after the seats given so far. Asking again changes nothing. A game whose hello
// did not declare match.end is given it too: whoever tests such a game does not call this.
func (a *Agent) EndMatch(matchID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.held[matchID] {
		return fmt.Errorf("mockagent: match %s is not held", matchID)
	}
	if _, asked := a.ends[matchID]; asked {
		return nil
	}
	a.ends[matchID] = ending{len(a.seats[matchID]), agentapi.EndNotice{Reason: "ended_by_request", At: time.Now().UTC()}}
	a.wakeSeats()
	return nil
}

// ending is a held match's end asked for, after so many of its seats.
type ending struct {
	after  int
	notice agentapi.EndNotice
}

// notices are the match's seats from the after-th notice on, the end asked for when it is among them, and how many notices
// there are. a.mu is held.
func (a *Agent) notices(matchID string, after int) (seats []agentapi.SeatNotice, end *agentapi.EndNotice, next int) {
	next = len(a.seats[matchID])
	if e, asked := a.ends[matchID]; asked {
		next++
		if after <= e.after {
			end = &e.notice
		} else {
			after--
		}
	}
	return append([]agentapi.SeatNotice{}, a.seats[matchID][min(after, len(a.seats[matchID])):]...), end, next
}

// Drop ends the held match matchID as the agent does when nobody was in it for long: its seats answer 404 from now on.
func (a *Agent) Drop(matchID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.held[matchID] {
		return fmt.Errorf("mockagent: match %s is not held", matchID)
	}
	delete(a.held, matchID)
	a.wakeSeats()
	return nil
}

// wakeSeats ends the waits of GET /v1/match/seats. a.mu is held.
func (a *Agent) wakeSeats() {
	close(a.seated)
	a.seated = make(chan struct{})
}

// Confirmed waits for the game to confirm matchID with ready, and returns how long after allocatedAt it did.
func (a *Agent) Confirmed(ctx context.Context, matchID string, allocatedAt time.Time) (time.Duration, error) {
	var at time.Time
	err := a.WaitFor(ctx, func(o Observations) bool {
		for _, r := range o.Readies {
			if r.Body.MatchId != nil && *r.Body.MatchId == matchID {
				at = r.At
				return true
			}
		}
		return false
	})
	return at.Sub(allocatedAt), err
}

// SetDrain sets the slot's drain state: the heartbeat flag, and with DataDir the .arena/drain file.
func (a *Agent) SetDrain(on bool) error {
	a.mu.Lock()
	a.drain = on
	a.mu.Unlock()
	return a.flagFile("drain", on, "")
}

// RequestRestart asks the game to exit with code 0: the heartbeat flag, and with DataDir the .arena/restart file,
// containing "now" when now is set.
func (a *Agent) RequestRestart(now bool) error {
	a.mu.Lock()
	a.restart = true
	a.mu.Unlock()
	content := ""
	if now {
		content = "now"
	}
	return a.flagFile("restart", true, content)
}

func (a *Agent) flagFile(name string, on bool, content string) error {
	if a.cfg.DataDir == "" {
		return nil
	}
	path := filepath.Join(a.arena(), name)
	if !on {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}
	return a.own(path)
}

// Control returns a client of the game's control API at gameURL (such as http://fluxgame_app:7071), sending the
// slot secret.
func (a *Agent) Control(gameURL string) (*controlapi.ClientWithResponses, error) {
	return controlapi.NewClientWithResponses(strings.TrimSuffix(gameURL, "/")+"/v1",
		controlapi.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
			r.Header.Set("Authorization", "Bearer "+a.cfg.Secret)
			return nil
		}))
}

// Ended reads the level 0 .arena/ended file: whether it exists, and the results it holds, if any.
func (a *Agent) Ended() (bool, map[string]any, error) {
	b, err := os.ReadFile(filepath.Join(a.arena(), "ended"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	var results map[string]any
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &results); err != nil {
			return true, nil, fmt.Errorf("mockagent: ended holds no results JSON: %w", err)
		}
	}
	return true, results, nil
}

// Probe waits until every port answers a TCP connection at host, as the agent probes a game's container ports.
func Probe(ctx context.Context, host string, ports []int, every time.Duration) error {
	for _, p := range ports {
		addr := net.JoinHostPort(host, strconv.Itoa(p))
		for {
			var d net.Dialer
			c, err := d.DialContext(ctx, "tcp", addr)
			if err == nil {
				_ = c.Close()
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("mockagent: %s does not answer: %w", addr, err)
			case <-time.After(every):
			}
		}
	}
	return nil
}

// server implements the agent API.
type server struct{ a *Agent }

func errorBody(code, msg string) agentapi.Error {
	var e agentapi.Error
	e.Error.Code, e.Error.Message = code, msg
	return e
}

func (s *server) Hello(_ context.Context, req agentapi.HelloRequestObject) (agentapi.HelloResponseObject, error) {
	h := *req.Body
	major, _, _ := strings.Cut(h.Contract, ".")
	if major != strconv.Itoa(testkit.Major) {
		s.a.note(func(o *Observations) { o.Hellos = append(o.Hellos, Timed[agentapi.Hello]{time.Now(), h}); o.Level = 0 })
		return agentapi.Hello409JSONResponse(errorBody("unsupported_contract", "this agent supports contract "+testkit.Contract)), nil
	}
	var caps []string
	if h.Capabilities != nil {
		caps = *h.Capabilities
	}
	level := testkit.Level(h.Level, caps)
	accepted := []string{}
	known := append(testkit.Capabilities(3), "multiroom")
	for _, c := range caps {
		if slices.Contains(known, c) && !slices.Contains(accepted, c) {
			accepted = append(accepted, c)
		}
	}
	s.a.note(func(o *Observations) {
		o.Hellos = append(o.Hellos, Timed[agentapi.Hello]{time.Now(), h})
		o.Level = level
	})
	secretPath := "/data/.arena/secret"
	return agentapi.Hello200JSONResponse{SlotId: s.a.cfg.SlotID, Contract: testkit.Contract, Level: level,
		Accepted: accepted, HeartbeatMs: s.a.cfg.HeartbeatMs, SecretPath: &secretPath}, nil
}

func (s *server) Ready(_ context.Context, req agentapi.ReadyRequestObject) (agentapi.ReadyResponseObject, error) {
	r := agentapi.Ready{}
	if req.Body != nil {
		r = *req.Body
	}
	s.a.note(func(o *Observations) { o.Readies = append(o.Readies, Timed[agentapi.Ready]{time.Now(), r}) })
	return agentapi.Ready204Response{}, nil
}

func (s *server) GetAllocation(ctx context.Context, req agentapi.GetAllocationRequestObject) (agentapi.GetAllocationResponseObject, error) {
	wait := time.Duration(0)
	if req.Params.Wait != nil {
		wait = min(time.Duration(*req.Params.Wait)*time.Second, s.a.cfg.MaxWait)
	}
	deadline := time.After(wait)
	for {
		s.a.mu.Lock()
		if len(s.a.pending) > 0 {
			m := s.a.pending[0]
			s.a.pending = s.a.pending[1:]
			s.a.mu.Unlock()
			s.a.note(func(o *Observations) { o.Taken = append(o.Taken, Timed[string]{time.Now(), m.MatchId}) })
			return agentapi.GetAllocation200JSONResponse(m), nil
		}
		offered := s.a.offered
		s.a.mu.Unlock()
		select {
		case <-offered:
		case <-deadline:
			return agentapi.GetAllocation204Response{}, nil
		case <-ctx.Done():
			return agentapi.GetAllocation204Response{}, nil
		}
	}
}

func (s *server) Heartbeat(_ context.Context, req agentapi.HeartbeatRequestObject) (agentapi.HeartbeatResponseObject, error) {
	s.a.note(func(o *Observations) {
		o.Heartbeats = append(o.Heartbeats, Timed[agentapi.Heartbeat]{time.Now(), *req.Body})
	})
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	return agentapi.Heartbeat200JSONResponse{Drain: s.a.drain, Restart: s.a.restart}, nil
}

func (s *server) PlayerJoined(_ context.Context, req agentapi.PlayerJoinedRequestObject) (agentapi.PlayerJoinedResponseObject, error) {
	j := *req.Body
	v := s.a.cfg.VerifySeat(j.MatchId, j.PlayerId, j.Seat)
	s.a.mu.Lock()
	if s.a.kicked[j.MatchId][j.PlayerId] {
		reason := "kicked"
		v = agentapi.JoinVerdict{Ok: false, Reason: &reason}
	}
	s.a.mu.Unlock()
	s.a.note(func(o *Observations) { o.Joins = append(o.Joins, Timed[Join]{time.Now(), Join{j, v}}) })
	return agentapi.PlayerJoined200JSONResponse(v), nil
}

func (s *server) PlayerLeft(_ context.Context, req agentapi.PlayerLeftRequestObject) (agentapi.PlayerLeftResponseObject, error) {
	s.a.note(func(o *Observations) { o.Lefts = append(o.Lefts, Timed[agentapi.PlayerLeft]{time.Now(), *req.Body}) })
	return agentapi.PlayerLeft204Response{}, nil
}

func (s *server) MatchEnded(_ context.Context, req agentapi.MatchEndedRequestObject) (agentapi.MatchEndedResponseObject, error) {
	s.a.note(func(o *Observations) { o.Ended = append(o.Ended, Timed[agentapi.MatchEnded]{time.Now(), *req.Body}) })
	s.a.mu.Lock()
	delete(s.a.held, req.Body.MatchId)
	s.a.wakeSeats()
	next := s.a.cfg.Next
	if s.a.drain || s.a.restart {
		next = agentapi.Exit
	}
	s.a.mu.Unlock()
	return agentapi.MatchEnded200JSONResponse{Next: next}, nil
}

// SetMatchComms takes whom a held match's voice and text reach (contract 1.5); the stand-in carries neither.
func (s *server) SetMatchComms(_ context.Context, req agentapi.SetMatchCommsRequestObject) (agentapi.SetMatchCommsResponseObject, error) {
	s.a.mu.Lock()
	held := s.a.held[req.Body.MatchId]
	s.a.mu.Unlock()
	if !held {
		return agentapi.SetMatchComms404JSONResponse(errorBody("no_match", "the slot does not hold match "+req.Body.MatchId)), nil
	}
	s.a.note(func(o *Observations) { o.Comms = append(o.Comms, Timed[agentapi.MatchComms]{time.Now(), *req.Body}) })
	return agentapi.SetMatchComms204Response{}, nil
}

// GetSeats answers the seats given in a held match from the after-th on, and its end asked for (contract 1.7), waiting up to ?wait= (contract 1.2).
func (s *server) GetSeats(ctx context.Context, req agentapi.GetSeatsRequestObject) (agentapi.GetSeatsResponseObject, error) {
	p := req.Params
	after := 0
	if p.After != nil {
		after = max(*p.After, 0)
	}
	wait := time.Duration(0)
	if p.Wait != nil {
		wait = min(time.Duration(*p.Wait)*time.Second, s.a.cfg.MaxWait)
	}
	deadline := time.After(wait)
	for {
		s.a.mu.Lock()
		if !s.a.held[p.MatchId] {
			s.a.mu.Unlock()
			return agentapi.GetSeats404JSONResponse(errorBody("no_match", "the slot does not hold match "+p.MatchId)), nil
		}
		if seats, end, next := s.a.notices(p.MatchId, after); next > after {
			out := agentapi.GetSeats200JSONResponse{MatchId: p.MatchId, Seats: seats, End: end, Next: next}
			s.a.mu.Unlock()
			s.a.note(func(o *Observations) {
				o.SeatReads = append(o.SeatReads, Timed[SeatRead]{time.Now(), SeatRead{p.MatchId, after, out.Seats}})
			})
			return out, nil
		}
		seated := s.a.seated
		s.a.mu.Unlock()
		select {
		case <-seated:
		case <-deadline:
			return agentapi.GetSeats204Response{}, nil
		case <-ctx.Done():
			return agentapi.GetSeats204Response{}, nil
		}
	}
}

func (s *server) PostLogs(_ context.Context, req agentapi.PostLogsRequestObject) (agentapi.PostLogsResponseObject, error) {
	var lines []agentapi.LogLine
	sc := bufio.NewScanner(req.Body)
	for sc.Scan() {
		var l agentapi.LogLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return agentapi.PostLogsdefaultJSONResponse{Body: errorBody("bad_log_line", err.Error()), StatusCode: http.StatusBadRequest}, nil
		}
		lines = append(lines, l)
	}
	s.a.note(func(o *Observations) { o.Logs = append(o.Logs, lines...) })
	return agentapi.PostLogs204Response{}, nil
}

func (s *server) GetSlot(context.Context, agentapi.GetSlotRequestObject) (agentapi.GetSlotResponseObject, error) {
	if s.a.cfg.Slot != nil {
		return agentapi.GetSlot200JSONResponse(*s.a.cfg.Slot), nil
	}
	s.a.mu.Lock()
	draining := s.a.drain
	s.a.mu.Unlock()
	return agentapi.GetSlot200JSONResponse{SlotId: s.a.cfg.SlotID, Region: "mock", Draining: draining,
		PublicPorts: []agentapi.PortMapping{}}, nil
}

func (s *server) GetConfig(context.Context, agentapi.GetConfigRequestObject) (agentapi.GetConfigResponseObject, error) {
	if s.a.cfg.Config != nil {
		return agentapi.GetConfig200JSONResponse(*s.a.cfg.Config), nil
	}
	return agentapi.GetConfig200JSONResponse{Version: "", Settings: map[string]any{}, Secrets: map[string]string{}}, nil
}

func (s *server) PostEvents(_ context.Context, req agentapi.PostEventsRequestObject) (agentapi.PostEventsResponseObject, error) {
	evs := *req.Body
	now := time.Now()
	s.a.mu.Lock()
	s.a.events = slices.DeleteFunc(s.a.events, func(t time.Time) bool { return now.Sub(t) >= time.Second })
	over := len(s.a.events)+len(evs) > s.a.cfg.EventsPerSecond
	if !over {
		for range evs {
			s.a.events = append(s.a.events, now)
		}
	}
	s.a.mu.Unlock()
	if over {
		return agentapi.PostEvents429JSONResponse(errorBody("rate_limited", "over the events rate limit")), nil
	}
	s.a.note(func(o *Observations) { o.Events = append(o.Events, evs...) })
	return agentapi.PostEvents204Response{}, nil
}

func (s *server) PostCapacity(_ context.Context, req agentapi.PostCapacityRequestObject) (agentapi.PostCapacityResponseObject, error) {
	s.a.note(func(o *Observations) {
		o.Capacity = append(o.Capacity, Timed[agentapi.Capacity]{time.Now(), *req.Body})
	})
	return agentapi.PostCapacity204Response{}, nil
}
