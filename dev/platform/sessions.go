package platform

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// sessions signs guests in. A session proves itself by its signature and none is stored, so a tab that is still open when
// arena dev starts again goes on with the one it keeps. The same device is always the same player.
type sessions struct {
	key       []byte
	clientKey string
	project   string
	known     map[string]bool // players seen in this run
	used      map[string]bool // refresh tokens used, by their signature
	revoked   map[string]bool // chains ended because one of their tokens came twice
}

func newSessions(key []byte) sessions {
	s := sessions{key: key, known: map[string]bool{}, used: map[string]bool{}, revoked: map[string]bool{}}
	s.clientKey, s.project = s.id("ck", "client key"), s.id("prj", "project")
	return s
}

func (s *sessions) mac(what string) []byte {
	h := hmac.New(sha256.New, s.key)
	_, _ = h.Write([]byte(what))
	return h.Sum(nil)
}

// id is the ID that what always has.
func (s *sessions) id(prefix, what string) string {
	return idText(prefix, [16]byte(s.mac(prefix + " " + what)[:16]))
}

// tokens are a player's session, as the API answers it.
type tokens struct {
	PlayerID              string    `json:"playerId"`
	AccessToken           string    `json:"accessToken"`
	AccessTokenExpiresAt  time.Time `json:"accessTokenExpiresAt"`
	RefreshToken          string    `json:"refreshToken"`
	RefreshTokenExpiresAt time.Time `json:"refreshTokenExpiresAt"`
	NewPlayer             bool      `json:"newPlayer,omitzero"`
}

// accessClaims are the claims of an access token, the platform's.
type accessClaims struct {
	Player  string `json:"sub"`
	Project string `json:"prj"`
	Env     string `json:"env"`
	Issued  int64  `json:"iat"`
	Expires int64  `json:"exp"`
}

type refreshClaims struct {
	Player  string `json:"sub"`
	Chain   string `json:"chain"`
	Expires int64  `json:"exp"`
	Nonce   []byte `json:"nonce"`
}

var b64 = base64.RawURLEncoding

// jwtHeader is every access token's.
var jwtHeader = b64.EncodeToString([]byte(`{"alg":"HS256","typ":"at+jwt","kid":"arena-dev"}`))

// sign is head.claims.signature.
func (s *sessions) sign(head string, claims any) string {
	b, _ := json.Marshal(claims) // plain structs
	body := head + "." + b64.EncodeToString(b)
	return body + "." + b64.EncodeToString(s.mac(body))
}

// read checks a token's signature and reads its claims.
func (s *sessions) read(token, head string, claims any) bool {
	at := strings.LastIndexByte(token, '.')
	if at < 0 {
		return false
	}
	sig, err := b64.DecodeString(token[at+1:])
	h, body, ok := strings.Cut(token[:at], ".")
	if err != nil || !ok || h != head || !hmac.Equal(sig, s.mac(token[:at])) {
		return false
	}
	b, err := b64.DecodeString(body)
	return err == nil && json.Unmarshal(b, claims) == nil
}

func (s *sessions) issue(player, chain string, now time.Time) tokens {
	t := tokens{PlayerID: player, AccessTokenExpiresAt: now.Add(accessTTL).UTC().Truncate(time.Second),
		RefreshTokenExpiresAt: now.Add(refreshTTL).UTC().Truncate(time.Second), NewPlayer: !s.known[player]}
	s.known[player] = true
	t.AccessToken = s.sign(jwtHeader, accessClaims{Player: player, Project: s.project, Env: Env, Issued: now.Unix(), Expires: t.AccessTokenExpiresAt.Unix()})
	nonce := make([]byte, 16) //nolint:mnd // enough never to come twice
	_, _ = rand.Read(nonce)
	t.RefreshToken = s.sign("rt", refreshClaims{Player: player, Chain: chain, Expires: t.RefreshTokenExpiresAt.Unix(), Nonce: nonce})
	return t
}

// device signs a device's guest in.
func (s *sessions) device(id string, now time.Time) tokens {
	return s.issue(s.id("p", id), newID("chain"), now)
}

// refresh trades a refresh token for new tokens, once: one that comes again ends every session made from it.
func (s *sessions) refresh(token string, now time.Time) (tokens, bool) {
	var c refreshClaims
	if !s.read(token, "rt", &c) || s.revoked[c.Chain] || now.Unix() >= c.Expires {
		return tokens{}, false
	}
	if s.used[token] {
		s.revoked[c.Chain] = true
		return tokens{}, false
	}
	s.used[token] = true
	s.known[c.Player] = true // it was, when the session began
	return s.issue(c.Player, c.Chain, now), true
}

// player is who an access token is, or "".
func (s *sessions) player(token string, now time.Time) string {
	id, _ := s.playerUntil(token, now)
	return id
}

// playerUntil is player, and when the token ends.
func (s *sessions) playerUntil(token string, now time.Time) (string, time.Time) {
	var c accessClaims
	if !s.read(token, jwtHeader, &c) || c.Project != s.project || now.Unix() >= c.Expires {
		return "", time.Time{}
	}
	return c.Player, time.Unix(c.Expires, 0).UTC()
}
