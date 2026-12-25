// Command bot plays one race of coins as a guest and says who won: a player for a match you play alone, or a test that
// needs no browser. `arena dev . --bots 1 --bot-cmd "go run ./bot"` keeps one playing (docs/ai-agents.md).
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
	"os"
	"os/signal"
	"time"

	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	winner, err := race(ctx)
	if err != nil {
		log.Fatal(err) //nolint:gocritic // stop only frees the signal
	}
	fmt.Println("the winner is", winner)
}

// race plays one match, and answers who won.
func race(ctx context.Context) (string, error) {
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
	conn, _, err := play.Join(ctx, ticket.Assignment, me.PlayerID, play.Options{})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	for {
		got, err := conn.Receive(ctx)
		if err != nil {
			return "", err
		}
		var m struct {
			Type, Winner string
			Coin         struct{ X, Y float64 }
		}
		if err := json.Unmarshal(got.Data, &m); err != nil {
			return "", err
		}
		switch m.Type {
		case "state": // run to the coin
			move, _ := json.Marshal(map[string]any{"type": "move", "x": m.Coin.X, "y": m.Coin.Y})
			_ = conn.Send(move) // a refused one shows in Receive
		case "ended":
			return m.Winner, nil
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
