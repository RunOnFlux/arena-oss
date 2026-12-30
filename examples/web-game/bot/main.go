// Command bot is a player without a browser: it signs in as a guest, finds a match, moves about for a while and leaves.
// Someone to play with while you are alone, or a test that a whole match works:
//
//	arena dev . --page web --bots 1 --bot-cmd "go run ./bot"
//	arena dev . --bots 2 --bot-cmd "go run ./bot -for 5s" --exit-after 1
//
// It works anywhere the game does: ARENA_API is the API's address, ARENA_CLIENT_KEY a client key of the game and
// ARENA_QUEUE the queue, "default" when it is not set. arena dev sets them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"time"

	"github.com/runonflux/arena-oss/examples/web-game/wire"
	"github.com/runonflux/arena-oss/framework/transport"
	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

const (
	turnEvery = 700 * time.Millisecond // between two directions; each message also keeps the bot in the match
	goodbye   = time.Second            // Close returns at once: a program that ends before it has gone out is missed after 10 s only
)

func main() {
	log.SetFlags(0)
	long := flag.Duration("for", time.Minute, "how long it plays before it leaves")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *long); err != nil {
		log.Fatal(err) //nolint:gocritic // stop only frees the signal
	}
}

func run(ctx context.Context, long time.Duration) error {
	queue := os.Getenv("ARENA_QUEUE")
	if queue == "" {
		queue = "default"
	}
	// A new guest each time: a device is always the same player, and a player has one ticket.
	c := api.New(api.Options{URL: os.Getenv("ARENA_API"), ClientKey: os.Getenv("ARENA_CLIENT_KEY"),
		DeviceID: fmt.Sprint("bot-", os.Getenv("ARENA_BOT"), "-", time.Now().UnixNano())})
	me, err := c.SignIn(ctx)
	if err != nil {
		return err
	}
	ticket, err := find(ctx, c, queue)
	if err != nil {
		return err
	}
	conn, _, err := play.Join(ctx, ticket.Assignment, me.PlayerID, play.Options{Limits: transport.Limits{MaxMessage: wire.MaxSize}})
	if err != nil {
		return err
	}
	defer func() { conn.Close(); time.Sleep(goodbye) }()
	go wander(conn)

	left := time.After(long)
	most := 0
	for {
		select {
		case <-left:
			fmt.Printf("played %s, with at most %d in the field\n", long, most)
			return nil
		default:
		}
		got, err := conn.Receive(ctx)
		if err != nil {
			return err
		}
		m, err := wire.Decode(got.Data)
		if err != nil {
			return err
		}
		switch m.Type {
		case wire.State: // twenty times a second, so the bot leaves on time
			most = max(most, len(m.Dots))
		case wire.Ended, wire.Kicked:
			fmt.Printf("the match is over for it (%s), with at most %d in the field\n", m.Reason, most)
			return nil
		}
	}
}

// wander holds another direction every now and then, until the connection is gone.
func wander(conn *transport.Conn) {
	turn := time.NewTicker(turnEvery)
	defer turn.Stop()
	for {
		in := wire.Message{Type: wire.Input, DX: float64(rand.IntN(3) - 1), DY: float64(rand.IntN(3) - 1)} //nolint:gosec // a bot's whim
		if conn.Send(wire.Encode(in)) != nil {
			return
		}
		select {
		case <-turn.C:
		case <-conn.Done():
			return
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
