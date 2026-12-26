// Command bot plays one match of planes as a guest and says who won: a person for a match you play alone, or a test that
// needs no browser. `arena dev . --bots 2 --bot-cmd "go run ./bot"` keeps two playing (docs/ai-agents.md). It is a client as
// a page is, and nothing of the server: the AI planes are the server's own (sky.go).
//
// It works anywhere the game does: ARENA_API is the API's address, ARENA_CLIENT_KEY a client key of the game and
// ARENA_QUEUE the queue, "default" when it is not set. arena dev sets them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"time"

	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

// As the server has them (sky.go).
const (
	speed = 25.0
	size  = 100.0
	reach = 45.0 // how far a shot goes
)

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	winner, err := battle(ctx)
	if err != nil {
		log.Fatal(err) //nolint:gocritic // stop only frees the signal
	}
	fmt.Println("the winner is", winner)
}

// battle plays one match, and answers who won.
func battle(ctx context.Context) (string, error) {
	queue := os.Getenv("ARENA_QUEUE")
	if queue == "" {
		queue = "default"
	}
	// A new guest each time: a device is always the same player, and a player has one ticket.
	c := api.New(api.Options{URL: os.Getenv("ARENA_API"), ClientKey: os.Getenv("ARENA_CLIENT_KEY"),
		DeviceID: fmt.Sprint("bot-", os.Getenv("ARENA_BOT"), "-", time.Now().UnixNano())})
	me, err := c.SignIn(ctx)
	if err != nil {
		return "", err
	}
	ticket, err := find(ctx, c, queue)
	if err != nil {
		return "", err
	}
	conn, joined, err := play.Join(ctx, ticket.Assignment, me.PlayerID, play.Options{})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var mine struct{ Plane int }
	if err := json.Unmarshal(joined, &mine); err != nil {
		return "", err
	}
	return fly(ctx, conn, mine.Plane)
}

type message struct {
	Type, Phase, Winner string
	N                   int
	X, Y                float64
	Planes              []struct {
		N    int
		X, Y float64
	}
}

// fly answers each state with where the bot has its plane by then: toward the nearest other, shooting.
func fly(ctx context.Context, conn *transport.Conn, plane int) (string, error) {
	say := func(m map[string]any) {
		b, _ := json.Marshal(m)
		_ = conn.Send(b) // a refused one shows in Receive
	}
	var x, y float64
	var placed int
	last := time.Now()
	for {
		got, err := conn.Receive(ctx)
		if err != nil {
			return "", err
		}
		var m message
		if err := json.Unmarshal(got.Data, &m); err != nil {
			return "", err
		}
		can := speed * time.Since(last).Seconds()
		last = time.Now()
		switch {
		case m.Type == "ended":
			return m.Winner, nil
		case m.Type == "placed":
			x, y, placed = m.X, m.Y, m.N
		case m.Phase == "lobby":
			say(map[string]any{"type": "ready"})
		case m.Phase == "vote":
			say(map[string]any{"type": "vote", "choice": "stop"})
		case m.Phase == "fly":
			near, a := math.Inf(1), 0.0
			for _, p := range m.Planes {
				if far := math.Hypot(p.X-x, p.Y-y); p.N != plane && far < near {
					near, a = far, math.Atan2(p.Y-y, p.X-x)
				}
			}
			if near > reach/3 { // no closer
				x, y = min(max(x+math.Cos(a)*can, 0), size), min(max(y+math.Sin(a)*can, 0), size)
			}
			say(map[string]any{"type": "fly", "n": placed, "x": x, "y": y, "a": a})
			if near < reach {
				say(map[string]any{"type": "shoot"}) // the server takes four a second
			}
		}
	}
}

// find waits for a match, however long: a ticket that ran out is followed by another.
func find(ctx context.Context, c *api.Client, queue string) (*api.Ticket, error) {
	for {
		t, err := c.CreateTicket(ctx, queue)
		if err != nil {
			return nil, err
		}
		t, err = c.Wait(ctx, t.TicketID, nil)
		if no := (*api.Error)(nil); errors.As(err, &no) && no.Code == "expired" {
			continue
		}
		return t, err
	}
}
