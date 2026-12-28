package code

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// A server that works for one game after another (arena plan P2.8 quick start D9, D13). The slot config names whom it works
// for (SlotCode.tenancy). When that changes: the matches end, the launcher removes everything of the old user, the agent
// removes the version's files from the volume and draws another user, and the agent's own side (Config.Cleaned) replaces
// the secrets. Only then may a version start. The tenancy is kept with the user in the cache folder, and changes there last,
// so an agent that restarts half-way starts the clean-up over.

// tenancyFile keeps the tenancy and its user in the cache folder, so a restarted agent gives the game the same one.
const tenancyFile = "tenancy.json"

type tenancy struct {
	UID int
	// For is whom the server works for; empty for one that was never told.
	For string `json:",omitempty"`
}

// kept is the tenancy in the cache folder, read once. m.mu is held.
func (m *Manager) kept() tenancy {
	if !m.tenancyRead {
		m.tenancyRead = true
		if b, err := os.ReadFile(filepath.Join(m.cfg.KeepDir, tenancyFile)); err == nil {
			_ = json.Unmarshal(b, &m.tenant)
		}
	}
	return m.tenant
}

// keep records t. m.mu is held.
func (m *Manager) keep(t tenancy) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	p := filepath.Join(m.cfg.KeepDir, tenancyFile)
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	m.tenant, m.tenancyRead = t, true
	return nil
}

// User is the slot's tenancy user (and group): drawn once from the launcher's range for each tenancy and kept, so a
// restarted agent gives the game the same one.
func (m *Manager) User(ls *natsapi.LauncherSettings) (int, error) {
	others := m.others()
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.kept()
	uid, err := drawUser(ls, t.UID, others)
	if err != nil || uid == t.UID {
		return uid, err
	}
	t.UID = uid
	return uid, m.keep(t)
}

// others are the users of the slot's other containers. A game never shares one with its neighbour: the kernel counts a
// user's processes (RLIMIT_NPROC) over every container of the machine, so one could use up the other's.
func (m *Manager) others() (uids []int) {
	for _, o := range m.cfg.Cache.all() {
		if o != m {
			uids = append(uids, o.Tenancy())
		}
	}
	return uids
}

// drawUser is have while it is in the launcher's range, else a user of the range other than those of not, while it has one.
func drawUser(ls *natsapi.LauncherSettings, have int, not []int) (int, error) {
	first, last := int(ls.GetUserFirst()), int(ls.GetUserLast())
	if first <= 0 || last < first {
		return 0, fmt.Errorf("the launcher's user range %d-%d is not valid", first, last)
	}
	if have >= first && have <= last {
		return have, nil
	}
	uid := first + rand.IntN(last-first+1) //nolint:gosec // spreads tenancies; not a secret
	for range min(len(not), last-first) {
		if slices.Contains(not, uid) {
			uid = first + (uid-first+1)%(last-first+1)
		}
	}
	return uid, nil
}

// Tenancy is the slot's user once drawn, 0 before.
func (m *Manager) Tenancy() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kept().UID
}

// For is whom the server works for as the agent has kept it, "" for one that was never told.
func (m *Manager) For() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kept().For
}

// Vacated reports whether nothing of another tenancy than sc's is on the server: before it, no secret of sc's may be
// written there.
func (m *Manager) Vacated(sc *natsapi.SlotCode) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.leaves(sc)
}

// leaves reports whether the server still works for another than sc names. One that was never told whom it works for,
// from before tenancies, takes sc's as its own. m.mu is held.
func (m *Manager) leaves(sc *natsapi.SlotCode) bool {
	t := m.kept()
	return sc.GetTenancy() != "" && t.For != "" && t.For != sc.GetTenancy()
}

// vacate ends the last tenancy when sc names another, a step a call: nil once the server is sc's.
func (m *Manager) vacate(sc *natsapi.SlotCode) error {
	sha := sc.GetSha256()
	m.mu.Lock()
	t, leaves := m.kept(), m.leaves(sc)
	if !leaves {
		var err error
		if sc.GetTenancy() != "" && t.For == "" {
			t.For = sc.GetTenancy()
			err = m.keep(t)
		}
		m.mu.Unlock()
		return err
	}
	cleaning := m.desired.Action == launcherapi.ActionClean && m.desired.UID == t.UID
	a, seen, gen := m.actual, m.seen, m.desired.Generation
	m.mu.Unlock()
	switch {
	case !m.cfg.Idle():
		m.set(sha, natsapi.CodeState_STATE_WAITING, "", "the slot holds a match; the server is cleaned after it")
		return errWait
	case len(m.launcherKey()) == 0:
		m.set(sha, natsapi.CodeState_STATE_FAILED, reasonNoKey, "the slot's secrets carry no launcher key yet")
		return fail(reasonNoKey, false, errors.New("no launcher key"))
	case t.UID == 0: // no version ever ran
	case !cleaning:
		m.set(sha, natsapi.CodeState_STATE_CLEANING, "", "")
		m.desire(launcherapi.Desired{Action: launcherapi.ActionClean, UID: t.UID, GID: t.UID, Settings: launcherSettings(sc.GetLauncher())})
		return errWait
	case a.Generation == gen && a.State == launcherapi.StateFailed:
		m.set(sha, natsapi.CodeState_STATE_FAILED, reasonNotClean, a.Reason+": "+a.Detail)
		return fail(reasonNotClean, true, errors.New(a.Detail))
	case a.Generation != gen || a.State != launcherapi.StateClean:
		if lost := sc.GetLauncherLost().AsDuration(); lost > 0 && m.cfg.Now().Sub(seen) > lost {
			m.set(sha, natsapi.CodeState_STATE_FAILED, reasonLauncherLost, "the launcher has not called since "+seen.Format(time.RFC3339))
		}
		return errWait
	}
	err := m.dropCode()
	if err == nil {
		err = m.cfg.Vacate()
	}
	if err != nil {
		m.set(sha, natsapi.CodeState_STATE_FAILED, reasonNotClean, err.Error())
		return fail(reasonNotClean, true, err)
	}
	var uid int
	uid, err = drawUser(sc.GetLauncher(), 0, append(m.others(), t.UID))
	if err != nil {
		return fail("volume", false, err)
	}
	m.mu.Lock()
	m.running, m.vacant, m.cleaned = "", true, m.cfg.Now()
	err = m.keep(tenancy{UID: uid, For: sc.GetTenancy()})
	m.mu.Unlock()
	if err != nil {
		return fail("volume", false, err)
	}
	m.cfg.Log.Info("code: the server is clean", "for", sc.GetTenancy())
	m.cfg.Cleaned()
	return nil
}

// dropCode removes every version from the game's volume.
func (m *Manager) dropCode() error {
	root, err := os.OpenRoot(m.cfg.GameDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(filepath.Join(".arena", "code"))
}

// Settled says the secrets of the config's tenancy are in the volume: a version may start.
func (m *Manager) Settled() {
	m.mu.Lock()
	was := m.vacant
	m.vacant = false
	m.mu.Unlock()
	if was {
		m.Poke()
	}
}

// empty keeps a server with no code idle: nothing runs, and it is not Ready.
func (m *Manager) empty() error {
	m.mu.Lock()
	running, vacant := m.running, m.vacant
	m.running = ""
	m.mu.Unlock()
	if running != "" {
		m.desire(launcherapi.Desired{Action: launcherapi.ActionStop, Settings: launcherSettings(m.wanted().GetLauncher())})
	}
	if !vacant { // told only once the old secrets are gone too
		m.set("", natsapi.CodeState_STATE_EMPTY, "", "")
	}
	return errWait
}
