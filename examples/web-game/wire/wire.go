// Package wire is the web game's own protocol between players and the game: JSON messages, one per WebSocket text
// message, or one per line on the WebTransport stream the player opens. It is the example's, not the Arena
// Contract's: a game speaks whatever protocol it likes to its players, and only tells the agent who joined, who left
// and when the match ended (examples/web-game/README.md).
package wire

import (
	"encoding/json"
	"errors"
)

// The message types, in the order a match uses them.
const (
	// Join is the player's first message: the match, the player and its seat (the join token of its assignment).
	Join = "join"
	// Joined admits the player and describes the field (game → player).
	Joined = "joined"
	// Refused turns the player away with a Reason, then the game hangs up (game → player).
	Refused = "refused"
	// Input is the direction the player holds, DX and DY each from -1 to 1 (player → game, sent when it changes).
	Input = "input"
	// State is every dot of the match after a tick (game → every player, TickHz times a second).
	State = "state"
	// Ping carries the player's clock in T; the game answers Pong with the same T, so the player measures its round
	// trip. Any message keeps a player in the match; one silent for 10 s has left.
	Ping = "ping"
	Pong = "pong"
	// Ended tells a player the match is over, with a Reason; the game then hangs up (game → player).
	Ended = "ended"
	// Seat tells the players that a seat was given in their running match (Arena Contract 1.2): to PlayerID, a late
	// joiner, or with Rejoin to a player coming back to the seat they held (game → every player).
	Seat = "seat"
	// Kicked tells a player they were removed from the match, with a Reason when whoever did it gave one; the game then hangs
	// up, and refuses them (Arena Contract 1.6; game → player).
	Kicked = "kicked"
)

// Reasons the game refuses a player with, besides the agent's own (bad_signature, expired, ...).
const (
	// NoMatch: the game is not running that match (yet): the player may try again shortly.
	NoMatch = "no_match"
	// NotJoined: the first message was not a join.
	NotJoined = "not_joined"
	// AgentUnavailable: the agent did not answer the seat check: the player may try again.
	AgentUnavailable = "agent_unavailable"
)

// MaxSize is the largest message either side sends or reads.
const MaxSize = 4096

// Message is one message. Type says which fields are set.
type Message struct {
	Type string `json:"type"`
	// join, joined, ended
	MatchID  string `json:"matchId,omitempty"`
	PlayerID string `json:"playerId,omitempty"` // join; joined: the player admitted; seat: the player given it
	Seat     string `json:"seat,omitempty"`     // join
	// refused, ended, kicked
	Reason string `json:"reason,omitempty"`
	// seat: the player is coming back to their own seat
	Rejoin bool `json:"rejoin,omitempty"`
	// joined: the field's size, and how many states a second follow
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	TickHz int `json:"tickHz,omitempty"`
	// input
	DX float64 `json:"dx,omitempty"`
	DY float64 `json:"dy,omitempty"`
	// ping, pong: the player's clock, as it likes (the page sends performance.now())
	T float64 `json:"t,omitempty"`
	// state
	Tick int64 `json:"tick,omitempty"`
	Dots []Dot `json:"dots,omitempty"`
}

// Dot is one player's position in the field, from (0, 0) at the top left to (Width, Height).
type Dot struct {
	ID string  `json:"id"`
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
}

// Encode returns m as JSON.
func Encode(m Message) []byte {
	b, _ := json.Marshal(m) // strings, numbers and Dots always marshal
	return b
}

// Decode reads one message.
func Decode(b []byte) (Message, error) {
	var m Message
	if len(b) > MaxSize {
		return m, errors.New("wire: message too long")
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	if m.Type == "" {
		return m, errors.New("wire: no type")
	}
	return m, nil
}
