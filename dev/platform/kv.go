package platform

import (
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// The platform's limits on a player's keys, at the values a game starts with (docs/web-sdk.md).
const (
	valueMaxBytes = 16 << 10
	keysPerPlayer = 100
	keysPerPage   = 100
	keyMaxLength  = 128
	serverKeys    = "server-" // starts a key only the studio's backend writes
	keyLetters    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-.:"
)

// keyValue is one key of a player, its value the JSON text it was sent as.
type keyValue struct {
	Key       string    `json:"key"`
	JSON      string    `json:"json,omitzero"`
	Size      int       `json:"size"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// keyOf reads which key a call names; a player reaches only their own.
func keyOf(c caller, r *http.Request, write bool) (string, *refusal) {
	name := r.PathValue("key")
	switch {
	case r.PathValue("playerId") != c.player:
		return "", refuse(http.StatusForbidden, "permission_denied", "a player reaches only their own data")
	case name == "" || len(name) > keyMaxLength || strings.Trim(name, keyLetters) != "" || name == "." || name == "..":
		return "", invalid("a key has 1 to %d characters of A-Z a-z 0-9 _ - . :", keyMaxLength)
	case write && strings.HasPrefix(name, serverKeys):
		return "", refuse(http.StatusForbidden, "permission_denied", "a key that starts with %s is written with a server key only", serverKeys)
	}
	return name, nil
}

func (p *Platform) listKeys(c caller, r *http.Request, _ []byte) (any, *refusal) {
	if r.PathValue("playerId") != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player reaches only their own data")
	}
	q := r.URL.Query()
	prefix, after := q.Get("prefix"), ""
	if len(prefix) > keyMaxLength || strings.Trim(prefix, keyLetters) != "" {
		return nil, invalid("a prefix has the characters of a key")
	}
	size, no := number(q, "pageSize", 32)
	if no != nil || size < 0 {
		return nil, invalid("the query does not fit the operation: pageSize")
	}
	if size == 0 || size > keysPerPage {
		size = keysPerPage
	}
	if t := q.Get("pageToken"); t != "" {
		b, err := base64.RawURLEncoding.DecodeString(t)
		if after = string(b); err != nil || after == "" || strings.Trim(after, keyLetters) != "" {
			return nil, invalid("the page token is not one of this list's")
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out struct {
		Entries []keyValue `json:"entries,omitempty"`
		Next    string     `json:"nextPageToken,omitzero"`
	}
	for _, name := range slices.Sorted(maps.Keys(p.keys[c.player])) {
		if name <= after || !strings.HasPrefix(name, prefix) {
			continue
		}
		if len(out.Entries) == int(size) {
			out.Next = base64.RawURLEncoding.EncodeToString([]byte(out.Entries[size-1].Key))
			break
		}
		out.Entries = append(out.Entries, p.keys[c.player][name])
	}
	return out, nil
}

func (p *Platform) getKey(c caller, r *http.Request, _ []byte) (any, *refusal) {
	name, no := keyOf(c, r, false)
	if no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.keys[c.player][name]
	if !ok {
		return nil, refuse(http.StatusNotFound, "not_found", "the player has no such key")
	}
	return map[string]keyValue{"entry": v}, nil
}

func (p *Platform) setKey(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		JSON string `json:"json"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	name, no := keyOf(c, r, true)
	if no != nil {
		return nil, no
	}
	// As the platform reads it: a name twice in an object, and half a surrogate pair, are JSON.
	if !jsontext.Value(in.JSON).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) {
		return nil, invalid(`json is required: the value as JSON text, such as 5, "red" with its quotes, or {"gold":5}`)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if no := p.saves.count(c.player, now); no != nil {
		return nil, no
	}
	mine := p.keys[c.player]
	if len(in.JSON) > valueMaxBytes {
		return nil, full("resource_exhausted", "kv.maxValueBytes: a key's value has at most %d bytes in this game, and this one %d", valueMaxBytes, len(in.JSON))
	}
	if _, ok := mine[name]; !ok && len(mine) >= keysPerPlayer {
		return nil, full("resource_exhausted", "kv.maxKeys: a player has at most %d keys in this game: delete one first", keysPerPlayer)
	}
	if mine == nil {
		mine = map[string]keyValue{}
		p.keys[c.player] = mine
	}
	v := keyValue{Key: name, JSON: in.JSON, Size: len(in.JSON), UpdatedAt: now.UTC()}
	mine[name] = v
	v.JSON = ""
	return map[string]keyValue{"entry": v}, nil
}

func (p *Platform) deleteKey(c caller, r *http.Request, _ []byte) (any, *refusal) {
	name, no := keyOf(c, r, true)
	if no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.keys[c.player][name]; !ok {
		return nil, refuse(http.StatusNotFound, "not_found", "the player has no such key")
	}
	delete(p.keys[c.player], name)
	return nil, nil
}

// pollSeconds is how soon a client asks for the live config again: sooner than on the platform, so a change to the file is
// seen while you look.
const pollSeconds = 5

const configMaxBytes = 64 << 10

// live is the live config: the file's text as it last held a JSON object, and a version that goes up with each change of it.
type live struct {
	version uint32
	values  jsontext.Value
}

// ReadLiveConfig reads a live config's file, a JSON object.
func ReadLiveConfig(file string) (jsontext.Value, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var values map[string]jsontext.Value
	if err = json.Unmarshal(b, &values); err == nil && values == nil {
		err = errors.New("it holds null")
	}
	if err != nil {
		return nil, fmt.Errorf("%s is not a JSON object, such as {\"speed\": 5}: %w", file, err)
	}
	v := jsontext.Value(b)
	if err := v.Compact(); err != nil {
		return nil, err
	}
	if len(v) > configMaxBytes {
		return nil, fmt.Errorf("%s has %d bytes as compact JSON, and a live config at most %d", file, len(v), configMaxBytes)
	}
	return v, nil
}

func (p *Platform) getConfig(_ caller, r *http.Request, _ []byte) (any, *refusal) {
	held, no := number(r.URL.Query(), "version", 32)
	if no != nil || held < 0 {
		return nil, invalid("the query does not fit the operation: version")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.c.LiveConfig != "" {
		// A file that is being written, or has a mistake, changes nothing until it is right again.
		if v, err := ReadLiveConfig(p.c.LiveConfig); err == nil && string(v) != string(p.live.values) {
			p.live.values = v
			p.live.version++
		}
	}
	var out struct {
		Version     uint32         `json:"version,omitzero"`
		Values      jsontext.Value `json:"values,omitzero"`
		Unchanged   bool           `json:"unchanged,omitzero"`
		PollSeconds uint32         `json:"pollSeconds"`
	}
	out.Version, out.PollSeconds = p.live.version, pollSeconds
	switch {
	case p.live.version == 0:
		out.Values = jsontext.Value("{}")
	case int64(held) == int64(p.live.version):
		out.Unchanged = true
	default:
		out.Values = p.live.values
	}
	return out, nil
}
