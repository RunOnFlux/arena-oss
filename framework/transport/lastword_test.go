package transport

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestTransportLastMessage ends matches as a game does, with a last Send and then Close, while the players keep sending
// and the game no longer reads: every player gets the last message, on every transport (arena plan P2.10 T33).
// LAST_MESSAGE_ROUNDS plays more of them.
func TestTransportLastMessage(t *testing.T) {
	t.Parallel()
	rounds := 20
	if n, err := strconv.Atoi(os.Getenv("LAST_MESSAGE_ROUNDS")); err == nil {
		rounds = n
	}
	const players = 4
	cs, pin := certs(t)
	for _, typ := range []Type{WebTransport, WebSocket, TCPTLS} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			l := listen(t, Options{Certs: cs})
			lost, why := 0, map[string]int{}
			for range rounds {
				var clients, servers []*Conn
				for range players {
					c, s := pair(t, l, target(l, typ, pin), Limits{})
					s.Admit()
					clients, servers = append(clients, c), append(servers, s)
				}
				stop := make(chan struct{})
				var sending sync.WaitGroup
				for _, c := range clients {
					sending.Go(func() {
						for {
							select {
							case <-stop:
								return
							default:
							}
							if c.SendLatest(make([]byte, 512)) != nil {
								return
							}
							time.Sleep(50 * time.Microsecond)
						}
					})
				}
				for i := range 20 {
					for _, s := range servers {
						_ = s.SendLatest(fmt.Appendf(nil, "state %d %01000d", i, 0))
					}
					time.Sleep(200 * time.Microsecond)
				}
				for _, s := range servers {
					_ = s.Send([]byte("ended"))
					s.Close()
				}
				for _, c := range clients {
					if err := lastIs(c, "ended"); err != nil {
						lost++
						why[err.Error()]++
					}
				}
				close(stop)
				sending.Wait()
				for _, c := range clients {
					c.Close()
				}
			}
			if lost > 0 {
				t.Errorf("%d of %d last messages lost: %v", lost, rounds*players, why)
			}
		})
	}
}

// lastIs reads c until it ends or brings want.
func lastIs(c *Conn, want string) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		m, err := c.Receive(ctx)
		if err != nil {
			return err
		}
		if string(m.Data) == want {
			return nil
		}
	}
}
