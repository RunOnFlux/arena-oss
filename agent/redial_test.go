package agent

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// The agent never gives up on NATS (arena plan P1.3 D94; arena's docs/flows/slot-lifecycle-failures.md, A-01).

// calloutRequest is what the test's auth callout saw of one connection.
type calloutRequest struct {
	name      string
	withToken bool
	admitted  bool
}

// calloutServer runs a NATS server whose clients, all but the callout's own, are admitted or refused by an auth
// callout, as arena's agents' server and agentgw do (arena's devnats.StartAgents): decide answers each connection,
// with when its credentials expire (zero: never). The server sends a nonce, which the agent signs with its key.
func calloutServer(t *testing.T, decide func(name string, withToken bool) (bool, time.Time)) (string, func() []calloutRequest) {
	t.Helper()
	issuer, _ := nkeys.CreateAccount()
	issuerPub, _ := issuer.PublicKey()
	callout, _ := nkeys.CreateUser()
	calloutPub, _ := callout.PublicKey()
	agents, auth := server.NewAccount("AGENTS"), server.NewAccount("AUTH")
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true,
		Accounts: []*server.Account{agents, auth}, Nkeys: []*server.NkeyUser{{Nkey: calloutPub, Account: auth}},
		AuthCallout: &server.AuthCallout{Issuer: issuerPub, Account: "AUTH", AuthUsers: []string{calloutPub}, AllowedAccounts: []string{"AGENTS"}}})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server did not start")
	}
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL(), nats.Nkey(calloutPub, callout.Sign))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	var mu sync.Mutex
	var seen []calloutRequest
	if _, err := nc.Subscribe("$SYS.REQ.USER.AUTH", func(m *nats.Msg) {
		rc, err := jwt.DecodeAuthorizationRequestClaims(string(m.Data))
		if err != nil {
			t.Error(err)
			return
		}
		req := rc.AuthorizationRequest
		r := calloutRequest{name: req.ConnectOptions.Name, withToken: req.ConnectOptions.Token != ""}
		admit, expires := decide(r.name, r.withToken)
		resp := jwt.NewAuthorizationResponseClaims(req.UserNkey)
		resp.Audience = req.Server.ID
		if admit {
			uc := jwt.NewUserClaims(req.UserNkey)
			uc.Audience = "AGENTS"
			if !expires.IsZero() {
				uc.Expires = expires.Unix()
			}
			if resp.Jwt, err = uc.Encode(issuer); err != nil {
				t.Error(err)
				return
			}
		} else {
			resp.Error = "refused by the test"
		}
		r.admitted = admit
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		token, err := resp.Encode(issuer)
		if err != nil {
			t.Error(err)
			return
		}
		_ = m.Respond([]byte(token))
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return s.ClientURL(), func() []calloutRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]calloutRequest(nil), seen...)
	}
}

// TestAgentSurvivesRefusals: the agent's first credentials expire, its re-connection is refused three times (the
// key record gone, OpenBao or FluxOS down: A-01), then admitted. nats.go alone closes the connection for good after
// the second refusal; the agent dials again, shows its key alone and then the token, and announces again.
func TestAgentSurvivesRefusals(t *testing.T) {
	var agentRequests, refusals atomic.Int32
	url, requests := calloutServer(t, func(name string, _ bool) (bool, time.Time) {
		if name != "s1" {
			return true, time.Time{} // the test's own connection
		}
		switch n := agentRequests.Add(1); {
		case n == 1:
			return true, time.Now().Add(2 * time.Second) // short credentials: the server ends the connection
		case n <= 4:
			refusals.Add(1)
			return false, time.Time{}
		}
		return true, time.Time{}
	})
	watch, err := nats.Connect(url, nats.Name("watch"))
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	sub, err := watch.SubscribeSync("slot.s1.announce")
	if err != nil {
		t.Fatal(err)
	}
	_ = watch.Flush()

	cfg := testConfig(t, url)
	cfg.RedialWait = 100 * time.Millisecond
	run(t, cfg)
	if _, err := sub.NextMsg(10 * time.Second); err != nil {
		t.Fatalf("no announce on the first connection: %v", err)
	}
	for deadline := time.Now().Add(15 * time.Second); refusals.Load() < 3; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d refusals: the agent stopped asking (%+v)", refusals.Load(), requests())
		}
	}
	refusedAt := time.Now()
	for {
		m, err := sub.NextMsg(10 * time.Second)
		if err != nil {
			t.Fatalf("no announce after the refusals: the agent gave up (%+v)", requests())
		}
		var a natsapi.Announce
		if proto.Unmarshal(m.Data, &a) == nil && a.GetSentAt().AsTime().After(refusedAt) {
			break
		}
	}
	var keyAlone, token bool
	for _, r := range requests()[1:] {
		if r.name == "s1" && !r.admitted {
			keyAlone = keyAlone || !r.withToken
			token = token || r.withToken
		}
	}
	if !keyAlone || !token {
		t.Errorf("after the first admission the agent showed its key alone %v and the token %v; want both (%+v)", keyAlone, token, requests())
	}
}

// TestAgentExitsWithoutNATS: after the exitAfter setting with no NATS connection, at start or once it was lost, Run
// returns ErrNoConnection (the agent exits with code 0 and FluxOS starts it again); the slot config sets it, and 0
// never ends Run.
func TestAgentExitsWithoutNATS(t *testing.T) {
	start := func(t *testing.T, cfg Config) (*Agent, <-chan error) {
		t.Helper()
		a, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done, finished := make(chan error, 1), make(chan struct{})
		go func() { done <- a.Run(ctx); close(finished) }()
		t.Cleanup(func() { cancel(); <-finished })
		return a, done
	}
	ended := func(t *testing.T, done <-chan error, within time.Duration) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, ErrNoConnection) {
				t.Fatalf("Run: %v, want ErrNoConnection", err)
			}
		case <-time.After(within):
			t.Fatal("the agent did not exit without a connection")
		}
	}
	// withFleet is a NATS server without auth, with fleet answering slot.s1.config with st; stop shuts it down.
	withFleet := func(t *testing.T, st *natsapi.AgentSettings) (url string, stop func()) {
		t.Helper()
		s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true, AlwaysEnableNonce: true})
		if err != nil {
			t.Fatal(err)
		}
		go s.Start()
		if !s.ReadyForConnections(10 * time.Second) {
			t.Fatal("nats-server did not start")
		}
		t.Cleanup(s.Shutdown)
		nc, err := nats.Connect(s.ClientURL(), nats.NoReconnect())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		var current atomic.Pointer[natsapi.SlotConfig]
		current.Store(slotConfig("v1", st))
		fleet(t, nc, &current)
		_ = nc.Flush()
		return s.ClientURL(), s.Shutdown
	}
	until := func(t *testing.T, a *Agent, want time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); a.settings().exitAfter != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("exitAfter %s, want %s from the slot config", a.settings().exitAfter, want)
			}
		}
	}

	t.Run("never reached", func(t *testing.T) {
		closedPort := "nats://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(testkit.FreePort(t)))
		cfg := testConfig(t, closedPort)
		cfg.RedialWait, cfg.ExitAfter = 50*time.Millisecond, 300*time.Millisecond
		began := time.Now()
		_, done := start(t, cfg)
		ended(t, done, 5*time.Second)
		if took := time.Since(began); took < cfg.ExitAfter {
			t.Errorf("exited after %s, before exitAfter (%s)", took, cfg.ExitAfter)
		}
	})

	t.Run("lost, from the slot config", func(t *testing.T) {
		url, stop := withFleet(t, &natsapi.AgentSettings{ExitAfter: durationpb.New(300 * time.Millisecond)})
		cfg := testConfig(t, url)
		cfg.RedialWait, cfg.ExitAfter = 50*time.Millisecond, time.Hour
		a, done := start(t, cfg)
		until(t, a, 300*time.Millisecond)
		stop()
		ended(t, done, 5*time.Second)
	})

	t.Run("zero never exits", func(t *testing.T) {
		url, stop := withFleet(t, &natsapi.AgentSettings{ExitAfter: durationpb.New(0)})
		cfg := testConfig(t, url)
		cfg.RedialWait, cfg.ExitAfter = 50*time.Millisecond, 300*time.Millisecond
		a, done := start(t, cfg)
		until(t, a, 0)
		stop()
		select {
		case err := <-done:
			t.Fatalf("Run ended with exitAfter 0: %v", err)
		case <-time.After(1500 * time.Millisecond):
		}
	})
}
