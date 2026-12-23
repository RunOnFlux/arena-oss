package main

import (
	"slices"
	"testing"
)

// TestRuntimeDefaults (arena plan P2.8 D10): as server code the game serves every one of ARENA_PORTS and finds the
// volume above ARENA_DATA_DIR; as an image, its own ports and /data.
func TestRuntimeDefaults(t *testing.T) {
	for _, c := range []struct {
		env   map[string]string
		ports []int
		data  string
	}{
		{nil, ports, "/data"},
		{map[string]string{"ARENA_PORTS": "7001", "ARENA_DATA_DIR": "/data/home"}, []int{7001}, "/data"},
		{map[string]string{"ARENA_PORTS": "41234,41235", "ARENA_DATA_DIR": "/tmp/slot/game/home"}, []int{41234, 41235}, "/tmp/slot/game"},
		{map[string]string{"ARENA_PORTS": "x"}, ports, "/data"},
	} {
		p, d := runtimeDefaults(func(k string) string { return c.env[k] })
		if !slices.Equal(p, c.ports) || d != c.data {
			t.Errorf("%v: %v %s, want %v %s", c.env, p, d, c.ports, c.data)
		}
	}
}
