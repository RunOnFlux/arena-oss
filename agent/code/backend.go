package code

import (
	"context"
	"net/http"
	"slices"

	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// Handler serves the launcher's API (/launcher/v1/) with the slot's launcher key: every call without it is refused,
// and so is every call while the slot has none.
func (m *Manager) Handler() http.Handler {
	return launcherapi.Handler(m.launcherKey, backend{m}, m.cfg.PollHold)
}

type hostKey struct{}

// WithHost is ctx for a launcher's call to host, the address and port in its AGENT_URL: its game is told the same.
func WithHost(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, hostKey{}, host)
}

// backend is the launcher's side of the Manager.
type backend struct{ m *Manager }

// Desired answers a desired state newer than after, waiting for one until ctx ends.
func (b backend) Desired(ctx context.Context, after uint64) (launcherapi.Desired, bool) {
	m := b.m
	for {
		m.mu.Lock()
		m.seen = m.cfg.Now()
		d, wait := m.desired, m.gencond
		m.mu.Unlock()
		if d.Generation > after && d.Action != "" {
			if host, _ := ctx.Value(hostKey{}).(string); d.AgentURL != "" {
				d.AgentURL = "http://" + host + d.AgentURL
			}
			return d, true
		}
		select {
		case <-ctx.Done():
			return launcherapi.Desired{}, false
		case <-wait:
		}
	}
}

// Actual takes the launcher's report: the state announced follows it, and the versions no longer running leave the
// game's volume.
func (b backend) Actual(a launcherapi.Actual) {
	m := b.m
	m.mu.Lock()
	m.seen = m.cfg.Now()
	m.actual = a
	prev := m.running
	if a.State == launcherapi.StateRunning && a.Generation == m.desired.Generation {
		m.running = a.Version
	}
	running := m.running
	m.mu.Unlock()
	if running != prev && running != "" {
		m.prune(running)
	}
	if a.LastExit != nil {
		m.cfg.Exited(a.LastExit.At)
	}
	m.Poke()
}

// Logs passes the game's output on with the slot's logs.
func (b backend) Logs(ls []launcherapi.LogLine) {
	b.m.mu.Lock()
	b.m.seen = b.m.cfg.Now()
	since, tenancy := b.m.cleaned, b.m.kept().For
	b.m.mu.Unlock()
	// The last lines of a game that left are not the next one's.
	ls = slices.DeleteFunc(slices.Clone(ls), func(l launcherapi.LogLine) bool { return l.At.Before(since) })
	if len(ls) > 0 {
		b.m.cfg.Logs(tenancy, ls)
	}
}
