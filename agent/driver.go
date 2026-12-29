package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// The agent's driver mode (`agent serve`, arena plan P1.2 T04) runs its game side without NATS, steered through
// the conformance suite's driver API (mockagent.NewDriver) on loopback, so `arena contract test --agent-image
// <agent image> --agent-binary /agent` checks a game against the agent itself. The suite stands in for allocator:
// its matches go through the same Allocate as slot.<id>.allocate, its seats are signed with a key the agent makes
// at start, and the game's calls are recorded from the wire.

// DriverConfig configures ServeDriver.
type DriverConfig struct {
	SlotID, GameDir, GameHost string
	Ports                     []gameapi.Port
	// PortsPerMatch is how many of Ports each match gets, in their order (default 1; arena plan P2.11 D10).
	PortsPerMatch int
	// HeartbeatMs is the interval the hello reply asks for (default 5000).
	HeartbeatMs int
	// GameUID and GameGID own .arena/ (plan P1.2 D16).
	GameUID, GameGID int
	// StateDir, when set, is where the agent keeps the matches it holds, as in a slot, so a driver-mode agent that
	// restarts re-adopts them too (arena plan P2.3 T30); the conformance suite restarts it during a match.
	StateDir string
	// Bundle, when set, is a code bundle (.arenabundle) the agent gives a runtime image's launcher, which calls with
	// LauncherKey (arena plan P2.8 D39, drivercode.go).
	Bundle      string
	LauncherKey []byte
	// APIAddr serves the agent API, DriverAddr the driver API (loopback only).
	APIAddr, DriverAddr string
	Log                 *slog.Logger
}

// driverKid names the driver's seat key.
const driverKid = "driver"

// allocateRetry is how long the driver retries an allocation the game is not ready for (the contract's
// confirmation time): the suite hands out a match as soon as it saw the game ready, and a level 0 game's ports are
// probed once a second.
const allocateRetry = 30 * time.Second

// ServeDriver runs the agent's game side in driver mode until ctx ends.
func ServeDriver(ctx context.Context, c DriverConfig) error {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	jwk, err := jointoken.PublicJWK(&key.PublicKey, driverKid)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(jwk)
	if err != nil {
		return err
	}
	restart := func(time.Time) {} // the launcher's, with a bundle
	slot, err := gameapi.New(gameapi.Config{Restart: func(since time.Time) { restart(since) }, SlotID: c.SlotID, DataDir: c.GameDir, StateDir: c.StateDir, GameHost: c.GameHost, Ports: c.Ports,
		HeartbeatEvery: time.Duration(c.HeartbeatMs) * time.Millisecond, Log: c.Log,
		Keys: func(_ context.Context, kid string) (json.RawMessage, bool) { return raw, kid == driverKid },
		Events: func(e *natsapi.MatchEvent) {
			c.Log.Info("match event", "match", e.GetMatchId(), "event", fmt.Sprintf("%T", e.GetEvent()))
		}})
	if err != nil {
		return err
	}
	defer func() { _ = slot.Close() }()
	if err := slot.Apply(&natsapi.SlotConfig{Version: "driver", Recycle: natsapi.SlotConfig_RECYCLE_RESET,
		GameUid: uint32(c.GameUID), GameGid: uint32(c.GameGID), Readiness: natsapi.SlotConfig_READINESS_PROBE,
		PortsPerMatch: uint32(max(c.PortsPerMatch, 0))}); err != nil { //nolint:gosec // IDs from flags, not negative
		return err
	}
	// A runtime slot's .arena/ is its tenancy's before the secrets are written (arena plan P2.8 Q16 A).
	var launcher http.Handler
	if c.Bundle != "" {
		if launcher, restart, err = serveBundle(ctx, c, slot); err != nil {
			return err
		}
	}
	d := &driven{slot: slot, key: key, slotID: c.SlotID, rec: &mockagent.Recorder{}}
	if d.secret, d.cert, err = writeDriverSecrets(slot); err != nil {
		return err
	}
	api := d.rec.Wrap(slot.Handler())
	if launcher != nil {
		game := api
		api = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, launcherapi.Prefix+"/") {
				launcher.ServeHTTP(w, r)
				return
			}
			game.ServeHTTP(w, r)
		})
	}
	go func() { _ = slot.Run(ctx) }()
	servers := []*http.Server{
		{Addr: c.APIAddr, Handler: api, ReadHeaderTimeout: time.Minute},
		{Addr: c.DriverAddr, Handler: mockagent.NewDriver(d), ReadHeaderTimeout: time.Minute},
	}
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errs <- s.ListenAndServe() }()
	}
	c.Log.Info("agent serving in driver mode", "agent", c.APIAddr, "driver", c.DriverAddr, "data", c.GameDir)
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	for _, s := range servers {
		_ = s.Close()
	}
	return err
}

// writeDriverSecrets makes a slot secret and a self-signed certificate, as fleet's bundle would bring them, and
// writes them to .arena/.
func writeDriverSecrets(slot *gameapi.Slot) (secret, certSHA256 string, err error) {
	b := make([]byte, 32) // the slot secret: 64 hex characters (plan P1.2 D9)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	cert, key, sum, err := mockwire.SlotCert()
	if err != nil {
		return "", "", err
	}
	secret = hex.EncodeToString(b)
	return secret, sum, slot.WriteSecrets(secret, cert, key)
}

// driven is the agent's game side as the driver API steers it.
type driven struct {
	slot         *gameapi.Slot
	rec          *mockagent.Recorder
	key          *ecdsa.PrivateKey
	slotID       string
	secret, cert string
}

func (d *driven) Observed() mockagent.Observations { return d.rec.Observed() }
func (d *driven) CertSHA256() string               { return d.cert }
func (d *driven) Secret() string                   { return d.secret }
func (d *driven) RequestRestart(now bool) error    { return d.slot.RequestRestart(now) }

// Seat signs a join token for playerID in matchID, as allocator does (plan P1.2 D22).
func (d *driven) Seat(matchID, playerID string) (string, error) {
	now := time.Now()
	return jointoken.Sign(d.key, driverKid, jointoken.Claims{Issuer: jointoken.Issuer, Slot: d.slotID, Player: playerID,
		Match: matchID, IssuedAt: now.Unix(), Expires: now.Add(time.Hour).Unix()})
}

// AddSeats gives seats in a held match as slot.<id>.seats would (contract 1.2).
func (d *driven) AddSeats(matchID string, players []agentapi.Player, rejoin bool) error {
	return addSeats(d.slot, matchID, players, rejoin)
}

// Kick takes a player's seat in a held match back as Control.kick would (contract 1.6).
func (d *driven) Kick(matchID, playerID, reason string) error {
	return kick(d.slot, matchID, playerID, reason)
}

// kick takes a seat back through slot; the suite sees for itself whether the game reads it.
func kick(slot *gameapi.Slot, matchID, playerID, reason string) error {
	if why := slot.Kick(matchID, playerID, reason); why != "" {
		return errors.New("the agent refused the kick: " + why)
	}
	return nil
}

// addSeats gives seats through slot as allocator's slot.<id>.seats does.
func addSeats(slot *gameapi.Slot, matchID string, players []agentapi.Player, rejoin bool) error {
	nm, err := matchOf(agentapi.MatchContext{MatchId: matchID, Players: players})
	if err != nil {
		return err
	}
	if reason := slot.AddSeats(matchID, nm.GetPlayers(), rejoin); reason != "" {
		return errors.New("the agent refused the seats: " + reason)
	}
	return nil
}

// Allocate hands m to the game as slot.<id>.allocate would. The suite allocates to a game without hello only once
// its own hello deadline passed, so the game runs at level 0 from then on.
func (d *driven) Allocate(m agentapi.MatchContext) (agentapi.MatchContext, error) {
	if len(d.Observed().Hellos) == 0 {
		d.slot.NoHello()
	}
	nm, err := matchOf(m)
	if err != nil {
		return m, err
	}
	deadline := time.Now().Add(allocateRetry)
	for {
		allocatedNow(nm, m)
		out, reason := d.slot.Allocate(nm)
		switch {
		case reason == "":
			return out, nil
		case reason != gameapi.NotReady || time.Now().After(deadline):
			return out, errors.New("the agent refused the match: " + reason)
		}
		time.Sleep(time.Second / 5) // between attempts
	}
}

// allocatedNow gives a match whose allocation the suite left untimed the time of this attempt: the game's deadlines
// count from the one that was taken, not from the first, made before the game was ready.
func allocatedNow(nm *natsapi.Match, m agentapi.MatchContext) {
	if m.AllocatedAt.IsZero() {
		nm.AllocatedAt = timestamppb.Now()
	}
}

// matchOf is the contract's match context as allocator sends it.
func matchOf(m agentapi.MatchContext) (*natsapi.Match, error) {
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	nm := &natsapi.Match{MatchId: m.MatchId, MatchToken: m.MatchToken, Build: str(m.Build), Region: str(m.Region),
		Port: uint32(m.Port), ContainerPort: uint32(m.ContainerPort), Ports: gameapi.WirePorts(m.Ports), Mode: str(m.Mode), Map: str(m.Map), //nolint:gosec // ports are 1-65535
		MaxDurationS: uint32(m.MaxDurationS), AllocatedAt: timestamppb.New(m.AllocatedAt), Backfill: m.Backfill != nil && *m.Backfill} //nolint:gosec // positive
	allocatedNow(nm, m)
	if m.Config != nil {
		b, err := json.Marshal(*m.Config)
		if err != nil {
			return nil, err
		}
		nm.ConfigJson = b
	}
	for _, p := range m.Players {
		np := &natsapi.Player{PlayerId: p.PlayerId, Seat: p.Seat, PartyId: str(p.PartyId)}
		if p.Team != nil {
			t := int32(*p.Team) //nolint:gosec // a team number
			np.Team = &t
		}
		if p.Attrs != nil {
			b, err := json.Marshal(*p.Attrs)
			if err != nil {
				return nil, err
			}
			np.AttrsJson = b
		}
		nm.Players = append(nm.Players, np)
	}
	return nm, nil
}
