package main

import (
	"strings"
	"testing"
)

// TestLauncherAPI/no-key, the launcher's part: without a valid key or the agent's address, the launcher makes no
// client, so it never asks for a desired state and runs no code.
func TestLauncherClient(t *testing.T) {
	key := strings.Repeat("ab", 32)
	for name, env := range map[string]map[string]string{
		"no key":    {"AGENT_URL": "http://agent:7070"},
		"short key": {"AGENT_URL": "http://agent:7070", "LAUNCHER_KEY": "abcd"},
		"not hex":   {"AGENT_URL": "http://agent:7070", "LAUNCHER_KEY": strings.Repeat("zz", 32)},
		"no agent":  {"LAUNCHER_KEY": key},
	} {
		if c, err := client(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s: a client %+v", name, c)
		}
	}
	c, err := client(func(k string) string {
		return map[string]string{"AGENT_URL": "http://agent:7070", "LAUNCHER_KEY": key, "FLUX_APP_NAME": "g"}[k]
	})
	if err != nil || c.URL != "http://agent:7070" || c.Key != key || c.AppName != "g" {
		t.Fatalf("%+v %v", c, err)
	}
}
