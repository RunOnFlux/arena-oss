// Package platform stands in for FluxArena's platform on a studio's own computer (`arena dev`, arena plan P2.5-arena-dev):
// it answers the calls a game's client makes to play (docs/player-flow.md), forms matches, and hands them to the game's
// server through the agent's stand-in, contract/testkit/mockagent. It answers with the platform's own fields, states,
// status codes and error codes; arena's tests compare the two (D2).
//
// What it does not play, it refuses with a message that says to use staging (D3): tickets of several players, votes, teams, ratings, server
// keys, and every call of the API that is not a game client's. Of what the platform answers it leaves out a ticket's team
// and vote, a queue's options (its list is always empty) and an assignment's nextCertSha256, connectToken and extra. A
// match's config, as the game reads it, has no policy but late join and rejoin. Players' saves, keys, names, matches, scores,
// lobbies and chat are kept until it ends, under the limits a game starts with; its leaderboards and its live config are those of Config.
package platform

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/agent/jointoken"
)

// The defaults of Config, and the platform's own values where it has one.
const (
	DefaultPlayers     = 2
	DefaultTicketTTL   = 5 * time.Minute
	DefaultMaxMatch    = 30 * time.Minute
	DefaultConfirmWait = 40 * time.Second

	accessTTL    = 15 * time.Minute
	refreshTTL   = 30 * 24 * time.Hour
	keepEnded    = 10 * time.Minute // a ticket that has ended is still read
	rejoinWindow = 2 * time.Minute  // a player who left gets their seat back
	overdueAfter = 10 * time.Second // past a match's longest time, before its server is given up on
	tickEvery    = 50 * time.Millisecond
)

// Env and Region are the names a match here has where the platform names an environment and a region.
const (
	Env    = "dev"
	Region = "local"
)

// Config is how matches form. Zero values take the defaults.
type Config struct {
	// Key signs players' sessions and makes the client key and the game's ID, so a page left open works on when the
	// same key comes again; 32 random bytes by default.
	Key []byte
	// Players is a full match, which starts at once (2). MinPlayers, when set, is enough once the first of them has
	// waited StartAfter.
	Players, MinPlayers int
	StartAfter          time.Duration
	// LateJoin lets later players into a match that runs, up to MaxPlayers in all; 0 is any number.
	LateJoin   bool
	MaxPlayers int
	// Boards are the game's leaderboards, empty at each start.
	Boards []Board
	// LiveConfig is the file of the game's live config, a JSON object, read again as clients ask; none when empty.
	LiveConfig string
	// Voice and Text are whom a match's voice and text reach until its game says otherwise, as a queue's config says it;
	// off by default.
	Voice, Text comms.Mode
	// TicketTTL is how long a ticket waits before it fails as expired (5 min).
	TicketTTL time.Duration
	// ConfirmWait is how long the server may take to confirm a match (40 s).
	ConfirmWait time.Duration
	// On is told what happens, in order. It must not call the Platform.
	On func(Event)
}

// The kinds of Event.
const (
	Hello  = "hello"   // the server said hello: Level, Matches
	Ready  = "ready"   // the server takes matches
	Formed = "formed"  // a match formed, or took Players late
	Joined = "joined"  // the server let a player in
	Turned = "refused" // the server asked about a seat that is not good: Reason
	Left   = "left"    // the server said a player left
	Ended  = "ended"   // a match is over: Reason, Results, DurationS, and Bad when it did not end by itself
	Logged = "logged"  // the server sent log lines through the agent
)

// Event is one thing that happened.
type Event struct {
	Type      string
	MatchID   string
	Queue     string
	Players   []string
	How       string // "late_join" or "rejoin"
	Reason    string
	Results   map[string]any
	DurationS int
	Bad       bool
	Level     int
	Matches   int
	Lines     []string
}

// Platform is the stand-in. Make one with New and serve its Handler.
type Platform struct {
	c     Config
	mux   *http.ServeMux
	seats *ecdsa.PrivateKey // signs join tokens, as the platform does: for this run only
	jwk   json.RawMessage

	mu       sync.Mutex
	sessions sessions
	tickets  map[string]*ticket
	order    []string // the tickets' IDs, oldest first
	matches  map[string]*match
	saves    saves
	keys     map[string]map[string]keyValue // by player and key
	live     live
	boards   boards
	server   *Server
	voice    voice
	lobbies  lobbies
	chat     chat
	done     <-chan struct{}
}

// New makes a stand-in, which works until ctx ends.
func New(ctx context.Context, c Config) (*Platform, error) {
	if c.Players == 0 {
		c.Players = DefaultPlayers
	}
	if c.TicketTTL == 0 {
		c.TicketTTL = DefaultTicketTTL
	}
	if c.ConfirmWait == 0 {
		c.ConfirmWait = DefaultConfirmWait
	}
	if c.Voice == "" {
		c.Voice = comms.Off
	}
	if c.Text == "" {
		c.Text = comms.Off
	}
	if c.On == nil {
		c.On = func(Event) {}
	}
	if len(c.Key) == 0 {
		c.Key = make([]byte, sha256.Size)
		if _, err := rand.Read(c.Key); err != nil {
			return nil, err
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	public, err := jointoken.PublicJWK(&key.PublicKey, seatKey)
	if err != nil {
		return nil, err
	}
	p := &Platform{c: c, seats: key, sessions: newSessions(c.Key), tickets: map[string]*ticket{}, matches: map[string]*match{}, saves: newSaves(),
		keys:    map[string]map[string]keyValue{},
		lobbies: lobbies{}, chat: newChat(), done: ctx.Done()}
	if p.boards, err = newBoards(c.Boards, time.Now()); err != nil {
		return nil, err
	}
	if p.jwk, err = json.Marshal(public); err != nil {
		return nil, err
	}
	p.routes()
	go func() {
		t := time.NewTicker(tickEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				p.mu.Lock()
				p.voice.close()
				p.mu.Unlock()
				return
			case now := <-t.C:
				p.tick(now)
			}
		}
	}()
	return p, nil
}

// ClientKey is the game's client key here.
func (p *Platform) ClientKey() string { return p.sessions.clientKey }

// Waiting is how many tickets wait for a match.
func (p *Platform) Waiting() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.searching(""))
}

// crockford is the alphabet of the platform's IDs.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// idText is an ID as the platform writes one: 128 bits in 26 characters, after the prefix of its kind.
func idText(prefix string, b [16]byte) string {
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	var out [26]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return prefix + "_" + string(out[:])
}

// newID is a new ID, which sorts by when it was made.
func newID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails: crypto/rand
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixMilli())<<16|uint64(b[6])<<8|uint64(b[7]))
	return idText(prefix, b)
}

// Way is one way players connect: webtransport and ws have a path, udp and tcp-tls none.
type Way struct{ Type, Path string }

func (w Way) String() string { return strings.TrimSuffix(w.Type+":"+w.Path, ":") }

// ParseWay reads webtransport:/path, ws:/path, udp or tcp-tls, as `arena deploy --transport` takes them.
func ParseWay(s string) (Way, error) {
	typ, path, given := strings.Cut(s, ":")
	switch typ {
	case "webtransport", "ws":
		if path == "" && !given {
			path = "/"
		}
		if strings.HasPrefix(path, "/") && !strings.ContainsAny(path, "?# ") {
			return Way{typ, path}, nil
		}
	case "udp", "tcp-tls":
		if !given {
			return Way{Type: typ}, nil
		}
	}
	return Way{}, fmt.Errorf("%q: write webtransport:/path, ws:/path, udp or tcp-tls", s)
}

// overUDP is whether a way runs on the port's UDP side.
func (w Way) overUDP() bool { return w.Type == "udp" || w.Type == "webtransport" }

// Port is one port each match has, by the build's name and protocol (udp, tcp, both or ws).
type Port struct{ Name, Protocol string }

// carries is whether the port can serve the way.
func (p Port) carries(w Way) bool {
	switch p.Protocol {
	case "udp":
		return w.overUDP()
	case "tcp":
		return !w.overUDP()
	case "ws":
		return w.Type == "ws"
	}
	return true
}
