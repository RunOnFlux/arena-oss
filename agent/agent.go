// Package agent is the FluxArena agent, which runs beside every game server in its own container (Architecture ›
// The agent). This first part (arena plan P1.2 T03) links the slot to the platform:
//
//   - its identity: an nkey the agent makes once and keeps in its own volume (/agent), never seen by the game;
//   - bootstrap: the first connection to the agents' NATS shows the slot's bootstrap token and that key, and arena's
//     agentgw admits it only from the node FluxOS runs the slot on; later connections, after a restart or when the
//     24-hour credentials run out, show the key alone (arena plan P1.2 D19);
//   - announce: the slot's ports, every 5 s on slot.<id>.announce;
//   - the join-token keys (JWKS), asked for on slot.<id>.jwks and kept (arena plan P1.2 D3, D7);
//   - it never gives up on NATS (arena plan P1.3 D94): a connection nats.go closes, or whose re-connection is
//     refused, is dialled again with the key and then the token, and after a while with no connection at all the
//     agent exits so FluxOS starts it again.
//
// Its second part (T04) is the game side, in gameapi: the agent API on :7070, matches from slot.<id>.allocate,
// control commands from slot.<id>.control, the slot config from slot.<id>.config, and match events on
// slot.<id>.match (arena plan P1.2 D20–D23). The matches it holds are kept in its state folder, so that an agent
// that restarts announces them again from its first announce and re-adopts those the game still holds (arena plan
// P2.3 T30, D29; contract 1.1).
//
// The subjects are arena's (api/nats/subjects.yaml); the payloads are in natsapi.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/beacon"
	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The agent's subjects (arena's api/nats/subjects.yaml). Its credentials allow slot.<id>.> and node.metric.<node>.
const (
	announceSubject = "slot.%s.announce"
	jwksSubject     = "slot.%s.jwks"
	inboxPrefix     = "slot.%s.inbox"
)

// Agent is a running agent.
type Agent struct {
	cfg         Config
	key         *identity
	units       []*unit       // the slot's game containers (unit.go)
	changed     chan struct{} // announce now
	reconfigure chan struct{} // ask for the slot config again
	// secretsVersion is the version of the secrets written to .arena/ (arena plan P1.3 D14); only configure uses it.
	secretsVersion string
	// tenancy is whom those secrets are for (SlotCode.tenancy); only configure uses it.
	tenancy string
	base    *slog.Logger // cfg.Log before the tee (extras.go)
	tun     tunables     // the agent's settings in force; mu guards it
	stop    context.CancelCauseFunc
	beacon  *beacon.Beacon

	mu      sync.Mutex
	nc      *nats.Conn
	keys    map[string]json.RawMessage // join-token keys by kid
	fetched time.Time                  // when keys were last asked for
	viaKey  bool                       // the last connection was admitted on the key alone
	known   bool                       // agentgw has admitted this key: a new connection shows it alone first
	lostAt  time.Time                  // since when the agent has had no NATS connection; zero while it has one
	link    chan struct{}              // the connection came or went, or the settings changed: exitWatch looks again

	// test is the test-node mode's state (testnode.go); certSHA256 the slot certificate's, as fleet sent it.
	test       testNode
	voice      voice // the matches' voice and text (voice.go)
	certSHA256 string
}

// ErrNoConnection ends Run when the agent has had no NATS connection for the exitAfter setting (arena plan P1.3
// D94). The agent then exits with code 0, so FluxOS starts its container again at once, without its crash backoff
// (FluxOS appReconciler.js:1259-1281 at bb776290d).
var ErrNoConnection = errors.New("no NATS connection")

// New checks cfg and loads or makes the agent's identity in cfg.StateDir.
func New(cfg Config) (*Agent, error) {
	cfg.defaults()
	if err := cfg.check(); err != nil {
		return nil, err
	}
	key, err := loadIdentity(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	a := &Agent{cfg: cfg, key: key, keys: map[string]json.RawMessage{}, changed: make(chan struct{}, 1),
		reconfigure: make(chan struct{}, 1), base: cfg.Log, tun: cfg.tunables(), known: !key.created,
		link: make(chan struct{}, 1)}
	a.cfg.Log = slog.New(&tee{next: cfg.Log.Handler(), a: a})
	if err := a.newUnits(); err != nil {
		return nil, err
	}
	return a, nil
}

// PublicKey is the agent's identity as agentgw records it.
func (a *Agent) PublicKey() string { return a.key.public }

// Run serves the game and the beacon, connects, announces, keeps the join-token keys and the slot config, takes
// matches and control commands, and sends the slot's logs and the node's CPU steal until ctx ends, or until it
// accepts debug.exit. The game is served from the start: it may say hello before the agent reaches NATS. A
// connection that closes is dialled again; after the exitAfter setting without one, Run returns ErrNoConnection.
func (a *Agent) Run(ctx context.Context) error {
	defer func() { _ = a.each(func(u *unit) error { return u.slot.Close() }) }()
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancelCause(ctx) // stops the server and goroutines below whichever way Run returns
	defer cancel(nil)
	a.mu.Lock()
	a.stop = cancel
	a.mu.Unlock()
	a.linkDown()
	for _, u := range a.units {
		if err := u.serveAPI(ctx); err != nil {
			return err
		}
	}
	if err := a.serveBeacon(ctx); err != nil {
		return err
	}
	for _, u := range a.units {
		wg.Go(func() { _ = u.slot.Run(ctx) })
		wg.Go(func() { u.code.Run(ctx) })
	}
	wg.Go(func() { a.exitWatch(ctx) })
	for {
		nc, err := a.connect(ctx)
		if err != nil {
			break // ctx ended
		}
		a.session(ctx, nc)
		if ctx.Err() != nil {
			break
		}
		wait := a.redialWait()
		a.cfg.Log.Warn("the NATS connection closed; dialling again", "in", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if ctx.Err() != nil {
			break
		}
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errDebugExit):
		a.base.Info("agent stopped by debug.exit")
	case errors.Is(cause, ErrNoConnection):
		a.base.Error("no NATS connection for too long; exiting so FluxOS starts the agent again", "exitAfter", a.settings().exitAfter)
		return ErrNoConnection
	}
	return nil
}

// session runs the agent's NATS side on nc until nc closes or ctx ends: the subscriptions, announces, the join-token
// keys, the slot config and the CPU steal. nats.go re-connects nc by itself after a break; a connection it closes
// (or that the agent closes when a re-connection is refused) ends the session, and Run dials again.
func (a *Agent) session(ctx context.Context, nc *nats.Conn) {
	closed := make(chan struct{})
	var once sync.Once
	nc.SetClosedHandler(func(*nats.Conn) {
		a.linkDown()
		once.Do(func() { close(closed) })
	})
	if nc.IsClosed() { // before the handler was set
		a.linkDown()
		once.Do(func() { close(closed) })
	}
	defer nc.Close()
	a.mu.Lock()
	a.nc = nc
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.nc == nc {
			a.nc = nil
		}
		a.mu.Unlock()
	}()
	a.cfg.Log.Info("agent connected", "slot", a.cfg.SlotID, "server", nc.ConnectedUrlRedacted(), "key", a.key.public)
	if err := a.subscribe(nc); err != nil {
		a.cfg.Log.Warn("NATS subscriptions", "err", err)
		return
	}
	sctx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		stop()
		wg.Wait()
	}()
	wg.Go(func() { a.announce(sctx, nc) })
	wg.Go(func() { a.refreshKeys(sctx, nc) })
	wg.Go(func() { a.configure(sctx, nc) })
	wg.Go(func() { a.reportSteal(sctx, nc) })
	select {
	case <-ctx.Done():
	case <-closed:
	}
}

// connect opens the agent's NATS connection. A key agentgw has admitted (kept from an earlier start, or admitted
// in this one) is shown alone first; when agentgw refuses it (a new node, or its record is gone), the bootstrap token
// goes with it. A new key always goes with the token. It tries every redialWait until ctx ends.
func (a *Agent) connect(ctx context.Context) (*nats.Conn, error) {
	for {
		a.mu.Lock()
		withToken := !a.known
		a.mu.Unlock()
		for {
			nc, err := a.dial(withToken)
			if err == nil {
				a.mu.Lock()
				a.viaKey, a.known = !withToken, true
				a.mu.Unlock()
				a.linkUp()
				return nc, nil
			}
			if refused(err) && !withToken && a.cfg.BootstrapToken != "" {
				a.cfg.Log.Info("the kept key was refused; bootstrapping with the token", "err", err)
				withToken = true
				continue
			}
			a.cfg.Log.Warn("NATS not reached", "err", err, "withToken", withToken)
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(a.redialWait()):
		}
	}
}

// refused reports whether err is the agents' NATS server refusing the agent's credentials.
func refused(err error) bool {
	return errors.Is(err, nats.ErrAuthorization) || errors.Is(err, nats.ErrAuthExpired) ||
		errors.Is(err, nats.ErrAuthRevoked) || errors.Is(err, nats.ErrAccountAuthExpired)
}

// redialWait is the redialWait setting plus a random part up to as much again, so that agents cut off together do
// not all ask agentgw at the same moment (arena plan P1.3 D94).
func (a *Agent) redialWait() time.Duration {
	w := a.settings().redialWait
	if w <= 0 {
		return w
	}
	return w + rand.N(w)
}

// linkDown records that the agent has no NATS connection, from now unless it already had none.
func (a *Agent) linkDown() {
	a.mu.Lock()
	if a.lostAt.IsZero() {
		a.lostAt = time.Now()
	}
	a.mu.Unlock()
	a.wakeExitWatch()
}

// linkUp records that the agent has a NATS connection.
func (a *Agent) linkUp() {
	a.mu.Lock()
	a.lostAt = time.Time{}
	a.mu.Unlock()
	a.wakeExitWatch()
}

func (a *Agent) wakeExitWatch() {
	select {
	case a.link <- struct{}{}:
	default:
	}
}

// exitWatch stops Run with ErrNoConnection once the agent has had no NATS connection for the exitAfter setting; 0
// never stops it.
func (a *Agent) exitWatch(ctx context.Context) {
	for {
		a.mu.Lock()
		lost, stop := a.lostAt, a.stop
		a.mu.Unlock()
		var timeUp <-chan time.Time
		var t *time.Timer
		if after := a.settings().exitAfter; !lost.IsZero() && after > 0 {
			left := time.Until(lost.Add(after))
			if left <= 0 {
				stop(ErrNoConnection)
				return
			}
			t = time.NewTimer(left)
			timeUp = t.C
		}
		select {
		case <-ctx.Done():
		case <-a.link:
		case <-timeUp:
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (a *Agent) dial(withToken bool) (*nats.Conn, error) {
	opts := []nats.Option{
		nats.Name(a.cfg.SlotID),
		nats.Nkey(a.key.public, a.key.sign),
		nats.CustomInboxPrefix(fmt.Sprintf(inboxPrefix, a.cfg.SlotID)),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(a.cfg.RetryWait),
		// nats.go would close the connection for good after the same refusal twice from a server (nats.go:4338-4352
		// at v1.56.0), and its re-connections show the first connection's credentials only. A refused
		// re-connection closes it here instead, and Run dials again with the key, then the token (arena plan P1.3 D94).
		nats.IgnoreAuthErrorAbort(),
		nats.ReconnectErrHandler(func(nc *nats.Conn, err error) {
			if refused(err) {
				a.cfg.Log.Warn("NATS re-connection refused; dialling again", "err", err)
				nc.Close()
			}
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			a.linkDown()
			if err != nil {
				a.cfg.Log.Info("NATS disconnected", "err", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			a.linkUp()
			a.cfg.Log.Info("NATS reconnected", "server", nc.ConnectedUrlRedacted())
		}),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { a.cfg.Log.Warn("NATS", "err", err) }),
	}
	if withToken {
		opts = append(opts, nats.Token(a.cfg.BootstrapToken))
	}
	switch {
	case a.cfg.CAPin != nil:
		opts = append(opts, (&pinned{pin: a.cfg.CAPin, next: a.cfg.Dialer}).options()...)
	case a.cfg.Dialer != nil:
		opts = append(opts, nats.SetCustomDialer(a.cfg.Dialer))
	}
	var servers string
	for i, u := range a.cfg.NATSURLs {
		if i > 0 {
			servers += ","
		}
		servers += u
	}
	return nats.Connect(servers, opts...)
}

// AdmittedOnKey reports whether the current connection was admitted on the kept key alone, without the token.
func (a *Agent) AdmittedOnKey() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.viaKey
}

// announce publishes the slot's announce now and every AnnounceEvery.
func (a *Agent) announce(ctx context.Context, nc *nats.Conn) {
	subject := fmt.Sprintf(announceSubject, a.cfg.SlotID)
	every := a.settings().announce
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if now := a.settings().announce; now != every { // a new setting
			every = now
			t.Reset(every)
		}
		b, err := proto.Marshal(a.announcement())
		if err == nil {
			err = nc.Publish(subject, b)
		}
		if err != nil {
			a.cfg.Log.Warn("announce", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.changed: // the game's state changed: announce it now
		}
	}
}

func (a *Agent) announcement() *natsapi.Announce {
	m := &natsapi.Announce{SlotId: a.cfg.SlotID, AgentVersion: a.cfg.Version, NodeIp: a.cfg.NodeIP,
		SentAt: timestamppb.Now(), Code: a.codeState()}
	for _, u := range a.units {
		g := u.slot.State()
		if u.n == 0 {
			m.Game = g
		}
		if len(a.units) > 1 {
			m.Units = append(m.Units, &natsapi.Unit{Game: g, Code: u.code.State()})
		}
		for i, public := range u.PublicPorts {
			m.Ports = append(m.Ports, &natsapi.Port{PublicPort: uint32(public), ContainerPort: uint32(u.GamePorts[i]), Unit: uint32(u.n)}) //nolint:gosec // ports are checked to be 1-65535
		}
		for _, p := range u.slot.FreePorts() {
			m.FreePorts = append(m.FreePorts, uint32(p)) //nolint:gosec // as above
		}
	}
	return m
}

// jwks is an RFC 7517 JWK Set; only each key's kid is read here.
type jwks struct {
	Keys []json.RawMessage `json:"keys"`
}

// refreshKeys asks for the join-token keys now and every JWKSRefresh; until it has them, every RetryWait.
func (a *Agent) refreshKeys(ctx context.Context, nc *nats.Conn) {
	for {
		wait := a.settings().jwksRefresh
		if err := a.fetchKeys(ctx, nc); err != nil {
			a.cfg.Log.Warn("join-token keys", "err", err)
			wait = a.cfg.RetryWait
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (a *Agent) fetchKeys(ctx context.Context, nc *nats.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	a.mu.Lock()
	a.fetched = time.Now()
	a.mu.Unlock()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(jwksSubject, a.cfg.SlotID), nil)
	if err != nil {
		return err
	}
	var set jwks
	if err := json.Unmarshal(msg.Data, &set); err != nil {
		return fmt.Errorf("the JWK Set: %w", err)
	}
	keys := map[string]json.RawMessage{}
	for _, k := range set.Keys {
		var id struct {
			Kid string `json:"kid"`
		}
		if json.Unmarshal(k, &id) == nil && id.Kid != "" {
			keys[id.Kid] = k
		}
	}
	a.mu.Lock()
	a.keys = keys
	a.mu.Unlock()
	return nil
}

// Key returns the join-token key named kid. A kid it does not have makes it ask again, at most once per RetryWait,
// so a key allocator has just added is found (arena plan P1.2 D7).
func (a *Agent) Key(ctx context.Context, kid string) (json.RawMessage, bool) {
	if k, ok := a.checkKey(kid); ok {
		return k, true // the suite's seats on a test node (testnode.go)
	}
	a.mu.Lock()
	k, ok := a.keys[kid]
	nc, stale := a.nc, time.Since(a.fetched) >= a.cfg.RetryWait
	a.mu.Unlock()
	if ok || nc == nil || !stale {
		return k, ok
	}
	if err := a.fetchKeys(ctx, nc); err != nil {
		a.cfg.Log.Warn("join-token keys", "err", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k, ok = a.keys[kid]
	return k, ok
}
