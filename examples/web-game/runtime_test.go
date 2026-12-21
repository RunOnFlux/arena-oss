package main

import "testing"

// TestRuntimeDefaults (arena plan P2.8 D10): as server code the game serves the first of ARENA_PORTS and finds the
// volume above ARENA_DATA_DIR; as an image, its own port and /data.
func TestRuntimeDefaults(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		port int
		data string
	}{
		{nil, port, data},
		{map[string]string{"ARENA_PORTS": "7001", "ARENA_DATA_DIR": "/data/home"}, 7001, "/data"},
		{map[string]string{"ARENA_PORTS": "41234,41235", "ARENA_DATA_DIR": "/tmp/slot/game/home"}, 41234, "/tmp/slot/game"},
		{map[string]string{"ARENA_PORTS": "x"}, port, data},
	} {
		p, d := runtimeDefaults(func(k string) string { return c.env[k] })
		if p != c.port || d != c.data {
			t.Errorf("%v: %d %s, want %d %s", c.env, p, d, c.port, c.data)
		}
	}
}
