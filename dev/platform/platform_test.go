package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/framework/slot"
	"github.com/runonflux/arena-oss/sdk/go/api"
	"github.com/runonflux/arena-oss/sdk/go/play"
)

// bed is a stand-in, its API and what it told.
type bed struct {
	t   *testing.T
	p   *Platform
	url string

	mu     sync.Mutex
	events []Event
}

func newBed(t *testing.T, c Config) *bed {
	t.Helper()
	b := &bed{t: t}
	c.On = func(e Event) {
		b.mu.Lock()
		b.events = append(b.events, e)
		b.mu.Unlock()
	}
	p, err := New(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(LocalOnly(p.Handler()))
	t.Cleanup(s.Close)
	b.p, b.url = p, strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
	return b
}

const testWait = 10 * time.Second

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(testWait); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", testWait, what)
		}
	}
}

// event waits for one that fits.
func (b *bed) event(what string, fits func(Event) bool) Event {
	b.t.Helper()
	var got Event
	until(b.t, what, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		i := slices.IndexFunc(b.events, fits)
		if i >= 0 {
			got = b.events[i]
		}
		return i >= 0
	})
	return got
}

// game is a server on our framework, without its network: tests ask it to let players in.
type game struct {
	*slot.Slot
	server *Server
	stop   func()
}

type quiet struct{}

func (quiet) Ended(string) {}

func (b *bed) game(c ServerConfig) *game {
	b.t.Helper()
	c.DataDir = b.t.TempDir()
	if c.Matches == 0 {
		c.Matches = 2
	}
	for i := range c.Matches * max(1, len(c.MatchPorts)) {
		c.Ports = append(c.Ports, 7001+i)
	}
	if c.Ways == nil {
		c.Ways = []Way{{"webtransport", "/play"}, {"ws", "/play"}}
	}
	s, err := b.p.Serve(c)
	if err != nil {
		b.t.Fatal(err)
	}
	agent := httptest.NewServer(s.Handler())
	g := &game{server: s, Slot: slot.NewPerMatch(slot.Options{AgentURL: agent.URL}, func(*slot.Match) slot.MatchHandler { return quiet{} })}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = g.Run(ctx) }()
	g.stop = sync.OnceFunc(func() { cancel(); <-done; s.Close("stopped"); agent.Close() })
	b.t.Cleanup(g.stop)
	return g
}

type guest struct {
	*api.Client
	id, token string
}

func (b *bed) guest(device string) guest {
	b.t.Helper()
	c := api.New(api.Options{URL: b.url, ClientKey: b.p.ClientKey(), DeviceID: device, Poll: 10 * time.Millisecond})
	me, err := c.SignIn(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	return guest{c, me.PlayerID, me.AccessToken}
}

func (b *bed) queue(g guest) *api.Ticket {
	b.t.Helper()
	t, err := g.CreateTicket(b.t.Context(), "default")
	if err != nil {
		b.t.Fatal(err)
	}
	return t
}

func (b *bed) wait(g guest, t *api.Ticket) *play.Assignment {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.t.Context(), testWait)
	defer cancel()
	t, err := g.Wait(ctx, t.TicketID, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return t.Assignment
}

// call makes a call as it is, and answers its status and body.
func (b *bed) call(method, path, credential, body string, header ...string) (int, map[string]any, http.Header) {
	b.t.Helper()
	r, _ := http.NewRequestWithContext(b.t.Context(), method, b.url+path, strings.NewReader(body))
	if credential != "" {
		r.Header.Set("Authorization", "Bearer "+credential)
	}
	for i := 0; i < len(header); i += 2 {
		if header[i] == "Host" {
			r.Host = header[i+1]
		}
		r.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		b.t.Fatalf("%s %s: %s", method, path, raw)
	}
	return resp.StatusCode, out, resp.Header
}

// A match's only port is game, and the server alone is told its protocol, as on the platform.
func TestOnePort(t *testing.T) {
	b := newBed(t, Config{Players: 1})
	g := b.game(ServerConfig{MatchPorts: []Port{{"query", "udp"}}})
	ann := b.guest("ann")
	a := b.wait(ann, b.queue(ann))
	if len(a.Ports) != 1 || a.Ports[0].Name != "game" || a.Ports[0].Protocol != "" {
		t.Errorf("the player is told %+v", a.Ports)
	}
	m, err := g.Join(t.Context(), a.MatchID, ann.id, a.Seat(ann.id))
	if err != nil {
		t.Fatal(err)
	}
	if ps := m.Ports; ps == nil || len(*ps) != 1 || (*ps)[0].Name != "game" || (*ps)[0].Protocol != "udp" {
		t.Errorf("the server is told %+v", ps)
	}
}

// A match from sign-in to result, with the seats checked as on a slot: another player's and another match's are refused.
func TestMatch(t *testing.T) {
	b := newBed(t, Config{})
	g := b.game(ServerConfig{})
	var as []*play.Assignment
	var who []guest
	for _, name := range []string{"ann", "bob", "cy", "di"} {
		who = append(who, b.guest(name))
	}
	for i := 0; i < len(who); i += 2 {
		one, two := b.queue(who[i]), b.queue(who[i+1])
		as = append(as, b.wait(who[i], one), b.wait(who[i+1], two))
	}
	if as[0].MatchID != as[1].MatchID || as[2].MatchID != as[3].MatchID || as[0].MatchID == as[2].MatchID {
		t.Fatal("four players are not in two matches")
	}
	if as[0].Transports[0].URL == as[2].Transports[0].URL {
		t.Error("two matches at once have one port")
	}
	ctx := t.Context()
	seat := func(i int) string { return as[i].Seat(who[i].id) }
	m, err := g.Join(ctx, as[0].MatchID, who[0].id, seat(0))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		match, player, seat, want string
	}{
		"another player's seat":  {as[0].MatchID, who[1].id, seat(0), "wrong_player"},
		"another match's seat":   {as[0].MatchID, who[2].id, seat(2), "wrong_match"},
		"a seat that is made up": {as[0].MatchID, who[1].id, seat(1)[:len(seat(1))-8] + "AAAAAAAA", "bad_signature"},
	} {
		if _, err := g.Join(ctx, c.match, c.player, c.seat); slot.Reason(err) != c.want {
			t.Errorf("%s: %v, not %s", name, err, c.want)
		}
	}
	m.End("won", map[string]any{"winner": who[0].id})
	e := b.event("the match's end", func(e Event) bool { return e.Type == Ended })
	if e.MatchID != as[0].MatchID || e.Bad || e.Reason != "won" || e.Results["winner"] != who[0].id {
		t.Errorf("the end: %+v", e)
	}
	b.event("the refused seat", func(e Event) bool { return e.Type == Turned && e.Reason == "wrong_player" })
}

// The JSON of a ticket is the platform's.
func TestTicketFields(t *testing.T) {
	b := newBed(t, Config{Players: 1, LateJoin: true})
	b.game(ServerConfig{MatchPorts: []Port{{"game", "both"}, {"query", "udp"}}})
	ann := b.guest("ann")
	token := ann.token
	body := fmt.Sprintf(`{"queue":"duel","players":[{"playerId":%q,"attrs":{"skin":"red"},"latenciesMs":{"eu":20},"options":{"mode":{"values":["race","tag"]}}}]}`, ann.id)
	status, out, _ := b.call("POST", "/v1/matchmaking/tickets", token, body)
	ticket, _ := out["ticket"].(map[string]any)
	if status != http.StatusOK || ticket["state"] != "TICKET_STATE_SEARCHING" {
		t.Fatalf("%d %v", status, out)
	}
	keys := func(m map[string]any) string {
		var k []string
		for name := range m {
			k = append(k, name)
		}
		slices.Sort(k)
		return strings.Join(k, " ")
	}
	if got := keys(ticket); got != "createdAt env players projectId queue state ticketId updatedAt" {
		t.Errorf("a waiting ticket has %s", got)
	}
	id := ticket["ticketId"].(string)
	until(t, "the match", func() bool {
		_, out, _ = b.call("GET", "/v1/matchmaking/tickets/"+id, token, "")
		ticket = out["ticket"].(map[string]any)
		return ticket["state"] == "TICKET_STATE_HOST_ASSIGNED"
	})
	if got := keys(ticket); got != "assignment createdAt env matchId options players projectId queue state ticketId updatedAt" {
		t.Errorf("an assigned ticket has %s", got)
	}
	a := ticket["assignment"].(map[string]any)
	if got := keys(a); got != "expiresAt matchId ports region seats slotId transports" {
		t.Errorf("an assignment has %s", got)
	}
	ports := a["ports"].([]any)
	if got := keys(ports[0].(map[string]any)); len(ports) != 2 || got != "containerPort host name port protocol transports" {
		t.Errorf("a port has %s", got)
	}
	if ways := ports[1].(map[string]any)["transports"].([]any); len(ways) != 1 || ways[0].(map[string]any)["type"] != "webtransport" {
		t.Errorf("a port with UDP alone serves %v", ways)
	}
	wt := a["transports"].([]any)[0].(map[string]any)
	if len(wt["certSha256"].(string)) != 64 || wt["url"] != "https://127.0.0.1:7001/play" {
		t.Errorf("webtransport: %v", wt)
	}
	for _, m := range []struct{ got, want string }{{id, "tkt"}, {ticket["matchId"].(string), "m"}, {ann.id, "p"}, {a["slotId"].(string), "slot"}, {ticket["projectId"].(string), "prj"}} {
		if !regexp.MustCompile("^" + m.want + "_[0-9A-HJKMNP-TV-Z]{26}$").MatchString(m.got) {
			t.Errorf("%s is no %s_ ID", m.got, m.want)
		}
	}
	if o := ticket["options"].(map[string]any); o["mode"] != "race" {
		t.Errorf("options: %v", o)
	}
}

func TestLateJoin(t *testing.T) {
	b := newBed(t, Config{LateJoin: true, MaxPlayers: 3})
	g := b.game(ServerConfig{Matches: 1})
	ann, bob, cy, di := b.guest("ann"), b.guest("bob"), b.guest("cy"), b.guest("di")
	one, two := b.queue(ann), b.queue(bob)
	a := b.wait(ann, one)
	b.wait(bob, two)
	late := b.wait(cy, b.queue(cy))
	if late.MatchID != a.MatchID {
		t.Fatal("a late player got another match")
	}
	if _, err := g.Join(t.Context(), late.MatchID, cy.id, late.Seat(cy.id)); err != nil {
		t.Errorf("the late player's seat: %v", err)
	}
	b.event("the late join", func(e Event) bool { return e.How == lateJoin && e.Players[0] == cy.id })
	full := b.queue(di)
	time.Sleep(4 * tickEvery)
	if now, _ := di.Ticket(t.Context(), full.TicketID); now.State != searching {
		t.Errorf("a fourth player of three at most: %s", now.State)
	}
}

func TestNoLateJoin(t *testing.T) {
	b := newBed(t, Config{Players: 1, MaxPlayers: 0})
	b.game(ServerConfig{Matches: 2})
	ann, bob := b.guest("ann"), b.guest("bob")
	if b.wait(ann, b.queue(ann)).MatchID == b.wait(bob, b.queue(bob)).MatchID {
		t.Error("a player joined a full match")
	}
}

// A player who left comes back to their own seat, though the match is full.
func TestRejoin(t *testing.T) {
	b := newBed(t, Config{})
	g := b.game(ServerConfig{})
	ann, bob := b.guest("ann"), b.guest("bob")
	one, two := b.queue(ann), b.queue(bob)
	a := b.wait(ann, one)
	b.wait(bob, two)
	m, err := g.Join(t.Context(), a.MatchID, ann.id, a.Seat(ann.id))
	if err != nil {
		t.Fatal(err)
	}
	m.Leave(ann.id, "")
	b.event("the leaving", func(e Event) bool { return e.Type == Left && e.Players[0] == ann.id })
	again := b.queue(ann)
	if again.State != api.StateHostAssigned || again.Assignment.MatchID != a.MatchID {
		t.Fatalf("the player who came back: %s", again.State)
	}
	until(t, "the seat again", func() bool {
		_, err := g.Join(t.Context(), a.MatchID, ann.id, again.Assignment.Seat(ann.id))
		return err == nil
	})
}

func TestStartsShort(t *testing.T) {
	b := newBed(t, Config{Players: 4, MinPlayers: 2, StartAfter: 300 * time.Millisecond})
	b.game(ServerConfig{})
	ann, bob := b.guest("ann"), b.guest("bob")
	began := time.Now()
	one, two := b.queue(ann), b.queue(bob)
	if b.wait(ann, one).MatchID != b.wait(bob, two).MatchID {
		t.Error("two matches")
	}
	if took := time.Since(began); took < 300*time.Millisecond {
		t.Errorf("two of four started after %s", took)
	}
}

func TestCancelAndExpiry(t *testing.T) {
	b := newBed(t, Config{TicketTTL: 300 * time.Millisecond})
	b.game(ServerConfig{})
	ann, bob := b.guest("ann"), b.guest("bob")
	ctx, cancel := context.WithTimeout(t.Context(), testWait)
	defer cancel()
	first := b.queue(ann)
	if _, err := ann.CreateTicket(ctx, "default"); code(err) != "tickets_max_per_player" {
		t.Errorf("a second ticket: %v", err)
	}
	for range 2 { // again is no error
		if err := ann.CancelTicket(ctx, first.TicketID); err != nil {
			t.Fatal(err)
		}
	}
	second := b.queue(bob)
	if _, err := ann.Ticket(ctx, second.TicketID); code(err) != "not_found" {
		t.Errorf("another's ticket: %v", err)
	}
	if _, err := bob.Wait(ctx, second.TicketID, nil); code(err) != "expired" {
		t.Errorf("a ticket no one joined: %v", err)
	}
	if err := bob.CancelTicket(ctx, second.TicketID); code(err) != "failed_precondition" {
		t.Errorf("cancelling a failed ticket: %v", err)
	}
	if now, _ := ann.Ticket(ctx, first.TicketID); now.State != api.StateCancelled || now.Assignment != nil {
		t.Errorf("the cancelled ticket is %s", now.State)
	}
}

func code(err error) string {
	if e, ok := err.(*api.Error); ok { //nolint:errorlint // the client's own
		return e.Code
	}
	return fmt.Sprint(err)
}

// Without a server a match waits, and says why; the server that comes takes it.
func TestNoServer(t *testing.T) {
	b := newBed(t, Config{Players: 1})
	ann := b.guest("ann")
	ticket := b.queue(ann)
	token := ann.token
	until(t, "the reason", func() bool {
		_, out, _ := b.call("GET", "/v1/matchmaking/tickets/"+ticket.TicketID, token, "")
		now := out["ticket"].(map[string]any)
		return now["reason"] == "no_ready_server" && now["requeued"] == true && now["state"] == "TICKET_STATE_SEARCHING"
	})
	g := b.game(ServerConfig{})
	a := b.wait(ann, ticket)
	g.server.Drain("replaced")
	g.stop()
	if e := b.event("the end with its server", func(e Event) bool { return e.Type == Ended && e.MatchID == a.MatchID }); !e.Bad || e.Reason != "replaced" {
		t.Errorf("a match whose server was stopped: %+v", e)
	}
	b.game(ServerConfig{})
	if b.wait(ann, b.queue(ann)).MatchID == a.MatchID {
		t.Error("the match of the server before goes on")
	}
}

// A server that takes a match and does not confirm it is told as broken, and its players wait on.
func TestUnconfirmed(t *testing.T) {
	b := newBed(t, Config{Players: 1, ConfirmWait: 200 * time.Millisecond})
	s, err := b.p.Serve(ServerConfig{DataDir: t.TempDir(), Ports: []int{7001}, Matches: 1})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(w, r)
		if w.Code >= http.StatusBadRequest {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	post("/v1/hello", `{"contract":"1.0","level":1}`)
	post("/v1/ready", `{}`)
	ann := b.guest("ann")
	ticket := b.queue(ann)
	select {
	case why := <-s.Broken():
		if !strings.Contains(why, "did not confirm") {
			t.Error(why)
		}
	case <-time.After(testWait):
		t.Fatal("a match no server confirmed is not told")
	}
	if now, _ := ann.Ticket(t.Context(), ticket.TicketID); now.State != searching {
		t.Errorf("its player's ticket is %s", now.State)
	}
}

func TestSessions(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	b := newBed(t, Config{Key: key})
	in := func(b *bed, path, body string) (int, map[string]any) {
		status, out, _ := b.call("POST", "/v1/auth/players/"+path, b.p.ClientKey(), body)
		tokens, _ := out["tokens"].(map[string]any)
		return status, tokens
	}
	_, one := in(b, "anonymous", `{"deviceId":"d"}`)
	_, two := in(b, "anonymous", `{"deviceId":"d"}`)
	if one["newPlayer"] != true || two["newPlayer"] != nil || one["playerId"] != two["playerId"] {
		t.Errorf("one device: %v, %v", one, two)
	}
	refresh := func(b *bed, from map[string]any) (int, map[string]any) {
		return in(b, "refresh", fmt.Sprintf(`{"refreshToken":%q}`, from["refreshToken"]))
	}
	status, next := refresh(b, one)
	if status != http.StatusOK || next["playerId"] != one["playerId"] {
		t.Fatalf("a refresh: %d %v", status, next)
	}
	if status, _ := refresh(b, one); status != http.StatusUnauthorized {
		t.Errorf("a refresh token used twice: %d", status)
	}
	if status, _ := refresh(b, next); status != http.StatusUnauthorized {
		t.Errorf("a session whose old token came again: %d", status)
	}
	// The next run on this computer knows the session; another computer's does not.
	if status, _ := refresh(newBed(t, Config{Key: key}), two); status != http.StatusOK {
		t.Errorf("a session of the run before: %d", status)
	}
	if status, _, _ := newBed(t, Config{}).call("GET", "/v1/matchmaking/tickets/tkt_1", two["accessToken"].(string), ""); status != http.StatusUnauthorized {
		t.Errorf("another computer's session: %d", status)
	}
}

// Every refusal has the platform's status and code.
func TestRefusals(t *testing.T) {
	b := newBed(t, Config{})
	ann := b.guest("ann")
	token := ann.token
	mine := b.queue(ann)
	key := b.p.ClientKey()
	const tickets = "/v1/matchmaking/tickets"
	players := fmt.Sprintf(`{"queue":"q","players":[{"playerId":%q}`, ann.id)
	for _, c := range []struct {
		name, method, path, credential, body string
		status                               int
		code                                 string
	}{
		{"no credential", "GET", tickets + "/x", "", "", 401, "unauthenticated"},
		{"a client key for a ticket", "POST", tickets, key, `{`, 401, "unauthenticated"},
		{"a token to sign in", "POST", "/v1/auth/players/anonymous", token, `{"deviceId":"d"}`, 401, "unauthenticated"},
		{"another client key", "POST", "/v1/auth/players/anonymous", "ck_other", `{"deviceId":"d"}`, 401, "unauthenticated"},
		{"a server key", "POST", tickets, "sk_x", `{}`, 401, "unauthenticated"},
		{"no device", "POST", "/v1/auth/players/anonymous", key, `{}`, 400, "invalid_argument"},
		{"a long device", "POST", "/v1/auth/players/anonymous", key, `{"deviceId":"` + strings.Repeat("d", 257) + `"}`, 400, "invalid_argument"},
		{"a field unknown", "POST", tickets, token, players + `],"team":1}`, 400, "invalid_argument"},
		{"no JSON", "POST", tickets, token, `{`, 400, "invalid_argument"},
		{"no queue", "POST", tickets, token, `{"players":[{"playerId":"p"}]}`, 400, "invalid_argument"},
		{"no players", "POST", tickets, token, `{"queue":"q"}`, 400, "invalid_argument"},
		{"a player twice", "POST", tickets, token, players + `,{"playerId":"` + ann.id + `"}]}`, 400, "invalid_argument"},
		{"another player", "POST", tickets, token, `{"queue":"q","players":[{"playerId":"p_other"}]}`, 403, "permission_denied"},
		{"a party", "POST", tickets, token, players + `,{"playerId":"p_other"}]}`, 501, "unimplemented"},
		{"no value", "POST", tickets, token, `{"queue":"q","players":[{"playerId":"` + ann.id + `","options":{"mode":{"values":[]}}}]}`, 400, "option_not_allowed"},
		{"a body to read", "GET", tickets + "/" + mine.TicketID, token, `{}`, 400, "invalid_argument"},
		{"a query", "GET", tickets + "/" + mine.TicketID + "?a=1", token, "", 400, "invalid_argument"},
		{"a ticket unknown", "DELETE", tickets + "/tkt_x", token, "", 404, "not_found"},
		{"a vote", "POST", tickets + "/" + mine.TicketID + "/votes", token, `{"option":"map","value":"a"}`, 400, "vote_closed"},
		{"another call", "GET", "/v1/games", token, "", 404, "not_found"},
		{"another method", "PUT", tickets, token, "", 404, "not_found"},
		{"a large body", "POST", tickets, token, strings.Repeat(" ", maxBody+1), 413, "request_too_large"},
	} {
		status, out, h := b.call(c.method, c.path, c.credential, c.body)
		if status != c.status || out["code"] != c.code || out["message"] == "" || out["requestId"] != h.Get("X-Request-Id") {
			t.Errorf("%s: %d %v, not %d %s", c.name, status, out, c.status, c.code)
		}
	}
	if status, out, _ := b.call("GET", "/v1/matchmaking/queues/q/options", key, ""); status != http.StatusOK || len(out) != 0 {
		t.Errorf("a queue's options: %d %v", status, out)
	}
}

// Pages and names of other places are refused, and those of this computer may call from a page.
func TestLocalOnly(t *testing.T) {
	b := newBed(t, Config{})
	const path = "/v1/auth/players/anonymous"
	for _, c := range []struct {
		host, origin string
		status       int
	}{
		{"localhost:1", "", 200}, {"p1.localhost:8787", "http://p1.localhost:8787", 200}, {"LOCALHOST", "http://localhost:3000", 200},
		{"rebound.example", "", 403}, {"127.0.0.1:8787", "", 403}, {"localhost.example", "", 403}, {"notlocalhost", "", 403},
		{"localhost", "https://evil.example", 403}, {"localhost", "null", 403}, {"localhost", "http://localhost.evil.example", 403},
	} {
		header := []string{"Host", c.host}
		if c.origin != "" {
			header = append(header, "Origin", c.origin)
		}
		status, _, h := b.call("POST", path, b.p.ClientKey(), `{"deviceId":"d"}`, header...)
		allowed := ""
		if c.status == http.StatusOK {
			allowed = c.origin
		}
		if status != c.status || h.Get("Access-Control-Allow-Origin") != allowed {
			t.Errorf("host %s, origin %s: %d, allows %q", c.host, c.origin, status, h.Get("Access-Control-Allow-Origin"))
		}
	}
	status, _, h := b.call("OPTIONS", "/v1/matchmaking/tickets/tkt_1", "", "", "Origin", "http://p1.localhost", "Access-Control-Request-Method", "DELETE")
	if status != http.StatusNoContent || h.Get("Access-Control-Allow-Methods") != "DELETE, GET" || h.Get("Access-Control-Allow-Headers") != "Authorization, Content-Type" {
		t.Errorf("preflight: %d %v", status, h)
	}
}
