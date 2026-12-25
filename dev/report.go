package dev

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/dev/platform"
)

// The kinds of Event besides the matches' (platform.Formed, Joined, Turned, Left, Ended).
const (
	evPage    = "page"    // the page listens: URL, API, ClientKey
	evBuilt   = "built"   // the server was built: DurationMs
	evRunning = "running" // the server is ready for matches
	evStopped = "stopped" // the server ended, or was stopped: Message says why
	evError   = "error"   // Message, and Log with what was printed
)

// Event is one line of --json.
type Event struct {
	Time       time.Time      `json:"time"`
	Event      string         `json:"event"`
	URL        string         `json:"url,omitempty"`
	API        string         `json:"api,omitempty"`
	ClientKey  string         `json:"clientKey,omitempty"`
	MatchID    string         `json:"matchId,omitempty"`
	Queue      string         `json:"queue,omitempty"`
	Players    []string       `json:"players,omitempty"`
	How        string         `json:"how,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Results    map[string]any `json:"results,omitempty"`
	OK         *bool          `json:"ok,omitempty"`
	DurationS  *int           `json:"durationS,omitempty"`
	DurationMs int64          `json:"durationMs,omitempty"`
	Message    string         `json:"message,omitempty"`
	Log        []string       `json:"log,omitempty"`
}

// The most the page keeps.
const (
	keepLines   = 500
	keepMatches = 50
	keepTail    = 20 // lines of a server that stopped, shown with why
)

type logLine struct {
	N    int    `json:"n"`
	From string `json:"from"`
	Text string `json:"text"`
}

// shownMatch is a match as the page shows it.
type shownMatch struct {
	ID      string         `json:"id"`
	Players []string       `json:"players"`
	Here    []string       `json:"here"` // the players in it now
	At      time.Time      `json:"at"`
	Over    bool           `json:"over"`
	OK      bool           `json:"ok"`
	Reason  string         `json:"reason,omitempty"`
	Results map[string]any `json:"results,omitempty"`
}

// report tells what happens: on the output, as text or JSON, and to the page.
type report struct {
	out, log io.Writer
	json     bool

	mu      sync.Mutex
	server  string // what the server does now, in a few words
	trouble string // why a build failed or the server stopped, until one runs again
	n       int
	lines   []logLine
	matches []*shownMatch
}

// say tells an event.
func (r *report) say(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.Time = time.Now().UTC()
	switch e.Event {
	case evBuilt:
		r.trouble = ""
	case evRunning:
		r.server, r.trouble = "running", ""
	case evStopped:
		r.server = "stopped: " + e.Message
	case evError:
		r.trouble = strings.Join(append([]string{e.Message}, e.Log...), "\n")
	default:
		r.match(e)
	}
	if r.json {
		b, err := json.Marshal(e)
		if err != nil { // a result is JSON the server sent, and the rest is ours
			b = fmt.Appendf(nil, `{"event":"error","message":%q}`, err)
		}
		_, _ = fmt.Fprintf(r.out, "%s\n", b)
		return
	}
	for line := range strings.Lines(text(e)) {
		_, _ = fmt.Fprintf(r.out, "arena | %s\n", strings.TrimRight(line, "\r\n"))
	}
}

func (r *report) match(e Event) {
	i := slices.IndexFunc(r.matches, func(m *shownMatch) bool { return m.ID == e.MatchID })
	if e.Event == platform.Formed && i < 0 {
		r.matches = append(r.matches, &shownMatch{ID: e.MatchID, Players: e.Players, At: e.Time})
		if len(r.matches) > keepMatches {
			r.matches = r.matches[1:]
		}
		return
	}
	if i < 0 {
		return
	}
	m := r.matches[i]
	switch e.Event {
	case platform.Formed:
		for _, p := range e.Players {
			if !slices.Contains(m.Players, p) {
				m.Players = append(m.Players, p)
			}
		}
	case platform.Joined:
		if !slices.Contains(m.Here, e.Players[0]) {
			m.Here = append(m.Here, e.Players[0])
		}
	case platform.Left:
		m.Here = slices.DeleteFunc(m.Here, func(p string) bool { return p == e.Players[0] })
	case platform.Ended:
		m.Over, m.OK, m.Reason, m.Results, m.Here = true, *e.OK, e.Reason, e.Results, nil
	}
}

// doing is what the server does now, for the page.
func (r *report) doing(what string) {
	r.mu.Lock()
	r.server = what
	r.mu.Unlock()
	r.note(what)
}

// note tells a person something that is no event: with --json it goes beside the events.
func (r *report) note(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.out
	if r.json {
		w = r.log
	}
	_, _ = fmt.Fprintf(w, "arena | %s\n", s)
}

// line passes on what a program printed.
func (r *report) line(from, s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	r.lines = append(r.lines, logLine{r.n, from, s})
	if len(r.lines) > keepLines {
		r.lines = r.lines[1:]
	}
	w := r.out
	if r.json {
		w = r.log
	}
	_, _ = fmt.Fprintf(w, "%-5s | %s\n", from, s)
}

// tail is the last lines a program printed since line number after.
func (r *report) tail(from string, after int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, l := range r.lines {
		if l.From == from && l.N > after {
			out = append(out, l.Text)
		}
	}
	return out[max(0, len(out)-keepTail):]
}

func (r *report) lastLine() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// state is what the page asks for: the lines after one, and all else.
type state struct {
	Server  string       `json:"server"`
	Trouble string       `json:"trouble,omitempty"`
	Waiting int          `json:"waiting"`
	Next    int          `json:"next"` // the number of the next player's address
	Page    bool         `json:"page"`
	Matches []shownMatch `json:"matches"`
	Lines   []logLine    `json:"lines"`
	Last    int          `json:"last"`
}

func (r *report) state(after int) state {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := state{Server: r.server, Trouble: r.trouble, Matches: []shownMatch{}, Lines: []logLine{}, Last: r.n}
	for _, m := range slices.Backward(r.matches) {
		c := *m
		c.Players, c.Here = slices.Clone(m.Players), slices.Clone(m.Here)
		s.Matches = append(s.Matches, c)
	}
	for _, l := range r.lines {
		if l.N > after || after > r.n { // a page of the run before starts again
			s.Lines = append(s.Lines, l)
		}
	}
	return s
}

// short is the end of an ID, enough to tell two apart by eye.
func short(id string) string {
	const n = 6
	prefix, rest, ok := strings.Cut(id, "_")
	if !ok || len(rest) <= n {
		return id
	}
	return prefix + "_…" + rest[len(rest)-n:]
}

func shorts(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = short(id)
	}
	return strings.Join(out, ", ")
}

// text is an event for a person.
func text(e Event) string {
	switch e.Event {
	case evPage:
		return "open " + e.URL
	case evBuilt:
		return fmt.Sprintf("built in %.1f s", float64(e.DurationMs)/float64(time.Second/time.Millisecond))
	case evRunning:
		return "running: " + e.Message
	case evStopped:
		return "the server stopped: " + e.Message
	case evError:
		return strings.Join(append([]string{"error: " + e.Message}, e.Log...), "\n")
	case platform.Formed:
		switch e.How {
		case "late_join":
			return fmt.Sprintf("match %s: %s joins late", short(e.MatchID), shorts(e.Players))
		case "rejoin":
			return fmt.Sprintf("match %s: %s comes back", short(e.MatchID), shorts(e.Players))
		}
		return fmt.Sprintf("match %s formed: %s", short(e.MatchID), shorts(e.Players))
	case platform.Joined:
		return fmt.Sprintf("match %s: %s joined", short(e.MatchID), shorts(e.Players))
	case platform.Turned:
		return fmt.Sprintf("match %s: the seat of %s is not good: %s", short(e.MatchID), shorts(e.Players), e.Reason)
	case platform.Left:
		return fmt.Sprintf("match %s: %s left (%s)", short(e.MatchID), shorts(e.Players), e.Reason)
	case platform.Ended:
		how := "ended"
		if !*e.OK {
			how = "did not end by itself"
		}
		s := fmt.Sprintf("match %s %s after %d s: %s", short(e.MatchID), how, *e.DurationS, e.Reason)
		if len(e.Results) > 0 {
			b, _ := json.Marshal(e.Results) // it came as JSON
			s += " " + string(b)
		}
		return s
	}
	return e.Event
}
