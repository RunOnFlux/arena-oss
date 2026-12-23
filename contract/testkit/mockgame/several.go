package mockgame

import (
	"context"
	"sync"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// runSeveral is runIntegrated's loop for a game that holds several matches at once: each is played on its own, and the
// next is asked for while there is room.
func (g *Game) runSeveral(ctx context.Context) (int, error) {
	places := g.cfg.Matches
	if g.cfg.Misbehave.TakeOne {
		places = 1
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var playing sync.WaitGroup
	defer playing.Wait()
	free := make(chan struct{}, places)
	exit := make(chan struct{})
	leave := sync.OnceFunc(func() { close(exit) })
	for {
		select {
		case free <- struct{}{}:
		case <-exit:
			return 0, nil
		case <-ctx.Done():
			return 1, context.Cause(ctx)
		}
		m, err := g.next(ctx, exit)
		if err != nil {
			return 1, err
		}
		if m == nil { // told to exit
			return 0, nil
		}
		playing.Go(func() {
			next, err := g.match(ctx, *m)
			if err != nil {
				cancel(err)
			}
			if next != agentapi.Reset || g.cfg.Misbehave.NoReset || g.shouldExit() {
				leave()
			}
			<-free
		})
	}
}

// next waits for a match; nil once the game is to exit.
func (g *Game) next(ctx context.Context, exit <-chan struct{}) (*agentapi.MatchContext, error) {
	for {
		select {
		case <-exit:
			return nil, nil
		case <-g.restartNow:
			return nil, nil
		default:
		}
		if g.shouldExit() {
			return nil, nil
		}
		if g.isDraining() {
			if err := sleepCtx(ctx, g.cfg.Poll); err != nil {
				return nil, err
			}
			continue
		}
		wait := g.cfg.AllocationWait
		resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
		if err != nil {
			return nil, err
		}
		if resp.JSON200 != nil && !g.isDraining() {
			return resp.JSON200, nil
		}
	}
}

// endedID is the match whose end is reported as matchID ends: its own, unless the game mixes them up. With EndTogether
// the others end now too.
func (g *Game) endedID(matchID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := matchID
	for other, r := range g.rooms {
		if other == matchID || r.done == nil {
			continue
		}
		if g.cfg.Misbehave.MixMatches {
			id = other
		}
		if g.cfg.Misbehave.EndTogether {
			select {
			case <-r.stop:
			default:
				close(r.stop)
			}
		}
	}
	return id
}
