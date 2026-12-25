package dev

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/dev/proc"
)

// bots runs the studio's bot program once a server plays, each copy again and again until ctx ends, so there are players for the next match.
// One that failed is told to failed.
func (r *runner) bots(ctx context.Context, failed func()) *sync.WaitGroup {
	var all sync.WaitGroup
	for i := range r.o.Bots {
		all.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-r.serves:
			}
			name := "bot " + strconv.Itoa(i+1)
			env := append(r.env(), "ARENA_API="+r.url, "ARENA_CLIENT_KEY="+r.api.ClientKey(), "ARENA_QUEUE="+Queue, "ARENA_BOT="+strconv.Itoa(i+1))
			for fails := 0; ; {
				at, began := r.rep.lastLine(), time.Now()
				p, err := proc.Start(proc.Options{Shell: r.o.BotCmd, Dir: r.o.Dir, Env: env, Line: func(s string) { r.rep.line(name, s) }})
				if err == nil {
					select {
					case <-ctx.Done():
						p.Stop(botGrace)
						return
					case <-p.Done():
						err = p.Err()
					}
				}
				if ctx.Err() != nil {
					return
				}
				if err == nil || time.Since(began) >= longest {
					fails = 0
				}
				wait := backoff(fails)
				if err != nil {
					fails++
					r.rep.say(Event{Event: evError, Message: fmt.Sprintf("%s failed (%v): it is started again in %s", name, err, wait), Log: r.rep.tail(name, at)})
					failed()
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		})
	}
	return &all
}
