package comms

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"
)

// textLabel is the data channel a player's text goes on, both ways, ordered and complete, a JSON object a message.
const textLabel = "chat"

// Why a message is refused.
const (
	refusedOff    = "off"          // text is off in this match
	refusedForm   = "invalid"      // not the form, or nothing to read in it
	refusedLong   = "too_long"     // over Limits.TextBytes
	refusedOften  = "rate_limited" // over Limits.Texts
	refusedFilter = "filtered"     // the word filter refuses it
)

// said is what a player sends: their own ID of the message comes back with it, or with why it was refused.
type said struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// idMax is the longest ID a player gives a message.
const idMax = 64

// The kinds of what a player gets on the channel.
const (
	typeMessage = "message"
	typeRefused = "refused" // the sender alone
	typeSpeaker = "speaker" // from now on the audio line named voice carries from's voice
	typeRenew   = "renew"   // the voices' keys changed: renew the pass now
	typeModes   = "modes"   // the game changed whom voice and text reach
)

// heard is what the players of the channel get, the sender too.
type heard struct {
	Type string `json:"type"`
	// ID is the sender's own, for the sender alone.
	ID   string    `json:"id,omitempty"`
	Seq  uint64    `json:"seq,omitempty"`
	From string    `json:"from,omitempty"`
	Text string    `json:"text,omitempty"`
	Team bool      `json:"team,omitempty"` // only the sender's team reads it
	At   time.Time `json:"at,omitzero"`
	Why  string    `json:"why,omitempty"`
	// Voice is the audio line (its mid) of a speaker.
	Voice string `json:"voice,omitempty"`
	// Modes are whom voice and text reach now.
	Modes *Modes `json:"modes,omitempty"`
}

// window counts what one player sent since start.
type window struct {
	start time.Time
	n     int
}

func (r *Room) chat(p *peer, d *webrtc.DataChannel) {
	if d.Label() != textLabel {
		_ = d.Close()
		return
	}
	d.OnOpen(func() { p.text.Store(d); r.greet(p) })
	d.OnMessage(func(m webrtc.DataChannelMessage) { r.say(p, m.Data) })
}

// say gives a player's message to everyone in its channel, or tells the player why not.
func (r *Room) say(p *peer, b []byte) {
	var in said
	bad := json.Unmarshal(b, &in) != nil || len(in.ID) > idMax
	if bad {
		in.ID = ""
	}
	out := heard{Type: typeMessage, From: p.id, Text: in.Text}
	r.mu.Lock()
	mode := r.modes.Text
	channel, on := mode.reaches(p)
	now := r.now()
	why := ""
	switch {
	case r.peers[p.id] != p:
		r.mu.Unlock()
		return // removed, or replaced by a newer connection
	case !on || r.limits.TextBytes <= 0: // the game may not have text at all
		why = refusedOff
	case !r.within(p.id, now): // what is refused counts too
		why = refusedOften
	case bad || !readable(in.Text):
		why = refusedForm
	case len(in.Text) > r.limits.TextBytes:
		why = refusedLong
	default:
		ok := false
		if out.Text, ok = r.limits.Filter.apply(in.Text); !ok {
			why = refusedFilter
		}
	}
	var to []*peer
	if why == "" {
		r.last++
		out.Seq, out.At, out.Team = r.last, now.UTC(), channel != ""
		for _, q := range r.peers {
			if c, _ := mode.reaches(q); q != p && c == channel {
				to = append(to, q)
			}
		}
	} else {
		out = heard{Type: typeRefused, Why: why}
	}
	// Sent under the lock, so that everyone reads the messages in the order of their numbers.
	for _, q := range to {
		r.write(q, out)
	}
	out.ID = in.ID
	r.write(p, out)
	r.mu.Unlock()
}

// within counts a message of the player and reports whether it is within the limit. With r.mu held.
func (r *Room) within(player string, now time.Time) bool {
	if r.limits.Texts <= 0 {
		return true
	}
	w := r.sent[player]
	if w == nil {
		w = &window{}
		r.sent[player] = w
	}
	if now.Sub(w.start) >= r.limits.TextEvery {
		*w = window{start: now}
	}
	w.n++
	return w.n <= r.limits.Texts
}

// write queues a message for q. One who reads too slowly is cut off, and may join again.
func (r *Room) write(q *peer, h heard) {
	d := q.text.Load()
	if d == nil {
		return // only voice, or not open yet
	}
	b, err := json.Marshal(h)
	if err != nil {
		return
	}
	if d.BufferedAmount()+uint64(len(b)) > uint64(r.limits.TextQueue) { //nolint:gosec // a setting, not negative
		go func() { _ = q.pc.Close() }()
		return
	}
	_ = d.SendText(string(b))
}

// readable checks what a player wrote: UTF-8 with something to read in it, and no control character but a line's end and
// a tab, as the platform's chat does.
func readable(s string) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
}

// Filter is the game's word filter: the words of its list, in lower case, found whole and in any case. It works as the
// platform's chat does (arena, internal/chat/filter.go).
type Filter struct {
	Words  map[string]bool
	Links  bool // found too
	Refuse bool // the message, instead of stars over the word
}

var link = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.)\S+`)

func (f Filter) apply(s string) (string, bool) {
	found := false
	if f.Links {
		s = link.ReplaceAllStringFunc(s, func(l string) string { found = true; return strings.Repeat("*", utf8.RuneCountInString(l)) })
	}
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) }
	var out strings.Builder
	for s != "" {
		in := strings.IndexFunc(s, inWord)
		if in < 0 {
			in = len(s)
		}
		out.WriteString(s[:in])
		s = s[in:]
		end := strings.IndexFunc(s, func(r rune) bool { return !inWord(r) })
		if end < 0 {
			end = len(s)
		}
		word := s[:end]
		s = s[end:]
		if word != "" && f.Words[strings.ToLower(word)] {
			found = true
			word = strings.Repeat("*", utf8.RuneCountInString(word))
		}
		out.WriteString(word)
	}
	return out.String(), !found || !f.Refuse
}
