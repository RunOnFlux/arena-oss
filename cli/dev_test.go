package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/dev"
	"github.com/runonflux/arena-oss/dev/platform"
)

func TestDevFlags(t *testing.T) {
	var got dev.Options
	devRun = func(_ context.Context, o dev.Options) (bool, error) { got = o; return true, nil }
	defer func() { devRun = dev.Run }()
	try := func(args string) (int, string) {
		var stderr bytes.Buffer
		return run(t.Context(), append([]string{"dev"}, strings.Fields(args)...), io.Discard, &stderr), stderr.String()
	}
	if code, said := try("--players 4 game --min-players 2 --start-after 5s --transport tcp-tls --match-port tcp --match-port udp:query"); code != 0 {
		t.Fatal(said)
	}
	m := got.Matchmaking
	if got.Dir != "game" || m.Players != 4 || m.MinPlayers != 2 || m.StartAfter != 5*time.Second || got.Port != dev.DefaultPort ||
		!slices.Equal(got.Ways, []platform.Way{{Type: "tcp-tls"}}) ||
		!slices.Equal(got.MatchPorts, []platform.Port{{Name: "game", Protocol: "tcp"}, {Name: "query", Protocol: "udp"}}) {
		t.Errorf("%+v", got)
	}
	for _, args := range []string{"a b", "--players 0", "--min-players 3", "--start-after 5s", "--max-players 4", "--late-join --max-players 1",
		"--bots 2", "--bot-cmd x", "--transport ws:play", "--transport smtp", "--transport udp:/x", "--match-port 7001", "--max-match 0s",
		"--exit-after -1"} {
		if code, said := try(args); code != 2 || !strings.Contains(said, "usage: arena dev") {
			t.Errorf("%s: %d %s", args, code, said)
		}
	}
}

// The sample games with two bots, from their folder to a result, as an agent that has no browser runs them.
func TestDevPlaysCoins(t *testing.T)  { playsWithBots(t, "../examples/coins") }
func TestDevPlaysPlanes(t *testing.T) { playsWithBots(t, "../examples/planes") }

func playsWithBots(t *testing.T, game string) {
	builds, _, err := goCmd(t.Context(), ".", "0", "env", "GOCACHE") // what was compiled stays where it is
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", strings.TrimSpace(string(builds)))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var out bytes.Buffer
	code := run(t.Context(), []string{"dev", game, "--port", "0", "--json", "--exit-after", "1", "--timeout", "3m", "--bots", "2",
		"--bot-cmd", "go run ./bot"}, &out, t.Output())
	if code != 0 {
		t.Errorf("exit code %d", code)
	}
	var kinds []string
	var end dev.Event
	for d := json.NewDecoder(&out); ; {
		var e dev.Event
		if err := d.Decode(&e); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("a line that is no event: %v", err)
		}
		if !slices.Contains(kinds, e.Event) {
			kinds = append(kinds, e.Event)
		}
		if e.Event == platform.Ended {
			end = e
		}
	}
	if got := strings.Join(kinds, " "); got != "page built running formed joined ended" {
		t.Errorf("events: %s", got)
	}
	if end.Reason != "won" || end.OK == nil || !*end.OK || end.Results["winner"] == "" {
		t.Errorf("the end: %+v", end)
	}
}
