package slot

import (
	"path/filepath"
	"testing"
)

func TestEnv(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	image := EnvFrom(get(map[string]string{"AGENT_URL": "http://a"}))
	if image.AgentURL != "http://a" || image.Volume != "/data" || image.Port(7001) != 7001 {
		t.Errorf("in an image: %+v", image)
	}
	runtime := EnvFrom(get(map[string]string{"ARENA_PORTS": "30001,30002", "ARENA_DATA_DIR": "/vol/home"}))
	if runtime.Volume != filepath.FromSlash("/vol") || runtime.Port(7001) != 30001 {
		t.Errorf("on a runtime: %+v", runtime)
	}
}
