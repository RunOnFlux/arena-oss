package code

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// Code ahead of time (arena plan P2.8 quick start D4): while a release is under way the slot config names the version the
// slot will be given, and the agent downloads it beside the one that runs, slowly enough for the matches. The change is
// then a copy and a restart. It is a help only: what fails here is fetched, and its failure reported, when the version is
// wanted.

// ahead is the version to have in the cache. Manager.mu guards it, but for wake.
type ahead struct {
	want *natsapi.CodeAhead
	stop context.CancelFunc // ends the download under way; nil when there is none
	wake chan struct{}
}

// Ahead takes the slot config's version to fetch ahead; nil for none.
func (m *Manager) Ahead(a *natsapi.CodeAhead) {
	m.mu.Lock()
	if m.ahead.stop != nil && m.ahead.want.GetCode().GetSha256() != a.GetCode().GetSha256() {
		m.ahead.stop()
	}
	m.ahead.want = a
	m.mu.Unlock()
	select {
	case m.ahead.wake <- struct{}{}:
	default:
	}
}

// stopAhead ends a download ahead of time for one the slot waits for.
func (m *Manager) stopAhead() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ahead.stop != nil {
		m.ahead.stop()
	}
}

// nextAhead is the version to fetch now, with a context that ends when it is no longer to be: none while the version
// the slot is to run does not run yet, which goes first, nor while what a game left is cleaned up. A server that no game
// has and that is clean fetches: so it is ready for the game that is given it.
func (m *Manager) nextAhead(ctx context.Context) (context.Context, *natsapi.CodeAhead) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sha := m.ahead.want.GetCode().GetSha256()
	if sha == "" || m.want == nil || sha == m.want.GetSha256() || m.running != m.want.GetSha256() {
		return nil, nil
	}
	if st := m.state.GetState(); st != natsapi.CodeState_STATE_RUNNING && st != natsapi.CodeState_STATE_EMPTY {
		return nil, nil
	}
	ctx, m.ahead.stop = context.WithCancel(ctx)
	return ctx, m.ahead.want
}

// runAhead keeps the version ahead in the cache, until ctx ends.
func (m *Manager) runAhead(ctx context.Context) {
	const look = 2 * time.Second // while nothing is to be fetched
	var given string             // a version that cannot be had: not tried again
	for {
		wait := look
		if actx, a := m.nextAhead(ctx); a != nil {
			sha := a.GetCode().GetSha256()
			if _, have := m.have(sha); !have && sha != given {
				err := m.fetchAhead(actx, a)
				var fe *failure
				switch {
				case err == nil:
					m.cfg.Log.Info("code: fetched ahead of its release", "sha256", sha)
					m.cfg.Changed() // the cache is announced
				case errors.As(err, &fe) && (fe.final || fe.reason == reasonCacheFull):
					given = sha
					m.cfg.Log.Warn("code: not fetched ahead", "sha256", sha, "err", err)
				default:
					wait = max(a.GetCode().GetRetry().AsDuration(), look)
				}
			}
			m.mu.Lock()
			m.ahead.stop()
			m.ahead.stop = nil
			m.mu.Unlock()
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-m.ahead.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

func (m *Manager) fetchAhead(ctx context.Context, a *natsapi.CodeAhead) error {
	m.cfg.Cache.fetching.Lock()
	defer m.cfg.Cache.fetching.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := m.fill(ctx, a.GetCode(), int64(a.GetBytesPerSecond()), func(natsapi.CodeState_State, string, string) {}) //nolint:gosec // a rate
	return err
}

// paced reads r at most rate bytes a second (0: as fast as it comes).
func paced(ctx context.Context, r io.Reader, rate int64) io.Reader {
	if rate <= 0 {
		return r
	}
	return &pacedReader{ctx: ctx, r: r, rate: rate, from: time.Now()}
}

type pacedReader struct {
	ctx  context.Context //nolint:containedctx // the read's own
	r    io.Reader
	rate int64
	from time.Time
	n    int64
}

func (p *pacedReader) Read(b []byte) (int, error) {
	const reads = 10 // of a second's bytes a read, so the rate is even
	n, err := p.r.Read(b[:min(int64(len(b)), max(p.rate/reads, 1))])
	p.n += int64(n)
	due := p.from.Add(time.Duration(float64(p.n) / float64(p.rate) * float64(time.Second)))
	if d := time.Until(due); d > 0 && err == nil {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-p.ctx.Done():
			return n, p.ctx.Err()
		}
	}
	return n, err
}
