package slottest

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/framework/netcode"
	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/framework/slotcert"
	"github.com/runonflux/arena-oss/framework/transport"
)

// table is what a coins match keeps: each field may be shared by all matches, as a careless game does.
type table struct {
	players *map[string]*seat
	coin    *float64
	winner  *string
	last    **slot.Match // the match the end is given to
}

type seat struct {
	coins int
	c     *transport.Conn
}

// coins is a small examples/coins on the per-match form: say where the coin is and it is yours; two win.
type coins struct {
	mu     *sync.Mutex
	m      *slot.Match
	t      table
	silent bool // never ends
}

func newTable() table {
	players, coin, winner, last := map[string]*seat{}, rand.Float64(), "", (*slot.Match)(nil) //nolint:gosec // a game's dice
	return table{&players, &coin, &winner, &last}
}

type message struct {
	Type, MatchID, PlayerID, Seat, Winner string
	Coin                                  float64
	Players                               map[string]int
}

func (g *coins) Ended(string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, p := range *g.t.players {
		if (*g.t.players)[id].c != nil {
			say(p.c, message{Type: "ended", Winner: *g.t.winner})
			p.c.Close()
		}
	}
	g.m.SetResults(map[string]any{"winner": *g.t.winner})
}

func (g *coins) tick() {
	g.mu.Lock()
	defer g.mu.Unlock()
	state := message{Type: "state", Winner: *g.t.winner, Coin: *g.t.coin, Players: map[string]int{}}
	for id, p := range *g.t.players {
		state.Players[id] = p.coins
	}
	b, _ := json.Marshal(state)
	for _, p := range *g.t.players {
		_ = p.c.SendLatest(b)
	}
}

func (g *coins) take(id string, at float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if at != *g.t.coin || g.silent {
		return
	}
	*g.t.coin = rand.Float64() //nolint:gosec // a game's dice
	p := (*g.t.players)[id]
	if p.coins++; p.coins == 2 {
		*g.t.winner = id
		(*g.t.last).End("won", nil)
	}
}

func (g *coins) play(ctx context.Context, id string, c *transport.Conn) {
	g.mu.Lock()
	(*g.t.players)[id] = &seat{c: c}
	g.mu.Unlock()
	say(c, message{Type: "joined"})
	for {
		b, err := c.Receive(ctx)
		if err != nil {
			g.m.Leave(id, "")
			return
		}
		var m message
		_ = json.Unmarshal(b.Data, &m)
		g.take(id, m.Coin)
	}
}

func say(c *transport.Conn, m message) {
	b, _ := json.Marshal(m)
	_ = c.Send(b)
}

// serve runs coins; share edits each new match's table, given the first's.
func serve(share func(mine, first *table), silent bool) func(context.Context, slot.Environment) error {
	return func(ctx context.Context, env slot.Environment) error {
		var mu sync.Mutex // one lock for all, so the shared fields are only wrong, not raced for
		var first *table
		s := slot.NewPerMatch(slot.Options{AgentURL: env.AgentURL, RetryEvery: 10 * time.Millisecond}, func(m *slot.Match) slot.MatchHandler {
			mu.Lock()
			defer mu.Unlock()
			t := newTable()
			if first == nil {
				first = &t
			}
			share(&t, first)
			*t.last = m
			g := &coins{mu: &mu, m: m, t: t, silent: silent}
			ticking, stop := context.WithCancel(context.Background())
			context.AfterFunc(ctx, stop)
			go func() { <-m.Done(); stop() }()
			ticks := netcode.Ticker{StepMs: 10}
			go m.Do(func() { ticks.Run(ticking, func(int) { g.tick() }) })
			return g
		})
		certs := slotcert.New(slotcert.Options{Dir: filepath.Join(env.Volume, ".arena", "tls"), Poll: 10 * time.Millisecond})
		go certs.Watch(ctx)
		l, err := transport.ListenAll(transport.Options{Certs: certs}, env.Ports()...)
		if err != nil {
			return err
		}
		defer l.Close()
		go func() {
			for {
				c, err := l.Accept(context.Background())
				if err != nil {
					return
				}
				go session(s, c)
			}
		}()
		return s.Run(ctx)
	}
}

func session(s *slot.Slot, c *transport.Conn) {
	defer c.Close()
	ctx := context.Background()
	b, err := c.Receive(ctx)
	if err != nil {
		return
	}
	var j message
	_ = json.Unmarshal(b.Data, &j)
	m, err := s.Join(ctx, j.MatchID, j.PlayerID, j.Seat)
	if err != nil {
		_ = c.Send([]byte(`{"type":"refused","reason":"` + slot.Reason(err) + `"}`))
		return
	}
	c.Admit()
	m.Do(func() { m.Handler().(*coins).play(ctx, j.PlayerID, c) })
}

func chase(p *Player, b []byte) {
	var m message
	if json.Unmarshal(b, &m) == nil && m.Type == "state" {
		say(p.conn, message{Type: "take", Coin: m.Coin})
	}
}

func coinIn(b []byte) []string {
	var m message
	if json.Unmarshal(b, &m) != nil || m.Coin == 0 {
		return nil
	}
	return []string{fmt.Sprint("the coin at ", m.Coin)}
}

// TestIsolated (arena plan P2.11 T08): coins with a table for each match passes, and any one field shared is caught.
func TestIsolated(t *testing.T) {
	t.Parallel()
	t.Run("apart", func(t *testing.T) {
		t.Parallel()
		Isolated(t, Game{Run: serve(func(_, _ *table) {}, false), Play: chase, Own: coinIn})
	})
	t.Run("apart-on-two-ports-each", func(t *testing.T) {
		t.Parallel()
		Isolated(t, Game{Run: serve(func(_, _ *table) {}, false), Play: chase, Own: coinIn, Matches: 2, Ports: []string{"game", "query"}})
	})
	for name, c := range map[string]struct {
		share func(mine, first *table)
		says  string
	}{
		"players": {func(mine, first *table) { mine.players = first.players }, "got a message that names arena-player-"},
		"coin":    {func(mine, first *table) { mine.coin = first.coin }, "which is of match"},
		"winner":  {func(mine, first *table) { mine.winner = first.winner }, "names arena-player-"},
		"match":   {func(mine, first *table) { mine.last = first.last }, "before it was played"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			found := isolated(t.Context(), t.TempDir(), Game{Run: serve(c.share, false), Play: chase, Own: coinIn})
			if !strings.Contains(strings.Join(found, "\n"), c.says) {
				t.Errorf("found %q", found)
			}
		})
	}
	t.Run("never-ends", func(t *testing.T) {
		t.Parallel()
		found := isolated(t.Context(), t.TempDir(), Game{Run: serve(func(_, _ *table) {}, true), Play: chase, Timeout: 5 * time.Second})
		if len(found) != 1 || !strings.Contains(found[0], "arena-match-a did not end") {
			t.Errorf("found %q", found)
		}
	})
	t.Run("server-fails", func(t *testing.T) {
		t.Parallel()
		found := isolated(t.Context(), t.TempDir(), Game{Run: func(context.Context, slot.Environment) error { return fmt.Errorf("no map") }, Play: chase})
		if len(found) != 1 || !strings.Contains(found[0], "no map") {
			t.Errorf("found %q", found)
		}
	})
}
