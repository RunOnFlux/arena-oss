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

	"github.com/runonflux/arena-oss/agent/code"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// A slot may have several game containers (arena plan P2.11 D11, D12, D29-D31): game, game2 and so on, each running the
// same build on the same container ports, with public ports, a volume, secrets and an agent API port of its own. The
// agent keeps a unit for each: its game side (gameapi) and its code side (code), so one game's crash, hello or watchdog
// touches its own matches alone. What fleet decides is the whole slot's: the slot config, the term, draining, and a change
// of version, which waits until no unit holds a match (D34). With one container the slot is as it was before units.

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
	// rec records its game's calls while the suite runs, and secret is its slot secret as written to .arena/secret; a.test.mu
	// guards them (testnode.go).
	rec    *mockagent.Recorder
	secret string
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
		u := &unit{UnitConfig: uc, a: a, n: n, log: a.cfg.Log, rec: &mockagent.Recorder{}}
		state := a.cfg.StateDir
		if n > 0 {
			u.log = a.cfg.Log.With("container", unitName(n))
			if state != "" { // its own folder, so the first one's files are where an agent before units left them
				state = filepath.Join(state, unitName(n))
				if err := os.MkdirAll(state, 0o700); err != nil { //nolint:mnd // the agent's alone
					return err
				}
			}
		}
		gc := a.cfg.Game
		gc.SlotID, gc.DataDir, gc.GameHost, gc.Log = a.cfg.SlotID, uc.GameDir, uc.GameHost, u.log
		gc.StateDir = state // the matches it holds, re-adopted after a restart (arena plan P2.3 T30)
		for i, p := range uc.PublicPorts {
			gc.Ports = append(gc.Ports, gameapi.Port{Public: p, Container: uc.GamePorts[i]})
		}
		gc.Keys, gc.Events, gc.Changed, gc.Logs, gc.Comms = a.Key, a.publishEvent, a.poke, u.publishLogs, a.voice.told
		var err error
		if u.slot, err = gameapi.New(gc); err != nil {
			return err
		}
		if u.code, err = code.New(code.Config{CacheDir: filepath.Join(a.cfg.StateDir, codeCache), KeepDir: u.keepDir(state),
			Cache: cache, GameDir: uc.GameDir, Link: a.codeLink, HTTP: a.cfg.CodeHTTP, Idle: a.idle, Hold: u.slot.CodeHold,
			Changed: a.announceNow, Vacate: u.slot.Vacate, Cleaned: a.configureAgain,
			Logs: u.launcherLogs, Ports: uc.GamePorts, Log: u.log.With("part", "code")}); err != nil {
			return err
		}
		units = append(units, u)
	}
	a.units = units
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
func (a *Agent) idle() bool {
	return !slices.ContainsFunc(a.units, func(u *unit) bool { return !u.slot.Idle() })
}

// draining reports whether the slot drains: fleet drains every unit at once.
func (a *Agent) draining() bool { return a.units[0].slot.Draining() }

// drain starts or stops draining every unit.
func (a *Agent) drain(on bool) error {
	return a.each(func(u *unit) error { return u.slot.SetDrain(on) })
}

// testing holds every unit from Ready, or lets it go.
func (a *Agent) testing(on bool) {
	for _, u := range a.units {
		u.slot.Testing(on)
	}
}

// restart asks every game to exit with code 0.
func (a *Agent) restart(now bool) error {
	return a.each(func(u *unit) error { return u.slot.RequestRestart(now) })
}

// each runs f on every unit, whatever fails.
func (a *Agent) each(f func(*unit) error) error {
	var errs []error
	for _, u := range a.units {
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

// publishLogs sends a batch of the unit's log lines and crash dumps on slot.<id>.logs.
func (u *unit) publishLogs(b *natsapi.LogBatch) {
	b.Unit = uint32(u.n) //nolint:gosec // a few containers
	u.a.publishLogs(b)
}
