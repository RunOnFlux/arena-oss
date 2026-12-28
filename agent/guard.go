package agent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math/bits"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Who may call a container's agent API (arena plan P2.8 container lending D6). On a server whose containers work for
// different games a neighbour reaches this port too: it could say hello for the other game, end its matches with results of
// its choice, and read its players' tokens. So there the API answers its own container only, by two things each on its own
// enough to stop another: the call comes from that container's address, and its path starts with one made from the
// container's slot secret, which its launcher hands to its game in AGENT_URL and which is new with each tenant. On a server
// that works for one game nothing is asked, as before.

// apiPath is the path a container's AGENT_URL ends in. It is made from the slot secret, which only that game can read, and
// says nothing of it.
func apiPath(secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("fluxarena agent api"))
	return apiPrefix + hex.EncodeToString(m.Sum(nil))
}

const (
	apiPrefix = "/t/"
	// guardFile keeps a guard's state in the agent's own volume: an agent that restarts refuses what it refused before, and
	// a game goes on playing while fleet is away.
	guardFile = "api.json"
)

// guard is one container's.
type guard struct {
	host, file     string
	lookup         func(ctx context.Context, host string) ([]string, error)
	every, timeout time.Duration
	log            *slog.Logger

	mu    sync.Mutex
	state guardState
	next  string // the path of the secret in the volume: the next start's
	// inForce ends when the path in force does, and with it the calls that came by it: a last tenant's long-poll must not be
	// answered with the next one's match.
	inForce context.Context //nolint:containedctx // many calls'
	end     context.CancelFunc
	calls   uint64 // this container's to its neighbours' APIs

	look   sync.Mutex
	addrs  []netip.Addr
	looked time.Time
}

type guardState struct {
	// Own: the container has a game of its own, so its API is for it alone.
	Own bool `json:"own"`
	// Path is what a call's path must start with: that of the game the launcher was last told to start; empty for one from
	// before the container had a game of its own.
	Path string `json:"path,omitempty"`
	// Closed: the last game is gone and no other was started yet, so nobody has a cause to call.
	Closed bool `json:"closed,omitempty"`
}

func newGuard(host, dir string, c Config, log *slog.Logger) *guard {
	g := &guard{host: host, file: filepath.Join(dir, guardFile), lookup: c.LookupHost, every: c.RetryWait, timeout: c.RequestTimeout, log: log}
	b, err := os.ReadFile(g.file)
	if err == nil {
		err = json.Unmarshal(b, &g.state)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("agent API: its saved state cannot be read; it answers nobody until its game is started", "err", err)
		g.state = guardState{Own: true, Closed: true}
	}
	g.next = g.state.Path
	g.renew()
	return g
}

// renew ends the calls in flight. g.mu is held, or g is not shared yet.
func (g *guard) renew() {
	if g.end != nil {
		g.end()
	}
	g.inForce, g.end = context.WithCancel(context.Background())
}

// change puts a state in force once it is kept.
func (g *guard) change(f func(*guardState)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.state
	f(&st)
	if st == g.state {
		return nil
	}
	b, err := json.Marshal(st)
	if err == nil {
		err = os.WriteFile(g.file+".tmp", b, 0o600) //nolint:mnd // the agent's alone
	}
	if err == nil {
		err = os.Rename(g.file+".tmp", g.file)
	}
	if err != nil {
		return err
	}
	if st.Path != g.state.Path || st.Closed && !g.state.Closed {
		g.renew()
	}
	g.state = st
	return nil
}

// own says whether the container has a game of its own.
func (g *guard) own(on bool) error {
	return g.change(func(st *guardState) {
		st.Own = on
		if !on {
			st.Closed = false
		}
	})
}

func (g *guard) isOwn() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.Own
}

// secret takes the slot secret written to the volume: the path of the next start.
func (g *guard) secret(s string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next = apiPath(s)
}

// path is what the AGENT_URL of a game started now ends in; empty on a server that works for one game.
func (g *guard) path() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.state.Own {
		return ""
	}
	return g.next
}

// start puts path in force: the launcher is about to be told to start a game with it.
func (g *guard) start(path string) error {
	if g.isOwn() && path == "" {
		return errors.New("the container's secrets are not there yet")
	}
	return g.change(func(st *guardState) { st.Path, st.Closed = path, false })
}

// vacate closes the API: the last game is gone, and its path is worth nothing from now on.
func (g *guard) vacate() error {
	g.mu.Lock()
	own := g.state.Own
	if own {
		g.next = ""
	}
	g.mu.Unlock()
	if !own {
		return nil
	}
	return g.change(func(st *guardState) { st.Path, st.Closed = "", true })
}

// is reports whether addr is the container's, asking for its addresses again when it is not among those known and the last
// time is long enough ago: a container that was made again has another. sure is false when it was not asked again.
func (g *guard) is(ctx context.Context, addr netip.Addr) (is, sure bool) {
	g.look.Lock()
	defer g.look.Unlock()
	if slices.Contains(g.addrs, addr) {
		return true, true
	}
	if !g.looked.IsZero() && time.Since(g.looked) < g.every {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	hosts, err := g.lookup(ctx, g.host)
	g.looked = time.Now()
	if err != nil { // the addresses known stay: the resolver may be away for a moment
		g.log.Warn("agent API: the container's address is not known", "host", g.host, "err", err)
		return false, false
	}
	g.addrs = nil
	for _, h := range hosts {
		if a, err := netip.ParseAddr(h); err == nil {
			g.addrs = append(g.addrs, a.Unmap())
		}
	}
	return slices.Contains(g.addrs, addr), true
}

// admit is the request as the API reads it, without the path in front, or the status it is refused with.
func (g *guard) admit(r *http.Request) (*http.Request, context.CancelFunc, int) {
	g.mu.Lock()
	st, inForce := g.state, g.inForce
	g.mu.Unlock()
	path := r.URL.Path
	if tail, ok := strings.CutPrefix(path, apiPrefix); ok {
		token, rest, _ := strings.Cut(tail, "/")
		if st.Path == "" || subtle.ConstantTimeCompare([]byte(apiPrefix+token), []byte(st.Path)) != 1 {
			return nil, nil, http.StatusForbidden
		}
		path = "/" + rest
	} else if st.Path != "" {
		return nil, nil, http.StatusForbidden
	}
	if st.Closed {
		return nil, nil, http.StatusForbidden
	}
	if st.Own {
		from, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return nil, nil, http.StatusForbidden
		}
		switch is, sure := g.is(r.Context(), from.Addr().Unmap()); {
		case !is && sure:
			return nil, nil, http.StatusForbidden
		case !is: // it may be the container with a new address: a game asks again after this answer
			return nil, nil, http.StatusServiceUnavailable
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(inForce, cancel)
	out := r.Clone(ctx)
	out.URL.Path, out.URL.RawPath = path, ""
	return out, func() { stop(); cancel() }, 0
}

// guarded serves h to those the unit's guard admits. A refused call is counted for the container it came from, when that is
// another of the slot: staff are to see which tenant tries its neighbour's API.
func (u *unit) guarded(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in, done, status := u.guard.admit(r)
		if status == 0 {
			defer done()
			h.ServeHTTP(w, in)
			return
		}
		u.a.refusedCall(r, u)
		var e agentapi.Error
		e.Error.Code, e.Error.Message = "forbidden", "this is another game's agent API: use AGENT_URL as it is given"
		if status == http.StatusServiceUnavailable {
			e.Error.Code, e.Error.Message = "unavailable", "the caller's address is being looked up: try again"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(e)
	})
}

// refusedCall counts a call refused by to's guard for the container of the slot it came from, if it is another one.
func (a *Agent) refusedCall(r *http.Request, to *unit) {
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return
	}
	addr := from.Addr().Unmap()
	if is, _ := to.guard.is(r.Context(), addr); is {
		return // its own, with an old path or none
	}
	for _, u := range a.units {
		if u == to {
			continue
		}
		if is, _ := u.guard.is(r.Context(), addr); !is {
			continue
		}
		u.guard.mu.Lock()
		u.guard.calls++
		n := u.guard.calls
		u.guard.mu.Unlock()
		if bits.OnesCount64(n) == 1 { // the first, then each time it doubled
			a.cfg.Log.Warn("a container called another one's agent API; refused", "from", unitName(u.n), "to", unitName(to.n), "calls", n)
			a.announceNow()
		}
		return
	}
}

// neighbourCalls counts the unit's calls to its neighbours' APIs.
func (u *unit) neighbourCalls() uint64 {
	u.guard.mu.Lock()
	defer u.guard.mu.Unlock()
	return u.guard.calls
}

// lookupHost asks the machine's resolver, which in a slot is Docker's: it knows the app's other containers by name.
func lookupHost(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}
