package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/runonflux/arena-oss/agent/code"
	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// A slot may have several game containers (arena plan P2.11 D11, D12, D29-D31): game, game2 and so on, each running the
// same build on the same container ports, with public ports, a volume, secrets and an agent API port of its own. The
// agent keeps a unit for each: its game side (gameapi) and its code side (code), so one game's crash, hello or watchdog
// touches its own matches alone.
//
// The containers of a server work for one game, or each for one of its own (arena plan P2.8 container lending D4). In the
// first case fleet's slot config names no units and what it says is the whole slot's: draining, the check, the secrets'
// version, and a change of code, which waits until no unit holds a match (P2.11 D34). In the second each unit has its own
// config, and is drained, checked, restarted, cleaned and given another game while the others play on. With one container
// and no units in its config the slot is as it was before units.

// UnitConfig is a game container after the first, whose own are Config's.
type UnitConfig struct {
	// GameHost is where it answers, GameDir its volume as the agent sees it, and PublicPorts the public ports its
	// container ports (Config.GamePorts, the same in every container) map to.
	GameHost, GameDir string
	PublicPorts       []int
	// GamePorts are its container ports when they are not Config.GamePorts: containers that share one host, as in tests and
	// arena's simulated fleet. On Flux each container has the same ones, on a name of its own.
	GamePorts []int
	// APIAddr is where the agent API listens for it; APIListener, when set, is used instead (tests).
	APIAddr     string
	APIListener net.Listener
}

// unit is one game container's side of the agent.
type unit struct {
	UnitConfig
	a    *Agent
	n    int // its number, from 0
	log  *slog.Logger
	slot *gameapi.Slot
	code *code.Manager
	// leaving: its config names another game than the one that is still in it. The agent's lines are then of neither.
	leaving atomic.Bool
	talk    comms.Share // what its matches' voices use together
	// guard is who may call its agent API (guard.go).
	guard *guard
	// rec records its game's calls while the suite runs, and secret is its slot secret as written to .arena/secret; a.test.mu
	// guards them (testnode.go).
	rec    *mockagent.Recorder
	secret string
	// running and asked are the check that runs now and the one its config asks for, "" for none, and stopCheck ends the
	// suite; a.test.mu guards them.
	running, asked string
	stopCheck      context.CancelFunc
	// The secrets in its volume: their version and whom they are for, which only configure uses, and its certificate's hash,
	// which a.test.mu guards.
	secretsVersion, tenancy, certSHA256 string
}

// group are the units that have one config: all of a slot's whose containers work for one game, else each alone. What fleet
// says of a slot is done to a group: it drains, is checked and restarts as one, and its first unit keeps its check.
type group []*unit

// groups are the slot's, as its last config has them.
func (a *Agent) groups() []group {
	if !a.apart.Load() {
		return []group{a.units}
	}
	out := make([]group, len(a.units))
	for i, u := range a.units {
		out[i] = group{u}
	}
	return out
}

// groupOf is the group a unit is in.
func (a *Agent) groupOf(u *unit) group {
	if a.apart.Load() {
		return group{u}
	}
	return a.units
}

// unitName is a unit's component in the slot's spec: game, game2, game3.
func unitName(n int) string {
	if n == 0 {
		return "game"
	}
	return "game" + strconv.Itoa(n+1)
}

// newUnits makes the slot's units.
func (a *Agent) newUnits() error {
	first := UnitConfig{GameHost: a.cfg.GameHost, GameDir: a.cfg.GameDir, PublicPorts: a.cfg.PublicPorts, GamePorts: a.cfg.GamePorts,
		APIAddr: a.cfg.APIAddr, APIListener: a.cfg.APIListener}
	var units []*unit
	cache := &code.Cache{}
	for n, uc := range append([]UnitConfig{first}, a.cfg.More...) {
		if len(uc.GamePorts) == 0 {
			uc.GamePorts = a.cfg.GamePorts
		}
		u := &unit{UnitConfig: uc, a: a, n: n, rec: &mockagent.Recorder{}}
		u.log = slog.New(&tee{next: a.base.Handler(), a: a, u: u})
		state := a.cfg.StateDir
		if n > 0 {
			u.log = u.log.With("container", unitName(n))
			if state != "" { // its own folder, so the first one's files are where an agent before units left them
				state = filepath.Join(state, unitName(n))
				if err := os.MkdirAll(state, 0o700); err != nil { //nolint:mnd // the agent's alone
					return err
				}
			}
		}
		u.guard = newGuard(uc.GameHost, state, a.cfg, u.log)
		gc := a.cfg.Game
		gc.SlotID, gc.DataDir, gc.GameHost, gc.Log = a.cfg.SlotID, uc.GameDir, uc.GameHost, u.log
		gc.StateDir = state // the matches it holds, re-adopted after a restart (arena plan P2.3 T30)
		for i, p := range uc.PublicPorts {
			gc.Ports = append(gc.Ports, gameapi.Port{Public: p, Container: uc.GamePorts[i]})
		}
		gc.Restart = func(since time.Time) { u.code.Restart(since) }
		gc.Keys, gc.Events, gc.Changed, gc.Logs, gc.Comms = a.Key, a.publishEvent, a.poke, u.publishLogs, a.voice.told
		var err error
		if u.slot, err = gameapi.New(gc); err != nil {
			return err
		}
		if u.code, err = code.New(code.Config{CacheDir: filepath.Join(a.cfg.StateDir, codeCache), KeepDir: u.keepDir(state),
			Cache: cache, GameDir: uc.GameDir, Link: a.codeLink, HTTP: a.cfg.CodeHTTP, Idle: func() bool { return a.groupOf(u).idle() }, Hold: u.slot.CodeHold,
			Changed: a.announceNow, Vacate: u.vacate, Cleaned: a.configureAgain, Path: u.guard.path, Starts: u.guard.start, Exited: u.slot.ProcessExited, Control: controlPort,
			ReportEvery: func() time.Duration { return a.settings().announce },
			Logs:        u.launcherLogs, Ports: uc.GamePorts, Log: u.log.With("part", "code")}); err != nil {
			return err
		}
		u.slot.WorksFor(u.code.For())
		units = append(units, u)
	}
	a.units = units
	// As it was before this agent started: until the config is here, what it logs of one game is not to reach the other's log.
	a.apart.Store(slices.ContainsFunc(units, func(u *unit) bool { return u.guard.isOwn() }))
	return nil
}

// vacate removes what the agent itself keeps of the unit's last game.
func (u *unit) vacate() error {
	if err := u.guard.vacate(); err != nil {
		return err
	}
	if err := u.slot.Vacate(); err != nil {
		return err
	}
	u.a.voice.leave(u)
	return nil
}

// keepDir is where the unit's tenancy is kept: with the cache for the first, as before units.
func (u *unit) keepDir(state string) string {
	if u.n == 0 {
		return ""
	}
	return state
}

// Slot is the game side of the slot's first game container.
func (a *Agent) Slot() *gameapi.Slot { return a.units[0].slot }

// Slots are the game sides of the slot's game containers, in the spec's order.
func (a *Agent) Slots() []*gameapi.Slot {
	out := make([]*gameapi.Slot, len(a.units))
	for i, u := range a.units {
		out[i] = u.slot
	}
	return out
}

// idle reports whether no unit holds a match.
func (g group) idle() bool {
	return !slices.ContainsFunc(g, func(u *unit) bool { return !u.slot.Idle() })
}

// draining reports whether the group drains: it does so as one.
func (g group) draining() bool { return g[0].slot.Draining() }

// drain starts or stops draining every unit.
func (g group) drain(on bool) error {
	return g.each(func(u *unit) error { return u.slot.SetDrain(on) })
}

// testing holds every unit from Ready, or lets it go.
func (g group) testing(on bool) {
	for _, u := range g {
		u.slot.Testing(on)
	}
}

// restart asks every game to exit with code 0.
func (g group) restart(now bool) error {
	return g.each(func(u *unit) error { return u.slot.RequestRestart(now) })
}

// each runs f on every unit, whatever fails.
func (g group) each(f func(*unit) error) error {
	var errs []error
	for _, u := range g {
		if err := f(u); err != nil {
			errs = append(errs, u.err(err))
		}
	}
	return errors.Join(errs...)
}

// err names the unit in err on a slot that has several.
func (u *unit) err(err error) error {
	if err == nil || len(u.a.units) < 2 { //nolint:mnd // several
		return err
	}
	return fmt.Errorf("%s: %w", unitName(u.n), err)
}

// numbered is the unit fleet names by its number.
func (a *Agent) numbered(n uint32) (*unit, error) {
	if n >= uint32(len(a.units)) { //nolint:gosec // a few containers
		return nil, fmt.Errorf("the slot has no container %d", n)
	}
	return a.units[n], nil
}

// unitAt is the unit whose public port it is, nil for none.
func (a *Agent) unitAt(public uint32) *unit {
	for _, u := range a.units {
		if slices.Contains(u.PublicPorts, int(public)) {
			return u
		}
	}
	return nil
}

// addSeats gives seats in a match to the unit that holds it.
func (a *Agent) addSeats(matchID string, players []*natsapi.Player, rejoin bool) string {
	reason := gameapi.NoMatch
	for _, u := range a.units {
		if reason = u.slot.AddSeats(matchID, players, rejoin); reason != gameapi.NoMatch {
			return reason
		}
	}
	return reason
}

// holding is the unit that holds the match, nil for none.
func (a *Agent) holding(matchID string) *unit {
	for _, u := range a.units {
		if u.slot.Holds(matchID) {
			return u
		}
	}
	return nil
}

// matchJSON is a match the slot holds as its game reads it, of the first unit that holds one.
func (a *Agent) matchJSON() ([]byte, error) {
	for _, u := range a.units {
		if b, err := u.slot.MatchJSON(); err != nil || len(b) > 0 {
			return b, err
		}
	}
	return nil, nil
}

// codeState is the slot's code as the announce says it: the unit's own with one, else that of a unit that does not run
// its version, so the slot's is running once every unit's is.
func (a *Agent) codeState() *natsapi.CodeState {
	st := a.units[0].code.State()
	running := st.GetRunning()
	for _, u := range a.units[1:] {
		s := u.code.State()
		if s.GetRunning() != running {
			running = ""
		}
		if st.GetState() == natsapi.CodeState_STATE_RUNNING && s.GetState() != natsapi.CodeState_STATE_RUNNING {
			st = s
		}
	}
	if st != nil {
		st.Running = running
	}
	return st
}

// serveAPI serves the agent API to the unit's game until ctx ends.
func (u *unit) serveAPI(ctx context.Context) error {
	l := u.APIListener
	if l == nil {
		var err error
		if l, err = net.Listen("tcp", u.APIAddr); err != nil {
			return fmt.Errorf("agent API: %w", u.err(err))
		}
	}
	h := u.apiHandler()
	if u.a.cfg.WrapAPI != nil {
		h = u.a.cfg.WrapAPI(h)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: u.a.cfg.RequestTimeout}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			u.log.Error("agent API", "err", err)
		}
	}()
	return nil
}

// controlPort is the game's control API's where another game's container is beside it (contract/openapi/agent.yaml, Hello:
// the default). A port that hello names later cannot be opened there.
const controlPort = 7071

// logOf is where the agent logs what it does for a unit: a server with a game in each container never puts one's matches in
// another's log.
func (a *Agent) logOf(u *unit) *slog.Logger {
	if u != nil && a.apart.Load() {
		return u.log
	}
	return a.cfg.Log
}

// publishLogs sends a batch of the unit's log lines and crash dumps on slot.<id>.logs.
func (u *unit) publishLogs(b *natsapi.LogBatch) {
	b.Unit = uint32(u.n) //nolint:gosec // a few containers
	u.a.publishLogs(b)
}
