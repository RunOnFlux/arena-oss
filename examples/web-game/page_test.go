package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPageServes (arena plan P2.G T13): the page, its script and arena.json from the flags, under its name before too; nothing else.
func TestPageServes(t *testing.T) {
	cfg := pageConfig{API: ":9000", ClientKey: "ck_test_secret", Queue: "default", Regions: []string{"eu", "na"}}
	srv := httptest.NewServer(pageHandler(cfg))
	defer srv.Close()
	get := func(path string) (int, string, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}

	code, typ, body := get("/")
	if code != http.StatusOK || !strings.HasPrefix(typ, "text/html") || !strings.Contains(body, `<canvas id="field"`) ||
		!strings.Contains(body, `<script type="module" src="game.js">`) {
		t.Errorf("/: %d %s %.200s", code, typ, body)
	}
	code, typ, body = get("/game.js")
	if code != http.StatusOK || !strings.Contains(typ, "javascript") {
		t.Errorf("/game.js: %d %s", code, typ)
	}
	// The calls and messages the page makes are the API's and the wire's; matchmaking goes through the Web SDK's
	// module, served beside it (arena plan P2.3 T06).
	for _, s := range []string{`"./sdk/auth.js"`, `"./sdk/net.js"`, `"./sdk/matchmaking.js"`, "createTicket", "queueOptions", "mm.vote(",
		`type: "input"`, `type: "ping"`, `"state"`, `"pong"`, `"ended"`, `"seat"`} {
		if !strings.Contains(body, s) {
			t.Errorf("game.js has no %s", s)
		}
	}
	code, typ, body = get("/sdk/matchmaking.js")
	if code != http.StatusOK || !strings.Contains(typ, "javascript") {
		t.Errorf("/sdk/matchmaking.js: %d %s", code, typ)
	}
	for _, s := range []string{"/v1/matchmaking/tickets", "/v1/matchmaking/queues/", "/votes", "TICKET_STATE_HOST_ASSIGNED", "export class Matchmaking"} {
		if !strings.Contains(body, s) {
			t.Errorf("the SDK's module has no %s", s)
		}
	}

	for path, has := range map[string][]string{"/sdk/auth.js": {`"/v1/auth/players/anonymous"`}, "/sdk/net.js": {"serverCertificateHashes", `type: "join"`}} {
		code, _, body = get(path)
		for _, s := range has {
			if code != http.StatusOK || !strings.Contains(body, s) {
				t.Errorf("%s: %d, has no %s", path, code, s)
			}
		}
	}

	for _, path := range []string{"/arena.json", "/config.json"} {
		code, typ, body = get(path)
		var got pageConfig
		if code != http.StatusOK || typ != "application/json" || json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("%s: %d %s %s", path, code, typ, body)
		}
		if got.API != cfg.API || got.ClientKey != cfg.ClientKey || got.Queue != cfg.Queue || strings.Join(got.Regions, ",") != "eu,na" {
			t.Errorf("%s %+v, want %+v", path, got, cfg)
		}
	}

	if code, _, _ := get("/missing.js"); code != http.StatusNotFound {
		t.Errorf("/missing.js: %d", code)
	}
	resp, err := http.Post(srv.URL+"/arena.json", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /arena.json: %d", resp.StatusCode)
	}
}
