// Package api makes a player's calls to FluxArena's public API from Go (arena plan P2.5 T04; docs/player-flow.md, steps
// 1 to 3): sign in as a guest, stay signed in, queue a ticket and wait for its match. Package play connects to it.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/sdk/go/play"
)

// The defaults of Options.
const (
	DefaultPoll          = time.Second
	DefaultRefreshBefore = time.Minute
	maxAnswer            = 1 << 20
)

// Error is the API's refusal: the HTTP status and its error code.
type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string { return fmt.Sprintf("api: %d %s: %s", e.Status, e.Code, e.Message) }

// Options say which game and which player.
type Options struct {
	// URL is the API's; ClientKey the game's client key (ck_...), which may ship inside the game.
	URL, ClientKey string
	// DeviceID is the guest's only credential: keep it, and keep it secret.
	DeviceID string
	// Poll is the wait between two reads of a ticket (1 s).
	Poll time.Duration
	// RefreshBefore is how long before its end an access token is refreshed (1 min).
	RefreshBefore time.Duration
	HTTP          *http.Client
}

// Tokens are a player's session.
type Tokens struct {
	PlayerID              string    `json:"playerId"`
	AccessToken           string    `json:"accessToken"`
	AccessTokenExpiresAt  time.Time `json:"accessTokenExpiresAt"`
	RefreshToken          string    `json:"refreshToken"`
	RefreshTokenExpiresAt time.Time `json:"refreshTokenExpiresAt"`
	NewPlayer             bool      `json:"newPlayer"`
}

// Client is one player. Its methods are safe for concurrent use.
type Client struct {
	o  Options
	mu sync.Mutex // held over a refresh: a refresh token works once
	t  *Tokens
}

// New makes a player's client; the first call signs in.
func New(o Options) *Client {
	if o.Poll == 0 {
		o.Poll = DefaultPoll
	}
	if o.RefreshBefore == 0 {
		o.RefreshBefore = DefaultRefreshBefore
	}
	if o.HTTP == nil {
		o.HTTP = http.DefaultClient
	}
	o.URL = strings.TrimRight(o.URL, "/")
	return &Client{o: o}
}

// SignIn answers the player's session: the current one, refreshed when it is about to end, or a new one.
func (c *Client) SignIn(ctx context.Context) (Tokens, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.t != nil && time.Until(c.t.AccessTokenExpiresAt) > c.o.RefreshBefore {
		return *c.t, nil
	}
	var r struct {
		Tokens Tokens `json:"tokens"`
	}
	if c.t != nil && time.Now().Before(c.t.RefreshTokenExpiresAt) {
		err := c.call(ctx, http.MethodPost, "/v1/auth/players/refresh", c.o.ClientKey, map[string]string{"refreshToken": c.t.RefreshToken}, &r)
		if err == nil {
			c.t = &r.Tokens
			return r.Tokens, nil
		}
		// Only the API's own refusal ends the session; a lost network or a server error does not.
		if e, ok := err.(*Error); !ok || e.Status >= http.StatusInternalServerError || e.Status == http.StatusTooManyRequests { //nolint:errorlint // call returns it bare
			return Tokens{}, err
		}
	}
	if err := c.call(ctx, http.MethodPost, "/v1/auth/players/anonymous", c.o.ClientKey, map[string]string{"deviceId": c.o.DeviceID}, &r); err != nil {
		return Tokens{}, err
	}
	c.t = &r.Tokens
	return r.Tokens, nil
}

// Player is one player of a ticket; the first is the caller.
type Player struct {
	PlayerID    string             `json:"playerId"`
	Attrs       map[string]any     `json:"attrs,omitempty"`
	LatenciesMS map[string]float64 `json:"latenciesMs,omitempty"`
	Options     map[string]Choice  `json:"options,omitempty"`
}

// Choice is a player's picks for one option of the queue.
type Choice struct {
	Values []string `json:"values"`
}

// The states a ticket ends in, and the one its players vote in.
const (
	StateVoting       = "TICKET_STATE_VOTING"
	StateHostAssigned = "TICKET_STATE_HOST_ASSIGNED"
	StateCancelled    = "TICKET_STATE_CANCELLED"
	StateFailed       = "TICKET_STATE_FAILED"
)

// Ticket is a ticket as the API answers it.
type Ticket struct {
	TicketID   string            `json:"ticketId"`
	State      string            `json:"state"`
	Reason     string            `json:"reason"`
	Joined     string            `json:"joined"`
	Options    map[string]string `json:"options"`
	Team       int               `json:"team"`
	Assignment *play.Assignment  `json:"assignment"`
}

type ticketAnswer struct {
	Ticket Ticket `json:"ticket"`
}

// CreateTicket queues; without players it queues the caller alone.
func (c *Client) CreateTicket(ctx context.Context, queue string, players ...Player) (*Ticket, error) {
	if len(players) == 0 {
		t, err := c.SignIn(ctx)
		if err != nil {
			return nil, err
		}
		players = []Player{{PlayerID: t.PlayerID}}
	}
	return c.ticket(ctx, http.MethodPost, "", map[string]any{"queue": queue, "players": players})
}

// Ticket reads a ticket.
func (c *Client) Ticket(ctx context.Context, id string) (*Ticket, error) {
	return c.ticket(ctx, http.MethodGet, "/"+url.PathEscape(id), nil)
}

// CancelTicket leaves the queue.
func (c *Client) CancelTicket(ctx context.Context, id string) error {
	_, err := c.ticket(ctx, http.MethodDelete, "/"+url.PathEscape(id), nil)
	return err
}

// Vote votes for an option's value while the ticket is VOTING.
func (c *Client) Vote(ctx context.Context, id, option, value string) (*Ticket, error) {
	return c.ticket(ctx, http.MethodPost, "/"+url.PathEscape(id)+"/votes", map[string]string{"option": option, "value": value})
}

// Wait reads the ticket until its match has a server; a ticket that is cancelled or fails is an *Error with its reason.
// onState, when not nil, is told each new state.
func (c *Client) Wait(ctx context.Context, id string, onState func(*Ticket)) (*Ticket, error) {
	for last := ""; ; {
		t, err := c.Ticket(ctx, id)
		if err != nil {
			return nil, err
		}
		if t.State != last && onState != nil {
			onState(t)
		}
		last = t.State
		switch t.State {
		case StateHostAssigned:
			return t, nil
		case StateCancelled, StateFailed:
			return nil, &Error{Code: t.Reason, Message: "ticket " + id + " " + t.State}
		}
		select {
		case <-time.After(c.o.Poll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) ticket(ctx context.Context, method, path string, body any) (*Ticket, error) {
	t, err := c.SignIn(ctx)
	if err != nil {
		return nil, err
	}
	var r ticketAnswer
	if err := c.call(ctx, method, "/v1/matchmaking/tickets"+path, t.AccessToken, body, &r); err != nil {
		return nil, err
	}
	return &r.Ticket, nil
}

func (c *Client) call(ctx context.Context, method, path, token string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.o.URL+path, in)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		e := &Error{Status: resp.StatusCode}
		var m struct{ Code, Message string }
		if json.Unmarshal(b, &m) == nil {
			e.Code, e.Message = m.Code, m.Message
		}
		return e
	}
	if len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}
