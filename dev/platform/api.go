package platform

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// refusal is an answer other than success: the platform's {code, message, requestId}.
type refusal struct {
	status        int
	code, message string
}

func (r *refusal) Error() string { return r.code + ": " + r.message }

func refuse(status int, code, format string, a ...any) *refusal {
	return &refusal{status, code, fmt.Sprintf(format, a...)}
}

func invalid(format string, a ...any) *refusal {
	return refuse(http.StatusBadRequest, "invalid_argument", format, a...)
}

func unauthenticated(format string, a ...any) *refusal {
	return refuse(http.StatusUnauthorized, "unauthenticated", format, a...)
}

// notPlayed refuses what only the platform plays.
func notPlayed(what string) *refusal {
	return refuse(http.StatusNotImplemented, "unimplemented", "arena dev plays no %s: try it on staging, with a release", what)
}

const (
	maxBody     = 1 << 20
	maxDeviceID = 256
	corsMaxAge  = "600"
	requestID   = "X-Request-Id"
)

// many ends the name of a query parameter that may come more than once.
const many = "[]"

// credential is a kind of Bearer value.
type credential string

const (
	clientKey credential = "client key"
	player    credential = "player token"
)

// caller is who makes a call: the player, or no one but the game with its client key.
type caller struct{ player string }

// operation is one call of the API.
type operation struct {
	takes []credential // none: the call proves its caller itself
	body  bool         // it reads a body; the others take none
	query []string     // the query parameters it reads; none for the others
	run   func(c caller, r *http.Request, body []byte) (any, *refusal)
}

func (p *Platform) routes() {
	p.mux = http.NewServeMux()
	for pattern, op := range map[string]operation{
		"POST /v1/auth/players/anonymous":                         {[]credential{clientKey}, true, nil, p.signIn},
		"POST /v1/auth/players/refresh":                           {[]credential{clientKey}, true, nil, p.refresh},
		"GET /v1/matchmaking/queues/{queue}/options":              {[]credential{clientKey, player}, false, nil, p.queueOptions},
		"POST /v1/matchmaking/tickets":                            {[]credential{player}, true, nil, p.createTicket},
		"GET /v1/matchmaking/tickets/{ticketId}":                  {[]credential{player}, false, nil, p.getTicket},
		"DELETE /v1/matchmaking/tickets/{ticketId}":               {[]credential{player}, false, nil, p.cancelTicket},
		"POST /v1/matchmaking/tickets/{ticketId}/votes":           {[]credential{player}, true, nil, p.vote},
		"GET /v1/players/{playerId}/saves":                        {[]credential{player}, false, nil, p.listSaves},
		"GET /v1/players/{playerId}/saves/{slot}":                 {[]credential{player}, false, nil, p.getSave},
		"PUT /v1/players/{playerId}/saves/{slot}":                 {[]credential{player}, true, nil, p.putSave},
		"DELETE /v1/players/{playerId}/saves/{slot}":              {[]credential{player}, false, []string{"expectedVersion", "overwrite"}, p.deleteSave},
		"GET /v1/players/{playerId}/kv":                           {[]credential{player}, false, []string{"prefix", "pageSize", "pageToken"}, p.listKeys},
		"GET /v1/players/{playerId}/kv/{key}":                     {[]credential{player}, false, nil, p.getKey},
		"PUT /v1/players/{playerId}/kv/{key}":                     {[]credential{player}, true, nil, p.setKey},
		"DELETE /v1/players/{playerId}/kv/{key}":                  {[]credential{player}, false, nil, p.deleteKey},
		"GET /v1/config":                                          {[]credential{clientKey, player}, false, []string{"version"}, p.getConfig},
		"PATCH /v1/players/{playerId}":                            {[]credential{player}, true, nil, p.updatePlayer},
		"GET /v1/players/{playerId}/matches":                      {[]credential{player}, false, []string{"pageSize", "pageToken"}, p.listPlayed},
		"GET /v1/leaderboards":                                    {[]credential{player}, false, nil, p.listBoards},
		"GET /v1/leaderboards/{board}/scores":                     {[]credential{player}, false, []string{"season", "pageSize", "pageToken"}, p.boardScores},
		"GET /v1/leaderboards/{board}/scores/{playerId}":          {[]credential{player}, false, nil, p.boardScore},
		"POST /v1/matches/{matchId}/voice":                        {nil, true, nil, p.joinVoice},
		"POST /v1/matches/{matchId}/voice/renew":                  {nil, true, nil, p.renewVoice},
		"POST /v1/leaderboards/{board}/scores/{playerId}":         {[]credential{player}, true, nil, p.submitScore},
		"GET /v1/lobbies":                                         {[]credential{player}, false, []string{"mode", "region", "filter" + many, "pageSize", "pageToken"}, p.listLobbies},
		"POST /v1/lobbies":                                        {[]credential{player}, true, nil, p.createLobby},
		"GET /v1/lobbies/{lobbyId}":                               {[]credential{player}, false, nil, p.getLobby},
		"POST /v1/lobbies/{lobbyId}/join":                         {[]credential{player}, true, nil, p.joinLobby},
		"POST /v1/lobbies/{lobbyId}/confirm":                      {[]credential{player}, true, nil, p.confirmLobbySeat},
		"POST /v1/lobbies/{lobbyId}/leave":                        {[]credential{player}, true, nil, p.leaveLobby},
		"POST /v1/lobbies/{lobbyId}/invites":                      {[]credential{player}, true, nil, p.inviteToLobby},
		"POST /v1/lobbies/{lobbyId}/heartbeat":                    {[]credential{player}, true, nil, p.heartbeatLobby},
		"POST /v1/lobbies/{lobbyId}/start":                        {[]credential{player}, true, nil, p.startLobby},
		"GET /v1/chat/channels":                                   {[]credential{player}, false, []string{"pageSize", "pageToken"}, p.listChannels},
		"POST /v1/chat/channels":                                  {[]credential{player}, true, nil, p.createChannel},
		"GET /v1/chat/channels/{channelId}":                       {[]credential{player}, false, nil, p.getChannel},
		"GET /v1/chat/channels/{channelId}/members":               {[]credential{player}, false, []string{"pageSize", "pageToken"}, p.listMembers},
		"POST /v1/chat/channels/{channelId}/members":              {[]credential{player}, true, nil, p.addMembers},
		"DELETE /v1/chat/channels/{channelId}/members/{playerId}": {[]credential{player}, false, nil, p.removeMember},
		"GET /v1/chat/channels/{channelId}/messages":              {[]credential{player}, false, []string{"afterSeq", "beforeSeq", "limit"}, p.listMessages},
		"POST /v1/chat/channels/{channelId}/messages":             {[]credential{player}, true, nil, p.sendMessage},
		"POST /v1/chat/reports":                                   {[]credential{player}, true, nil, p.reportMessage},
	} {
		p.mux.Handle(pattern, p.serve(op))
	}
	p.mux.HandleFunc("GET /v1/realtime", p.realtime)
}

// Handler answers the API's calls, under /v1/.
func (p *Platform) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set(requestID, newID("req"))
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		if o := r.Header.Get("Origin"); o != "" {
			h.Add("Vary", "Origin")
			if LocalOrigin(o) {
				h.Set("Access-Control-Allow-Origin", o)
				h.Set("Access-Control-Expose-Headers", requestID+", Retry-After")
			}
		}
		if r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != "" {
			p.preflight(w, r)
			return
		}
		if _, pattern := p.mux.Handler(r); pattern == "" || r.URL.Path != path.Clean(r.URL.Path) {
			answer(w, 0, nil, refuse(http.StatusNotFound, "not_found",
				"no such operation in arena dev, which answers only what a game's client calls to play: use staging for the others"))
			return
		}
		p.mux.ServeHTTP(w, r)
	})
}

// preflight answers a browser that asks whether a page may make a call.
func (p *Platform) preflight(w http.ResponseWriter, r *http.Request) {
	var may []string
	for _, m := range []string{http.MethodDelete, http.MethodGet, http.MethodPatch, http.MethodPost, http.MethodPut} {
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, pattern := p.mux.Handler(probe); pattern != "" {
			may = append(may, m)
		}
	}
	switch {
	case !slices.Contains(may, r.Header.Get("Access-Control-Request-Method")):
		answer(w, 0, nil, refuse(http.StatusNotFound, "not_found", "no such operation"))
	case !LocalOrigin(r.Header.Get("Origin")):
		answer(w, 0, nil, refuse(http.StatusForbidden, "permission_denied", "this origin may not call the API from a page"))
	default:
		h := w.Header()
		h.Set("Access-Control-Allow-Methods", strings.Join(may, ", "))
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		h.Set("Access-Control-Max-Age", corsMaxAge)
		w.WriteHeader(http.StatusNoContent)
	}
}

// serve checks a call as the platform does, in its order: the credential, then the body.
func (p *Platform) serve(op operation) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, no := p.authenticate(r, op)
		if no != nil {
			answer(w, 0, nil, no)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		body = []byte(strings.TrimSpace(string(body)))
		query := r.URL.Query()
		switch tooLarge := (*http.MaxBytesError)(nil); {
		case errors.As(err, &tooLarge):
			no = refuse(http.StatusRequestEntityTooLarge, "request_too_large", "the body is too large")
		case err != nil:
			no = invalid("the body could not be read")
		case !op.body && len(body) > 0:
			no = invalid("this operation takes no body")
		case len(query) > 0 && op.query == nil:
			no = invalid("this operation takes no query parameters")
		default:
			no = one(query, op.query)
		}
		if no != nil {
			answer(w, 0, nil, no)
			return
		}
		out, no := op.run(c, r, body)
		status := http.StatusOK
		if out == nil {
			status = http.StatusNoContent
		}
		answer(w, status, out, no)
	})
}

func answer(w http.ResponseWriter, status int, out any, no *refusal) {
	if no != nil {
		status = no.status
		out = map[string]string{"code": no.code, "message": no.message, "requestId": w.Header().Get(requestID)}
	}
	if out == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, out)
}

// authenticate reads the call's credential, of a kind the operation takes.
func (p *Platform) authenticate(r *http.Request, op operation) (caller, *refusal) {
	if len(op.takes) == 0 {
		return caller{}, nil
	}
	sent := r.Header.Values("Authorization")
	switch {
	case len(sent) == 0:
		return caller{}, unauthenticated("this operation needs a credential")
	case len(sent) > 1:
		return caller{}, unauthenticated("send one Authorization header")
	}
	scheme, v, ok := strings.Cut(sent[0], " ")
	v = strings.TrimSpace(v)
	if !ok || !strings.EqualFold(scheme, "Bearer") || v == "" || strings.ContainsAny(v, " \t") {
		return caller{}, unauthenticated("the Authorization header must be Bearer <credential>")
	}
	kind := credential("developer session")
	switch {
	case strings.HasPrefix(v, "sk_"):
		return caller{}, unauthenticated("arena dev has no server key: it answers a game's client. Try your backend on staging")
	case strings.HasPrefix(v, "ak_"):
		kind = "AI agent's token"
	case strings.HasPrefix(v, "ck_"):
		kind = clientKey
	case strings.Count(v, ".") == 2 && strings.HasPrefix(v, "eyJ"):
		kind = player
	}
	if !slices.Contains(op.takes, kind) {
		return caller{}, unauthenticated("this operation does not take a %s", kind)
	}
	if kind == clientKey {
		if v != p.sessions.clientKey {
			return caller{}, unauthenticated("not this computer's client key: read the one of arena dev at /arena.json")
		}
		return caller{}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.sessions.player(v, time.Now())
	if id == "" {
		return caller{}, unauthenticated("the player token is not valid")
	}
	return caller{player: id}, nil
}

// decode reads a body as strictly as the platform: exact names, and no others.
func decode(body []byte, into any) *refusal {
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, into, json.RejectUnknownMembers(true), jsontext.AllowDuplicateNames(false)); err != nil {
		return invalid("the body does not fit the operation: %v", err)
	}
	return nil
}

func (p *Platform) signIn(_ caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		DeviceID string `json:"deviceId"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if in.DeviceID == "" || len(in.DeviceID) > maxDeviceID {
		return nil, invalid("deviceId is 1 to %d bytes", maxDeviceID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]tokens{"tokens": p.sessions.device(in.DeviceID, time.Now())}, nil
}

func (p *Platform) refresh(_ caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		RefreshToken string `json:"refreshToken"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.sessions.refresh(in.RefreshToken, time.Now())
	if !ok {
		return nil, unauthenticated("the refresh token is unknown, used, revoked or expired")
	}
	return map[string]tokens{"tokens": t}, nil
}

// queueOptions is empty: a queue's options are set on the platform, and no queue is configured here.
func (p *Platform) queueOptions(caller, *http.Request, []byte) (any, *refusal) {
	return struct{}{}, nil
}

// LocalOrigin is whether a page's origin is on this computer: localhost or a name under it, on any port.
func LocalOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && LocalHost(u.Host)
}

// LocalHost is whether a Host is localhost or a name under it. A name of someone else's that was made to lead here (DNS
// rebinding) is neither.
func LocalHost(host string) bool {
	if h, port, err := net.SplitHostPort(host); err == nil {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
		host = h
	}
	host = strings.ToLower(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// LocalOnly passes on what comes from this computer's own pages and programs, and refuses the rest.
func LocalOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !LocalHost(r.Host) {
			answer(w, 0, nil, refuse(http.StatusForbidden, "permission_denied", "arena dev answers at http://localhost only, not at %q", r.Host))
			return
		}
		for _, o := range r.Header.Values("Origin") {
			if !LocalOrigin(o) {
				answer(w, 0, nil, refuse(http.StatusForbidden, "permission_denied",
					"arena dev answers pages at http://localhost and http://*.localhost only, not at %q", o))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
