package conformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// Docker is the harness of `arena contract test` (arena plan P1.2 T02, D11): it runs o.Image the way a Flux slot runs
// it, as container flux<component>_<app> on the app's own network fluxDockerNetwork_<app>, beside the agent in its own
// container fluxagent_<app> (the mock agent, or the agent in its driver mode), sharing one volume (/data for the game,
// /game for the agent). It steers the agent through `docker exec`, sees the game's sockets from a sidecar container in
// the game's network namespace and its exit code with `docker inspect`, and runs the build's test client as
// containers on the app's network. Its zero value is ready to use, for one run.
type Docker struct {
	o      Options
	remote *mockagent.Remote

	net, vol, agent, game string
	created               []string           // containers to remove
	socks                 []mockagent.Socket // the game's sockets at the last look that worked
}

// Observing is how the Docker harness observes.
func (d *Docker) Observing() Observing {
	return Observing{
		Harness:      "docker",
		Ports:        "the sockets in the game's network namespace, listed by a sidecar container",
		Reach:        "a TCP connection from the agent's container; a UDP port by its socket on every address",
		ControlPort:  "hello's controlPort, compared with the build's ports, the only ones a slot publishes",
		Exit:         "the container's exit code",
		AgentRestart: "`docker restart --time 0` of the agent's container",
	}
}

func (d *Docker) logf(format string, args ...any) { logf(d.o.Log, format, args...) }

// docker runs the docker command and returns its trimmed standard output.
func (d *Docker) docker(ctx context.Context, args ...string) (string, error) {
	out, err := d.dockerBytes(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// dockerBytes runs the docker command and returns its standard output as is.
func (d *Docker) dockerBytes(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, d.o.Docker, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return nil, fmt.Errorf("docker %s: %w: %s", args[0], err, msg)
	}
	return out.Bytes(), nil
}

// launcherKeyBytes is a launcher key's size (arena plan P2.8 D9: 32 bytes, in hex in the game's environment);
// bundleInAgent is where the harness puts a bundle in the agent's container.
const (
	launcherKeyBytes = 32
	bundleInAgent    = "/bundle.arenabundle"
)

// Start creates the app's network and volume, the agent, then the game, as FluxOS runs a slot's components (plan
// P1.2 F1, F4, F6): each named flux<component>_<app> with its component's hostname, no other alias.
func (d *Docker) Start(ctx context.Context, o Options) (Started, error) {
	if o.Image == "" || o.AgentImage == "" {
		return Started{}, errors.New("conformance: Image and AgentImage are required")
	}
	d.o = o
	d.net, d.vol, d.agent, d.game = "fluxDockerNetwork_"+o.App, "flux_"+o.App, "fluxagent_"+o.App, "fluxgame_"+o.App
	label := "org.fluxarena.conformance=" + o.App
	if _, err := d.docker(ctx, "network", "create", "--label", label, d.net); err != nil {
		return Started{}, err
	}
	if _, err := d.docker(ctx, "volume", "create", "--label", label, d.vol); err != nil {
		return Started{}, err
	}
	uid, gid, err := d.gameUser(ctx)
	if err != nil {
		return Started{}, err
	}
	d.logf("starting the mock agent %s (%s); the game runs as %d:%d", d.agent, o.AgentImage, uid, gid)
	d.created = append(d.created, d.agent)
	ports := make([]string, len(o.Ports))
	for i, p := range o.Ports {
		ports[i] = strconv.Itoa(p.Number)
	}
	// The agent's own image (driver mode) reads the game's host and ports as in a slot; the mock agent ignores them.
	var launcherKey string
	if o.Bundle != "" {
		k := make([]byte, launcherKeyBytes)
		if _, err := rand.Read(k); err != nil {
			return Started{}, err
		}
		launcherKey = hex.EncodeToString(k)
	}
	args := []string{"create", "--name", d.agent, "--hostname", "agent", "--network", d.net, "--label", label,
		"-e", "GAME_HOST=" + d.game, "-e", "GAME_PORTS=" + strings.Join(ports, ","),
		"-e", "PORTS_PER_MATCH=" + strconv.Itoa(o.PortsPerMatch), "-v", d.vol + ":/game"}
	if launcherKey != "" {
		args = append(args, "-e", "LAUNCHER_KEY="+launcherKey)
	}
	args = append(args, o.AgentImage, "serve", "-slot", "slot-"+o.App, "-data", "/game",
		"-heartbeat-ms", strconv.FormatInt(o.Heartbeat.Milliseconds(), 10))
	if uid != 0 || gid != 0 { // .arena/ is the game's (plan P1.2 D16)
		args = append(args, "-game-uid", strconv.Itoa(uid), "-game-gid", strconv.Itoa(gid))
	}
	if o.Bundle != "" {
		args = append(args, "-bundle", bundleInAgent)
	}
	if _, err := d.docker(ctx, args...); err != nil {
		return Started{}, err
	}
	if o.Bundle != "" {
		if _, err := d.docker(ctx, "cp", o.Bundle, d.agent+":"+bundleInAgent); err != nil {
			return Started{}, err
		}
	}
	if _, err := d.docker(ctx, "start", d.agent); err != nil {
		return Started{}, err
	}
	d.remote = mockagent.NewRemote(mockagent.DockerExec(o.Docker, d.agent, o.AgentBinary, driverAddr))
	deadline := time.Now().Add(o.PortsWithin)
	for {
		_, err := d.remote.Observed(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return Started{}, fmt.Errorf("conformance: the mock agent did not start: %w", err)
		}
		if err := sleep(ctx, poll); err != nil {
			return Started{}, err
		}
	}
	d.logf("starting the game %s (%s)", d.game, o.Image)
	d.created = append(d.created, d.game)
	agentURL := fmt.Sprintf("http://%s:%d", d.agent, agentPort)
	args = []string{"run", "-d", "--name", d.game, "--hostname", "game", "--network", d.net, "--label", label,
		"-v", d.vol + ":/data", "-e", "FLUX_APP_NAME=" + o.App, "-e", "AGENT_URL=" + agentURL}
	if launcherKey != "" { // fleet gives the game's container the key the agent has in its secrets (arena plan P2.8 D9)
		args = append(args, "-e", "LAUNCHER_KEY="+launcherKey)
	}
	for _, e := range o.Env {
		args = append(args, "-e", e)
	}
	if _, err := d.docker(ctx, append(args, o.Image)...); err != nil {
		return Started{}, err
	}
	_, at, err := d.state(ctx)
	if err != nil {
		return Started{}, err
	}
	return Started{Agent: d.remote, At: at, GameHost: d.game, AgentURL: agentURL}, nil
}

// RestartAgent restarts the agent's container at once (`docker restart --time 0`) and waits until it answers again.
func (d *Docker) RestartAgent(ctx context.Context) error {
	if _, err := d.docker(ctx, "restart", "--time", "0", d.agent); err != nil {
		return err
	}
	d.remote.Close() // its connections went with the old process
	for deadline := time.Now().Add(d.o.PortsWithin); ; {
		if _, err := d.remote.Observed(ctx); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("conformance: the agent did not start again: %w", err)
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

// Close removes the containers, the network and the volume.
func (d *Docker) Close() {
	if d.o.Docker == "" { // never started
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupWithin)
	defer cancel()
	if d.remote != nil {
		d.remote.Close()
	}
	if len(d.created) > 0 {
		_, _ = d.docker(ctx, append([]string{"rm", "-f", "-v"}, d.created...)...)
	}
	_, _ = d.docker(ctx, "network", "rm", d.net)
	_, _ = d.docker(ctx, "volume", "rm", d.vol)
}

// Game is the game container's state.
func (d *Docker) Game(ctx context.Context) (GameState, error) {
	st, _, err := d.state(ctx)
	return st, err
}

// state is the game container's state and when it started.
func (d *Docker) state(ctx context.Context) (GameState, time.Time, error) {
	out, err := d.docker(ctx, "inspect", "-f", "{{.State.Running}} {{.State.ExitCode}} {{.State.StartedAt}}", d.game)
	if err != nil {
		return GameState{}, time.Time{}, err
	}
	f := strings.Fields(out)
	if len(f) != 3 {
		return GameState{}, time.Time{}, fmt.Errorf("docker inspect: %q", out)
	}
	code, err := strconv.Atoi(f[1])
	if err != nil {
		return GameState{}, time.Time{}, err
	}
	started, err := time.Parse(time.RFC3339Nano, f[2])
	return GameState{Known: true, Running: f[0] == "true", ExitCode: code}, started, err
}

// WaitExit waits until the game container stops or the deadline passes, and reads its exit code.
func (d *Docker) WaitExit(ctx context.Context, deadline time.Time) (Exit, error) {
	for {
		st, err := d.Game(ctx)
		if err != nil {
			return Exit{}, err
		}
		if !st.Running {
			return Exit{Exited: true, Clean: st.ExitCode == 0, Detail: fmt.Sprintf("exited with code %d", st.ExitCode)}, nil
		}
		if time.Now().After(deadline) {
			return Exit{}, nil
		}
		if err := sleep(ctx, poll); err != nil {
			return Exit{}, err
		}
	}
}

// Listening lists the sockets in the game's network namespace, from a sidecar of the agent image (it works for any
// image and for UDP), and returns the ports without a socket on every address for each of their protocols.
func (d *Docker) Listening(ctx context.Context) ([]Port, string, error) {
	out, err := d.docker(ctx, "run", "--rm", "--network", "container:"+d.game, "--entrypoint", d.o.AgentBinary,
		d.o.AgentImage, "listening")
	if err == nil {
		var socks []mockagent.Socket
		if err = json.Unmarshal([]byte(out), &socks); err == nil {
			d.socks = socks
		}
	}
	missing, detail := wildcard(d.o.Ports, d.socks)
	return missing, detail, err
}

// Unreachable: a port's TCP side must answer from the agent's container; a UDP port cannot be probed without the
// game's protocol, so its wildcard socket counts (the test client uses it).
func (d *Docker) Unreachable(ctx context.Context) []string {
	var problems []string
	for _, p := range d.o.Ports {
		tcp, udp := false, false
		for _, k := range d.socks {
			if k.Port == p.Number {
				tcp, udp = tcp || k.Proto == TCP, udp || (k.Proto == UDP && k.Wildcard())
			}
		}
		if p.Protocol != UDP && tcp {
			if err := d.remote.Probe(ctx, d.game, []int{p.Number}, d.o.ControlWithin); err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d does not answer from the agent's container: %v", d.game, p.Number, err))
			}
		}
		if (p.Protocol != UDP && !tcp) || (p.Protocol != TCP && !udp) {
			problems = append(problems, fmt.Sprintf("nothing reachable listens on %s", p))
		}
	}
	return problems
}

// GameLog is the game container's last 30 log lines.
func (d *Docker) GameLog(ctx context.Context) string {
	out, _ := d.docker(ctx, "logs", "--tail", "30", d.game)
	return out
}

// wildcard returns the ports without a socket on 0.0.0.0 or :: for each of their protocols, and a description of
// every port.
func wildcard(ports []Port, socks []mockagent.Socket) (missing []Port, detail string) {
	var parts []string
	for _, p := range ports {
		var wild, other []string
		for _, k := range socks {
			if k.Port != p.Number {
				continue
			}
			if k.Wildcard() {
				wild = appendNew(wild, k.Proto)
			} else {
				other = appendNew(other, k.Proto+" on "+k.IP)
			}
		}
		var lacking []string
		for _, proto := range []string{TCP, UDP} {
			if (p.Protocol == proto || p.Protocol == Both) && !slices.Contains(wild, proto) {
				lacking = append(lacking, proto)
			}
		}
		switch {
		case len(lacking) == 0:
			parts = append(parts, fmt.Sprintf("%s (%s)", p, strings.Join(wild, ", ")))
		case len(other) > 0:
			missing = append(missing, p)
			parts = append(parts, fmt.Sprintf("%s: no %s on 0.0.0.0, only %s", p, strings.Join(lacking, " or "), strings.Join(other, ", ")))
		default:
			missing = append(missing, p)
			parts = append(parts, fmt.Sprintf("%s: no %s listens", p, strings.Join(lacking, " or ")))
		}
	}
	return missing, strings.Join(parts, "; ")
}

func appendNew(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}
