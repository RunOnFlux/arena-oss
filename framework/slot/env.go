package slot

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Environment is where the process runs, as FluxArena tells it.
type Environment struct {
	// AgentURL is the agent's address (AGENT_URL).
	AgentURL string
	// Volume is the game's volume: the agent writes .arena/ there. /data, unless a FluxArena runtime says otherwise.
	Volume string
	ports  []int
}

// Env reads the environment, in an image of the game's own and on a FluxArena runtime (arena plan P2.8 D10) alike.
func Env() Environment { return EnvFrom(os.Getenv) }

// EnvFrom reads the environment from get, for a test that runs several servers.
func EnvFrom(get func(string) string) Environment {
	e := Environment{AgentURL: get("AGENT_URL"), Volume: "/data"}
	if dir := get("ARENA_DATA_DIR"); dir != "" {
		e.Volume = filepath.Dir(dir) // <volume>/home
	}
	for p := range strings.SplitSeq(get("ARENA_PORTS"), ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			e.ports = append(e.ports, n)
		}
	}
	return e
}

// Port is the first port a runtime gives the game, or own in an image, whose build declares it.
func (e Environment) Port(own int) int {
	if len(e.ports) > 0 {
		return e.ports[0]
	}
	return own
}

// Ports are all the ports a runtime gives the game, or own in an image: one for each match it holds at once.
func (e Environment) Ports(own ...int) []int {
	if len(e.ports) > 0 {
		return slices.Clone(e.ports)
	}
	return own
}
