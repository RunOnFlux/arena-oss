// Package webhooks reads the requests FluxArena sends to your own backend: it checks that a request comes from FluxArena,
// and reads the event in it. The guide is docs/webhooks.md. The request for a server on your own hosts
// (docs/own-servers.md) is signed the same way: Verify checks that one too.
//
//	http.HandleFunc("POST /fluxarena", func(w http.ResponseWriter, r *http.Request) {
//		event, err := webhooks.Read(r, os.Getenv("WEBHOOK_SECRET"))
//		if err != nil {
//			http.Error(w, err.Error(), http.StatusBadRequest)
//			return
//		}
//		if event.Type == webhooks.MatchEnded {
//			var match webhooks.Match
//			...
//		}
//	})
package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SignatureHeader carries a request's signature.
const SignatureHeader = "X-Arena-Signature"

// MaxAge is how old a request may be, or how far ahead of your clock: an older one may be a copy somebody sends again.
const MaxAge = 5 * time.Minute

// MaxBody is the most bytes Read reads. FluxArena's events are smaller.
const MaxBody = 1 << 20

// Why a request is refused. None of the errors holds your secret.
var (
	// ErrSignature: no signature was made with one of your secrets. The request is not FluxArena's, the secret is another
	// webhook's, or something on the way changed the body.
	ErrSignature = errors.New("webhooks: the signature is not made with this secret")
	// ErrAge: the signature is right and too old, or from the future. See that your server's clock is right.
	ErrAge = errors.New("webhooks: the request is too old, or your clock is wrong")
	// ErrBody: the body could not be read, or is no event.
	ErrBody = errors.New("webhooks: the body is no event")
)

// The events there are. New ones come: leave out a type you do not know.
const (
	MatchStarted = "match.started"
	MatchEnded   = "match.ended"
	MatchLost    = "match.lost"
	MatchResult  = "match.result"
)

// Event is what FluxArena tells you, whatever it is about.
type Event struct {
	// ID is the same each time the event is sent. An event may come twice: leave out one whose ID you have.
	ID string `json:"id"`
	// Type is what happened, such as match.ended, and Version the version of Data.
	Type    string `json:"type"`
	Version int    `json:"version"`
	// OccurredAt is when it happened. Events may come in another order; this one orders them.
	OccurredAt time.Time `json:"occurredAt"`
	ProjectID  string    `json:"projectId"`
	// Env is the environment, such as production; empty for an event of the whole game.
	Env string `json:"env"`
	// Test is true for a sample that Send test event sent.
	Test bool `json:"test"`
	// Data is the event's own part: Into reads it.
	Data json.RawMessage `json:"data"`
}

// Into reads the event's data into a Match, a Result, or a struct of your own.
func (e *Event) Into(v any) error {
	if err := json.Unmarshal(e.Data, v); err != nil {
		return fmt.Errorf("webhooks: %s: %w", e.Type, err)
	}
	return nil
}

// Player is a player of a match.
type Player struct {
	PlayerID string `json:"playerId"`
	PartyID  string `json:"partyId"`
	// Team is nil in a match without teams.
	Team *int `json:"team"`
}

// Match is the data of match.started, match.ended and match.lost.
type Match struct {
	MatchID    string    `json:"matchId"`
	Region     string    `json:"region"`
	Source     string    `json:"source"` // matchmaker, lobby, api or test
	Mode       string    `json:"mode"`
	Map        string    `json:"map"`
	MaxPlayers int       `json:"maxPlayers"`
	Players    []Player  `json:"players"`
	StartedAt  time.Time `json:"startedAt"`
	// These are zero while the match runs. Reason is why it ended, and Cause why it was lost.
	EndedAt         time.Time `json:"endedAt"`
	DurationSeconds int       `json:"durationSeconds"`
	Reason          string    `json:"reason"`
	Cause           string    `json:"cause"`
}

// Result is the data of match.result.
type Result struct {
	MatchID    string    `json:"matchId"`
	ReceivedAt time.Time `json:"receivedAt"`
	// Result is what your game sent.
	Result json.RawMessage `json:"result"`
}

// Read reads a request's body, checks it against your secrets and answers its event. With two secrets a request signed with
// either passes, as while you change one for the other.
func Read(r *http.Request, secrets ...string) (*Event, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil || len(body) > MaxBody {
		return nil, ErrBody
	}
	if err := Verify(r.Header.Get(SignatureHeader), body, secrets...); err != nil {
		return nil, err
	}
	return Parse(body)
}

// Parse reads an event's body, which Verify has checked.
func Parse(body []byte) (*Event, error) {
	e := &Event{}
	if err := json.Unmarshal(body, e); err != nil || e.ID == "" || e.Type == "" {
		return nil, ErrBody
	}
	return e, nil
}

// Verify checks a body, exactly as it came, against its signature header. Nil: FluxArena sent it, lately.
func Verify(header string, body []byte, secrets ...string) error {
	return VerifyAt(time.Now(), header, body, secrets...)
}

// VerifyAt is Verify at a time, for your tests.
func VerifyAt(now time.Time, header string, body []byte, secrets ...string) error {
	var at string
	var signatures [][]byte
	for part := range strings.SplitSeq(header, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "t":
			at = value
		case "v1": // one for each secret in force
			if b, err := hex.DecodeString(value); err == nil {
				signatures = append(signatures, b)
			}
		}
	}
	sent, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return ErrSignature
	}
	ok := false
	for _, secret := range secrets {
		if secret == "" { // a setting that is not there: anybody can sign with nothing
			continue
		}
		h := hmac.New(sha256.New, []byte(secret))
		h.Write([]byte(at + "."))
		h.Write(body)
		want := h.Sum(nil)
		for _, s := range signatures {
			ok = hmac.Equal(s, want) || ok
		}
	}
	if !ok {
		return ErrSignature
	}
	if now.Sub(time.Unix(sent, 0)).Abs() > MaxAge {
		return ErrAge
	}
	return nil
}
