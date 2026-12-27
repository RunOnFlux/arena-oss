package platform

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The platform's limits on saves, at the values a game starts with (docs/web-sdk.md).
const (
	saveMaxBytes    = 256 << 10
	savesPerPlayer  = 8
	slotsPerPlayer  = 64
	slotMaxLength   = 64
	writesPerPlayer = 60
	writesWindow    = time.Minute
	serverSlot      = "server-" // starts a slot only the studio's backend writes
)

// saved is a slot of one player: its save, or, deleted, only its version, which goes on when the slot is written again.
type saved struct {
	Player    string    `json:"playerId"`
	Slot      string    `json:"slot"`
	Version   uint32    `json:"version"`
	Size      int       `json:"size,omitzero"`
	UpdatedAt time.Time `json:"updatedAt"`
	Blob      []byte    `json:"blob,omitempty"`
	deleted   bool
}

// head is the save without its content, as a list and a write answer it.
func (s saved) head() saved { s.Blob = nil; return s }

// saves are the players' saves of this run, by player and slot.
type saves struct {
	players map[string]map[string]*saved
	writes  map[string]int // in the window that began at since
	since   time.Time
}

func newSaves() saves {
	return saves{players: map[string]map[string]*saved{}, writes: map[string]int{}}
}

// expect is what a write or a deletion says of the save it replaces.
type expect struct {
	version   *uint32
	overwrite bool
}

func (e expect) check() *refusal {
	if (e.version == nil) == !e.overwrite {
		return invalid("say what is replaced: expectedVersion with the version you read, or overwrite: true, and not both")
	}
	return nil
}

func conflict(format string, a ...any) *refusal {
	return refuse(http.StatusConflict, "version_conflict", format, a...)
}

func full(code, format string, a ...any) *refusal {
	return refuse(http.StatusTooManyRequests, code, format, a...)
}

// savesOf reads whose saves a call names: a player reaches only their own. A slot is checked when the path has one.
func savesOf(c caller, r *http.Request, write bool) (slot string, no *refusal) {
	if r.PathValue("playerId") != c.player {
		return "", refuse(http.StatusForbidden, "permission_denied", "a player reaches only their own saves")
	}
	if !strings.HasSuffix(r.Pattern, "{slot}") {
		return "", nil
	}
	slot = r.PathValue("slot")
	if slot == "" || len(slot) > slotMaxLength || strings.Trim(slot, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return "", invalid("a slot's name has 1 to %d characters of a-z 0-9 - _", slotMaxLength)
	}
	if write && strings.HasPrefix(slot, serverSlot) {
		return "", refuse(http.StatusForbidden, "permission_denied", "a slot whose name starts with %s is written with a server key only", serverSlot)
	}
	return slot, nil
}

// live is the save in a slot, or nil.
func (s *saves) live(player, slot string) *saved {
	if v := s.players[player][slot]; v != nil && !v.deleted {
		return v
	}
	return nil
}

func (p *Platform) listSaves(c caller, r *http.Request, _ []byte) (any, *refusal) {
	if _, no := savesOf(c, r, false); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out struct {
		Saves []saved `json:"saves,omitempty"`
	}
	for _, slot := range slices.Sorted(maps.Keys(p.saves.players[c.player])) {
		if v := p.saves.live(c.player, slot); v != nil {
			out.Saves = append(out.Saves, v.head())
		}
	}
	return out, nil
}

func (p *Platform) getSave(c caller, r *http.Request, _ []byte) (any, *refusal) {
	slot, no := savesOf(c, r, false)
	if no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.saves.live(c.player, slot)
	if v == nil {
		return nil, refuse(http.StatusNotFound, "not_found", "the slot holds no save")
	}
	return map[string]saved{"save": *v}, nil
}

func (p *Platform) putSave(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Blob            *[]byte `json:"blob"`
		ExpectedVersion *uint32 `json:"expectedVersion"`
		Overwrite       bool    `json:"overwrite"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	slot, no := savesOf(c, r, true)
	if no != nil {
		return nil, no
	}
	e := expect{in.ExpectedVersion, in.Overwrite}
	if no := e.check(); no != nil {
		return nil, no
	}
	if in.Blob == nil {
		return nil, invalid("blob is required: the save's content, base64 in JSON")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	v, no := p.saves.put(c.player, slot, *in.Blob, e, time.Now())
	if no != nil {
		return nil, no
	}
	return map[string]saved{"save": v.head()}, nil
}

// count counts a write of the player's data: a save, or a score they send.
func (s *saves) count(player string, now time.Time) *refusal {
	if now.Sub(s.since) >= writesWindow {
		s.since = now
		clear(s.writes)
	}
	if s.writes[player]++; s.writes[player] > writesPerPlayer {
		return full("writes_per_player", "a player's data is written at most %d times in %s: save less often", writesPerPlayer, writesWindow)
	}
	return nil
}

func (s *saves) put(player, slot string, blob []byte, e expect, now time.Time) (*saved, *refusal) {
	if no := s.count(player, now); no != nil {
		return nil, no
	}
	slots := s.players[player]
	at, held := slots[slot], 0
	for name := range slots {
		if s.live(player, name) != nil {
			held++
		}
	}
	here := s.live(player, slot)
	switch {
	case here == nil && e.version != nil && *e.version != 0:
		return nil, conflict("the slot holds no save: another device deleted it, or it was never written")
	case here != nil && e.version != nil && *e.version != here.Version:
		return nil, conflict("the save is at version %d: read it, decide which to keep, and write again", here.Version)
	case len(blob) > saveMaxBytes:
		return nil, full("saves_max_bytes", "a save has at most %d bytes in this game, and this one %d", saveMaxBytes, len(blob))
	case here == nil && held >= savesPerPlayer:
		return nil, full("saves_max_per_player", "a player has at most %d saves in this game: delete one first", savesPerPlayer)
	case at == nil && len(slots) >= slotsPerPlayer:
		return nil, full("saves_max_slots", "a player uses at most %d slot names in this game, deleted saves included: write to one used before", slotsPerPlayer)
	}
	next := &saved{Player: player, Slot: slot, Version: 1, Size: len(blob), UpdatedAt: now.UTC(), Blob: blob}
	if at != nil {
		next.Version = at.Version + 1
	}
	if slots == nil {
		slots = map[string]*saved{}
		s.players[player] = slots
	}
	slots[slot] = next
	return next, nil
}

func (p *Platform) deleteSave(c caller, r *http.Request, _ []byte) (any, *refusal) {
	var e expect
	q := r.URL.Query()
	if v, ok := q["overwrite"]; ok {
		on, err := strconv.ParseBool(v[0])
		if err != nil {
			return nil, invalid("query parameter overwrite is not true or false")
		}
		e.overwrite = on
	}
	if v, ok := q["expectedVersion"]; ok {
		n, err := strconv.ParseUint(v[0], 10, 32)
		if err != nil {
			return nil, invalid("the query does not fit the operation: expectedVersion %q", v[0])
		}
		version := uint32(n)
		e.version = &version
	}
	slot, no := savesOf(c, r, true)
	if no != nil {
		return nil, no
	}
	if no := e.check(); no != nil {
		return nil, no
	}
	if e.version != nil && *e.version == 0 {
		return nil, invalid("expectedVersion is the version you read, 1 or more")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch v := p.saves.live(c.player, slot); {
	case v == nil:
		return nil, refuse(http.StatusNotFound, "not_found", "the slot holds no save")
	case e.version != nil && *e.version != v.Version:
		return nil, conflict("the save is at version %d: read it, decide which to keep, and write again", v.Version)
	default:
		v.deleted, v.Blob, v.Size = true, nil, 0
	}
	return nil, nil
}

// one refuses a query with a parameter the operation does not have, or one given twice.
func one(q map[string][]string, takes []string) *refusal {
	for name, vals := range q {
		if slices.Contains(takes, name+many) {
			continue
		}
		if !slices.Contains(takes, name) {
			return invalid("unknown query parameter %s", name)
		}
		if len(vals) != 1 {
			return invalid("query parameter %s is given more than once", name)
		}
	}
	return nil
}
