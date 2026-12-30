package gameapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// The agent keeps the matches it holds in its own volume (Config.StateDir, /var/lib/agent), so that after a restart,
// its container restarted by FluxOS or crashed, it re-adopts those its game still holds (arena plan P2.3 T30, D29;
// contract 1.1, Agent restarts). New reads the file before the agent's first announce, so allocator sees the slot hold
// them throughout (D28); the game's first heartbeat then says which it still holds, and the others end with reason
// AgentRestarted. A level 0 game sends no heartbeat: its match is kept, and ends by its files as before.
//
// What can go wrong, and what happens:
//   - a crash mid-write: the file is written whole to stateFile.tmp, synced, and renamed over stateFile, so it holds
//     the old state or the new, never half; a stray .tmp is removed at start;
//   - a file that does not parse, or of a format this agent does not know (a newer agent's, after a downgrade), or of
//     another slot: ignored with a warning, as if there were none; the next save replaces it;
//   - a match the game ended while the agent was down: the game retries match/ended, which ends it as usual; one it
//     dropped without that is missing from its first heartbeat and ends with AgentRestarted;
//   - a game that restarted too: its hello ends every match the agent held (game_restarted); a game that sends nothing
//     trips the watchdog, counted from the agent's start, not from the match's;
//   - clock jumps: nothing restored is compared with the wall clock; the confirmation time and the watchdog restart
//     from the agent's start;
//   - an unwritable volume: the agent goes on without it (a match is never refused for it), logs the failure once,
//     and removes the file it can no longer keep current, so a restart forgets the matches, as before 1.1, rather
//     than adopting stale ones.

// stateFile is the file in Config.StateDir; stateFormat the version of its format, raised when the format changes in
// a way an older reader would misread (a reader ignores a format it does not know).
const (
	stateFile   = "matches.json"
	stateFormat = 1
	// stateDirMode is the state folder's mode when the agent makes it: the agent's alone, as its key is there.
	stateDirMode = 0o700
)

// AgentRestarted is the reason a match ends with when, after the agent restarted, the game's first heartbeat does
// not list it (contract 1.1).
const AgentRestarted = "agent_restarted"

// GameRestarted is the reason the matches of a game's process end with when its next one says hello.
const GameRestarted = "game_restarted"

// savedState is stateFile.
type savedState struct {
	Format int    `json:"format"`
	SlotID string `json:"slotId"`
	// SavedAt is for people reading the file; it is never compared with the clock.
	SavedAt time.Time `json:"savedAt"`
	// Seq is the last match context's seq: a match after the restart gets a higher one (agent.yaml, MatchContext).
	Seq int64 `json:"seq"`
	// SlotConfig is fleet's slot config, protobuf: the recycle policy, readiness and settings, used until fleet sends
	// it again. The slot takes no match before that.
	SlotConfig []byte       `json:"slotConfig,omitempty"`
	Game       savedGame    `json:"game"`
	Matches    []savedMatch `json:"matches"`
	// Dropping are the matches the agent ended and that the game still listed (empty.go, endmatch.go): they keep their ports. An older
	// reader ignores them.
	Dropping []savedMatch `json:"dropping,omitempty"`
}

// savedGame is what the agent knows of the game process.
type savedGame struct {
	Helloed   bool `json:"helloed"`
	Level     int  `json:"level"`
	Level0    bool `json:"level0"`
	GameReady bool `json:"gameReady"`
	AwaitExit bool `json:"awaitExit"`
	// Drain is read from older files and ignored: after a restart the slot drains only when fleet says so again
	// (arena plan P2.2 Q17, the owner's answer, 2026-12-20). It is no longer written.
	Drain   bool `json:"drain,omitempty"`
	Restart bool `json:"restart"`
	// Matches is the most matches the game said it runs at once (contract 1.3), 0 when it did not; an older reader
	// ignores it. The build's own number is in SlotConfig.
	Matches int `json:"matches,omitempty"`
	// Hears is how the game hears of kicks and ends (kick.go); an older reader ignores it, and one from an older agent says it does not.
	Hears hearing `json:"hears,omitzero"`
	// Counted, Checked, HelloedAt and AwaitFrom are the Slot's fields of these names (empty.go, exit.go); an older reader
	// ignores them.
	Counted   bool      `json:"counted,omitempty"`
	Checked   bool      `json:"checked,omitempty"`
	HelloedAt time.Time `json:"helloedAt,omitzero"`
	AwaitFrom time.Time `json:"awaitFrom,omitzero"`
}

// savedMatch is one match the slot holds: its context (its players and allocatedAt, its start, among them), whether
// the game confirmed it and took it from the long-poll, and its players at the last save.
type savedMatch struct {
	Context   agentapi.MatchContext `json:"context"`
	Confirmed bool                  `json:"confirmed"`
	Taken     bool                  `json:"taken"`
	Players   int                   `json:"players"`
	// Seats are the seats given after its allocation (contract 1.2); an older reader ignores them.
	Seats []agentapi.SeatNotice `json:"seats,omitempty"`
	// Comms are whom its voice and text reach, once the game said so (contract 1.5); an older reader ignores them.
	Comms *agentapi.MatchComms `json:"comms,omitempty"`
	// Joined are the players in it whose seats were checked, and ConfirmedAt when its game confirmed it; an older reader
	// ignores them.
	Joined []string `json:"joined,omitempty"`
	// Kicked are the players kicked from it, and whether its game was told; an older reader ignores them.
	Kicked      map[string]bool `json:"kicked,omitempty"`
	ConfirmedAt time.Time       `json:"confirmedAt,omitzero"`
	// Ending is the request to end it; an older reader ignores it, and its game then plays on.
	Ending *savedEnding `json:"ending,omitempty"`
}

// saver orders the writes of stateFile: each save takes a generation under s.mu, and a write older than the last
// one written is skipped.
type saver struct {
	gen     uint64 // the last generation taken; s.mu guards it
	written uint64 // the last generation written or skipped; mu guards it and the fields below
	failing bool   // the last write failed: logged once until one succeeds
}

// save writes the slot's state to stateFile, when the agent keeps one. Called after every change to what it holds
// and without s.mu.
func (s *Slot) save() {
	s.mu.Lock()
	dir := s.cfg.StateDir
	if dir == "" {
		s.mu.Unlock()
		return
	}
	s.saver.gen++
	gen := s.saver.gen
	st := s.snapshot()
	s.mu.Unlock()
	b, err := json.Marshal(st)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if gen <= s.saver.written {
		return // a newer state is on disk already
	}
	s.saver.written = gen
	if err == nil {
		err = writeFile(dir, stateFile, b)
	}
	if err != nil {
		if !s.saver.failing {
			s.cfg.Log.Error("gameapi: the matches cannot be kept for a restart", "dir", dir, "err", err)
		}
		s.saver.failing = true
		if rerr := os.Remove(filepath.Join(dir, stateFile)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			s.cfg.Log.Error("gameapi: a stale state file stays", "err", rerr)
		}
		return
	}
	if s.saver.failing {
		s.cfg.Log.Info("gameapi: the matches are kept for a restart again", "dir", dir)
	}
	s.saver.failing = false
}

// snapshot is the slot's state as saved. s.mu is held.
func (s *Slot) snapshot() savedState {
	st := savedState{Format: stateFormat, SlotID: s.cfg.SlotID, SavedAt: s.cfg.Now().UTC(), Seq: s.seq,
		Game: savedGame{Helloed: s.helloed, Level: s.level, Level0: s.level0, GameReady: s.gameReady,
			AwaitExit: s.awaitExit, Restart: s.restart, Matches: s.gameMatches, Counted: s.counted, Checked: s.checked,
			HelloedAt: s.helloedAt, AwaitFrom: s.awaitFrom, Hears: s.hears}, Matches: []savedMatch{}}
	if s.sc != nil {
		st.SlotConfig, _ = proto.Marshal(s.sc)
	}
	for _, m := range s.matches {
		var kicked map[string]bool
		if len(m.kicked) > 0 {
			kicked = make(map[string]bool, len(m.kicked))
			for p, k := range m.kicked {
				kicked[p] = k.told
			}
		}
		st.Matches = append(st.Matches, savedMatch{Kicked: kicked, Context: m.ctx, Confirmed: m.confirmed, Taken: m.taken, Players: m.players,
			Seats: slices.Clone(m.seats), Comms: m.comms, Joined: slices.Sorted(maps.Keys(m.joined)), ConfirmedAt: m.confirmedAt, Ending: m.ending.save()})
	}
	for _, m := range s.dropping {
		st.Dropping = append(st.Dropping, savedMatch{Context: m.ctx, Confirmed: true, Taken: true, Ending: m.ending.save()})
	}
	slices.SortFunc(st.Matches, func(a, b savedMatch) int { return cmp.Compare(a.Context.Seq, b.Context.Seq) })
	return st
}

// writeFile writes dir/name through name.tmp, a sync and a rename, then syncs dir, so a crash leaves the old file or
// the new one.
func writeFile(dir, name string, b []byte) error {
	tmp := filepath.Join(dir, name+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, privateMode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// restore reads stateFile and takes back what it holds, before the slot serves or announces anything. A match it
// cannot take back is left out and logged; a file it cannot use is ignored.
func (s *Slot) restore() {
	if s.cfg.StateDir == "" {
		return
	}
	if err := os.MkdirAll(s.cfg.StateDir, stateDirMode); err != nil {
		s.cfg.Log.Error("gameapi: the matches cannot be kept for a restart", "dir", s.cfg.StateDir, "err", err)
		return
	}
	path := filepath.Join(s.cfg.StateDir, stateFile)
	_ = os.Remove(path + ".tmp") // a write a crash cut short
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var st savedState
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	switch {
	case err != nil:
		s.cfg.Log.Warn("gameapi: the state file is ignored", "file", path, "err", err)
		return
	case st.Format != stateFormat:
		s.cfg.Log.Warn("gameapi: the state file is of another format and is ignored", "file", path, "format", st.Format, "want", stateFormat)
		return
	case st.SlotID != s.cfg.SlotID:
		s.cfg.Log.Warn("gameapi: the state file is another slot's and is ignored", "file", path, "slot", st.SlotID)
		return
	}
	if len(st.SlotConfig) > 0 {
		var sc natsapi.SlotConfig
		if err := proto.Unmarshal(st.SlotConfig, &sc); err != nil {
			s.cfg.Log.Warn("gameapi: the saved slot config is ignored", "err", err)
		} else {
			s.sc, s.uid, s.gid = &sc, int(sc.GetGameUid()), int(sc.GetGameGid())
			s.tun = s.cfg.tunables().with(sc.GetSettings())
		}
	}
	g := st.Game
	s.seq, s.helloed, s.level, s.level0, s.gameReady = st.Seq, g.Helloed, g.Level, g.Level0, g.GameReady
	// A saved drain (g.Drain, older files) is not restored: fleet's word decides, and fleet tells a slot it drains
	// again when its agent announces undrained (arena plan P2.2 Q17). A move's redeployed agent keeps its volume and
	// must start undrained (P1.3 F34, D58).
	s.awaitExit, s.restart, s.gameMatches = g.AwaitExit, g.Restart, g.Matches
	s.counted, s.checked, s.helloedAt, s.awaitFrom = g.Counted, g.Checked, g.HelloedAt, g.AwaitFrom
	s.hears = g.Hears
	s.restoredAt = s.cfg.Now()
	if (s.awaitExit || s.restart) && s.awaitFrom.IsZero() { // an older agent's state: an exit of long ago is not the one waited for
		s.awaitFrom = s.restoredAt
	}
	verify := !s.level0 // a level 0 game sends no heartbeat to check its match against
	var ids []string
	for _, sm := range st.Matches {
		if err := s.restorable(sm.Context); err != nil {
			s.cfg.Log.Warn("gameapi: a saved match is left out", "match", sm.Context.MatchId, "err", err)
			continue
		}
		id := sm.Context.MatchId
		m := &match{ctx: sm.Context, confirmed: sm.Confirmed, taken: sm.Taken, players: sm.Players, restored: verify,
			seats: sm.Seats, comms: sm.Comms, confirmedAt: sm.ConfirmedAt, ending: sm.Ending.from(s.restoredAt)}
		if m.confirmed && m.confirmedAt.IsZero() {
			m.confirmedAt = s.restoredAt
		}
		for _, p := range sm.Joined {
			if m.joined == nil {
				m.joined = map[string]bool{}
			}
			m.joined[p] = true
		}
		for p, told := range sm.Kicked {
			if m.kicked == nil {
				m.kicked = map[string]*kick{}
			}
			m.kicked[p] = &kick{told: told, heard: make(chan struct{})}
		}
		if !m.confirmed { // its confirmation time starts again: the game may have taken it just before the restart
			m.timer = time.AfterFunc(s.tun.confirm, func() { s.unconfirmed(id) })
		}
		if !m.taken {
			s.pending = append(s.pending, m.ctx)
		}
		s.matches[id] = m
		s.seq = max(s.seq, m.ctx.Seq)
		ids = append(ids, id)
	}
	for _, sm := range st.Dropping {
		if s.restorable(sm.Context) == nil {
			s.dropping[sm.Context.MatchId] = &match{ctx: sm.Context, emptySince: s.restoredAt, ending: sm.Ending.from(s.restoredAt)}
		}
	}
	s.adopting = verify && len(s.matches) > 0
	if len(ids) > 0 {
		s.cfg.Log.Info("gameapi: matches taken back after a restart", "matches", ids, "level0", s.level0,
			"savedAt", st.SavedAt)
	}
}

// restorable says why a saved match cannot be held again: no ID, a port that is not the slot's, or one another
// match holds. s.mu is held, or New has not returned.
func (s *Slot) restorable(c agentapi.MatchContext) error {
	switch {
	case c.MatchId == "" || c.MaxDurationS <= 0:
		return errors.New("no match ID or maximum duration")
	case s.matches[c.MatchId] != nil:
		return errors.New("saved twice")
	case s.level0 && len(s.matches) > 0:
		return errors.New("a level 0 game holds one match")
	}
	if err := s.checkPorts(&c); err != nil {
		return err
	}
	if g, _ := s.groupOf(Port{c.Port, c.ContainerPort}); s.holder(g) != nil {
		return fmt.Errorf("port %d is held by %s", c.Port, s.holder(g).ctx.MatchId)
	}
	return nil
}

// adopt settles the matches taken back after a restart against the game's first heartbeat, which lists the matches
// it holds: those listed are the slot's again, the others it took are over and are returned, to end with
// AgentRestarted. A match the game had not taken yet stays queued for the long-poll, or leaves the queue when the
// game lists it (it read match.json). s.mu is held.
func (s *Slot) adopt(listed map[string]bool) (gone []string) {
	if !s.adopting {
		return nil
	}
	s.adopting = false
	for id, m := range s.matches {
		if !m.restored {
			continue
		}
		m.restored = false
		switch {
		case listed[id] && !m.taken:
			m.taken = true
			s.pending = slices.DeleteFunc(s.pending, func(c agentapi.MatchContext) bool { return c.MatchId == id })
		case !listed[id] && m.taken:
			gone = append(gone, id)
		}
	}
	slices.Sort(gone)
	return gone
}
