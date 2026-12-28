package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/runonflux/arena-oss/agent/gameapi"
)

// Config is what the agent runs with. FromEnv fills it from the slot's environment (Architecture › The agent,
// step 1); the times are the defaults of settings that arrive over NATS later (arena plan P1.2 D5, T05).
type Config struct {
	// SlotID is the slot's ID (SLOT_ID). It names the agent's NATS connection and its subjects.
	SlotID string
	// BootstrapToken is exchanged once for the slot's NATS access (BOOTSTRAP_TOKEN).
	BootstrapToken string
	// NATSURLs are the agents' NATS servers, tried in turn (NATS_URLS, comma-separated).
	NATSURLs []string
	// CAPin, when set, is the SHA-256 of the CA the agents' NATS server must present (NATS_CA_SHA256, hex; arena plan
	// P1.2 D33): every connection is then TLS, verified against that CA alone. Without it a tls:// URL is verified
	// against the system's roots.
	CAPin []byte
	// More are the slot's game containers after the first (arena plan P2.11 D12), from GAME2_HOST and GAME2_PUBLIC_PORTS,
	// GAME3_HOST and so on; none in a slot with one.
	More []UnitConfig
	// NodeIP is the node's IP (FLUX_NODE_HOST_IP, set by FluxOS).
	NodeIP string
	// GamePorts are the game's container ports and PublicPorts the public ports they map to, in the same order
	// (GAME_PORTS and PUBLIC_PORTS).
	GamePorts, PublicPorts []int
	// StateDir is the agent's own volume (/var/lib/agent: /agent is the binary, arena plan P1.3 D68), which the game
	// never sees: the agent's key lives there, and the matches it holds, which it re-adopts after a restart (arena
	// plan P2.3 T30; gameapi's state.go).
	StateDir string
	// Version is the agent's version, announced.
	Version string
	// GameHost is where the game container answers (GAME_HOST, fluxgame_<app>; Architecture › The agent, step 3).
	GameHost string
	// GameDir is the game's volume as the agent sees it (default /game: the spec mounts it as 0:/game; AGENT_GAME_DIR
	// overrides it).
	GameDir string
	// APIAddr is where the agent API listens (default :7070, never published; plan P1.2 D1). APIListener, when set,
	// is used instead (tests).
	APIAddr     string
	APIListener net.Listener
	// WrapAPI, when set, wraps the agent API's handler (tests record the game's calls with it).
	WrapAPI func(http.Handler) http.Handler
	// LookupHost finds a game container's addresses by its name (guard.go); nil asks the container's resolver.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// CodeHTTP downloads code versions (arena plan P2.8 T10); nil uses a client of its own.
	CodeHTTP *http.Client
	// Game holds the game side's times and caps (heartbeat, watchdog, confirmation, hello, probes, logs, dumps,
	// expiry margin) and its log and dump folders, relative to the game's volume (GAME_LOG_DIR and GAME_DUMP_DIR,
	// default logs and crash); its other fields are the agent's own.
	Game gameapi.Config
	// BeaconAddr is where the beacon listens (default :7080; Architecture › Ports); "off" runs none.
	BeaconAddr string
	// BeaconRate and BeaconBurst limit the beacon's echoes per source (default 20 per second, burst 40).
	BeaconRate, BeaconBurst int
	// StealEvery is how often the node's CPU steal is reported (default 60 s), read from ProcStat (/proc/stat).
	StealEvery time.Duration
	ProcStat   string

	// AnnounceEvery is the announce interval (default 5 s).
	AnnounceEvery time.Duration
	// JWKSRefresh is how often the join-token keys are fetched again (default 10 min).
	JWKSRefresh time.Duration
	// RequestTimeout bounds one NATS request (default 2 s).
	RequestTimeout time.Duration
	// RetryWait is the wait between nats.go's own re-connections and between requests that failed (default 2 s).
	RetryWait time.Duration
	// RedialWait is the wait between the agent's own attempts to reach NATS, at start and after a connection closed,
	// plus a random part up to as much again (default 2 s; arena plan P1.3 D94).
	RedialWait time.Duration
	// ExitAfter is how long the agent goes without a NATS connection before Run returns ErrNoConnection (default
	// 30 min; negative: never; arena plan P1.3 D94).
	ExitAfter time.Duration
	// Dialer, when set, opens the agent's connections (tests send a PROXY protocol header with it).
	Dialer nats.CustomDialer
	Log    *slog.Logger
}

// FromEnv reads the slot's environment through getenv (os.Getenv).
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		SlotID: getenv("SLOT_ID"), BootstrapToken: getenv("BOOTSTRAP_TOKEN"), NodeIP: getenv("FLUX_NODE_HOST_IP"),
		StateDir: "/var/lib/agent", GameHost: getenv("GAME_HOST"), GameDir: getenv("AGENT_GAME_DIR"),
	}
	if v := getenv("AGENT_STATE_DIR"); v != "" {
		c.StateDir = v
	}
	for u := range strings.SplitSeq(getenv("NATS_URLS"), ",") {
		if u = strings.TrimSpace(u); u != "" {
			c.NATSURLs = append(c.NATSURLs, u)
		}
	}
	var err error
	if c.CAPin, err = ParseCAPin(getenv("NATS_CA_SHA256")); err != nil {
		return c, fmt.Errorf("NATS_CA_SHA256: %w", err)
	}
	if c.GamePorts, err = ParsePorts(getenv("GAME_PORTS")); err != nil {
		return c, fmt.Errorf("GAME_PORTS: %w", err)
	}
	if c.PublicPorts, err = ParsePorts(getenv("PUBLIC_PORTS")); err != nil {
		return c, fmt.Errorf("PUBLIC_PORTS: %w", err)
	}
	if c.Game.LogDir, err = VolumePath(getenv("GAME_LOG_DIR"), "logs"); err != nil {
		return c, fmt.Errorf("GAME_LOG_DIR: %w", err)
	}
	if c.Game.DumpDir, err = VolumePath(getenv("GAME_DUMP_DIR"), "crash"); err != nil {
		return c, fmt.Errorf("GAME_DUMP_DIR: %w", err)
	}
	for n := 1; getenv(unitVar(n, "HOST")) != ""; n++ {
		u := UnitConfig{GameHost: getenv(unitVar(n, "HOST"))}
		if u.PublicPorts, err = ParsePorts(getenv(unitVar(n, "PUBLIC_PORTS"))); err != nil {
			return c, fmt.Errorf("%s: %w", unitVar(n, "PUBLIC_PORTS"), err)
		}
		c.More = append(c.More, u)
	}
	return c, c.check()
}

// unitVar names a variable of the slot's game container n, from 1: GAME2_HOST.
func unitVar(n int, name string) string { return "GAME" + strconv.Itoa(n+1) + "_" + name }

// VolumePath turns a folder of the game's volume, as the game sees it (/data/logs) or as the agent does
// (/game/logs), into a path relative to the volume; empty gives def.
func VolumePath(p, def string) (string, error) {
	if p == "" {
		return def, nil
	}
	rel := p
	for _, mount := range []string{"/data", "/game"} {
		if p == mount {
			return ".", nil
		}
		if r, ok := strings.CutPrefix(p, mount+"/"); ok {
			rel = r
		}
	}
	rel = path.Clean(rel)
	if path.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%q is not in the game's volume (/data)", p)
	}
	return rel, nil
}

// ParsePorts reads a port list: "7001,7002", a range "23411-23415", or both mixed.
func ParsePorts(s string) ([]int, error) {
	var ports []int
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		first, err := port(lo)
		if err != nil {
			return nil, err
		}
		last := first
		if isRange {
			if last, err = port(hi); err != nil {
				return nil, err
			}
		}
		if last < first {
			return nil, fmt.Errorf("%q: the range ends before it starts", part)
		}
		for p := first; p <= last; p++ {
			ports = append(ports, p)
		}
	}
	return ports, nil
}

func port(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%q is not a port", s)
	}
	return n, nil
}

// check reports what is missing or inconsistent.
func (c Config) check() error {
	var errs []error
	if c.SlotID == "" || strings.ContainsAny(c.SlotID, ".*> \t") {
		errs = append(errs, fmt.Errorf("SLOT_ID %q is not a slot ID", c.SlotID))
	}
	if len(c.NATSURLs) == 0 {
		errs = append(errs, errors.New("NATS_URLS is empty"))
	}
	if ip := net.ParseIP(c.NodeIP); ip == nil {
		errs = append(errs, fmt.Errorf("FLUX_NODE_HOST_IP %q is not an IP", c.NodeIP))
	}
	if len(c.GamePorts) == 0 || len(c.GamePorts) != len(c.PublicPorts) {
		errs = append(errs, fmt.Errorf("GAME_PORTS has %d ports and PUBLIC_PORTS %d: they pair up one to one", len(c.GamePorts), len(c.PublicPorts)))
	}
	seen := map[int]bool{}
	for _, p := range c.PublicPorts {
		seen[p] = true
	}
	for i, u := range c.More {
		if len(u.PublicPorts) != len(c.GamePorts) {
			errs = append(errs, fmt.Errorf("%s has %d ports and GAME_PORTS %d", unitVar(i+1, "PUBLIC_PORTS"), len(u.PublicPorts), len(c.GamePorts)))
		}
		if n := len(u.GamePorts); n != 0 && n != len(c.GamePorts) {
			errs = append(errs, fmt.Errorf("container %s has %d container ports and GAME_PORTS %d", unitName(i+1), n, len(c.GamePorts)))
		}
		for _, p := range u.PublicPorts {
			if seen[p] {
				errs = append(errs, fmt.Errorf("%s: port %d is another container's", unitVar(i+1, "PUBLIC_PORTS"), p))
			}
			seen[p] = true
		}
	}
	if c.StateDir == "" {
		errs = append(errs, errors.New("no state folder"))
	}
	return errors.Join(errs...)
}

// apiPort is the agent API's port for the first game container; each one after it has the next (arena plan P2.11 D30).
const apiPort = 7070

func (c *Config) defaults() {
	if c.AnnounceEvery == 0 {
		c.AnnounceEvery = 5 * time.Second
	}
	if c.JWKSRefresh == 0 {
		c.JWKSRefresh = 10 * time.Minute
	}
	if c.RequestTimeout == 0 {
		c.RequestTimeout = 2 * time.Second
	}
	if c.RetryWait == 0 {
		c.RetryWait = 2 * time.Second
	}
	if c.RedialWait == 0 {
		c.RedialWait = 2 * time.Second
	}
	if c.ExitAfter == 0 {
		c.ExitAfter = 30 * time.Minute
	}
	if c.LookupHost == nil {
		c.LookupHost = lookupHost
	}
	if c.Version == "" {
		c.Version = "dev"
	}
	if c.GameDir == "" {
		c.GameDir = "/game"
	}
	if c.APIAddr == "" {
		c.APIAddr = ":" + strconv.Itoa(apiPort)
	}
	for i := range c.More { // game2's volume is /game2 and its agent API the port after the first's
		u := &c.More[i]
		if u.GameDir == "" {
			u.GameDir = c.GameDir + strconv.Itoa(i+2)
		}
		if u.APIAddr == "" {
			u.APIAddr = ":" + strconv.Itoa(apiPort+i+1)
		}
	}
	if c.BeaconAddr == "" {
		c.BeaconAddr = ":7080"
	}
	if c.BeaconRate == 0 {
		c.BeaconRate = 20
	}
	if c.BeaconBurst == 0 {
		c.BeaconBurst = 40
	}
	if c.StealEvery == 0 {
		c.StealEvery = time.Minute
	}
	if c.ProcStat == "" {
		c.ProcStat = "/proc/stat"
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}
