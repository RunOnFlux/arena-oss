package platform

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The platform's limits on leaderboards, match history and names, at the values a game starts with (docs/web-sdk.md).
const (
	boardNameMax   = 64
	boardPage      = 50
	boardAround    = 5
	matchesPage    = 50
	playerNameMax  = 32
	maxScore       = 1 << 53
	day            = 24 * time.Hour
	week           = 7 * day
	boardNameChars = "abcdefghijklmnopqrstuvwxyz0123456789-_"
)

// Board is a leaderboard, as a studio makes one on the platform: its name, order (highest, lowest or sum), where its
// scores come from (match_score, match_wins or player) and its reset (never, weekly or monthly).
type Board struct{ Name, Order, Source, Reset string }

// ParseBoard reads <name>[:<order>[:<source>[:<reset>]]], such as wins:sum:match_wins:weekly. What is left out is highest,
// match_score and never.
func ParseBoard(s string) (Board, error) {
	parts := strings.Split(s, ":")
	b := Board{parts[0], "highest", "match_score", "never"}
	takes := []struct {
		is  *string
		one []string
	}{{&b.Order, []string{"highest", "lowest", "sum"}}, {&b.Source, []string{"match_score", "match_wins", "player"}},
		{&b.Reset, []string{"never", "weekly", "monthly"}}}
	switch {
	case b.Name == "" || len(b.Name) > boardNameMax || strings.Trim(b.Name, boardNameChars) != "":
		return b, fmt.Errorf("%q: a leaderboard's name has 1 to %d characters of a-z 0-9 - _", b.Name, boardNameMax)
	case len(parts) > len(takes)+1:
		return b, fmt.Errorf("%q: write <name>:<order>:<source>:<reset>", s)
	}
	for i, v := range parts[1:] {
		if !slices.Contains(takes[i].one, v) {
			return b, fmt.Errorf("%q: %q is none of %s", s, v, strings.Join(takes[i].one, ", "))
		}
		*takes[i].is = v
	}
	if b.Source == "match_wins" && b.Order != "sum" {
		return b, fmt.Errorf("%q: a leaderboard of match wins adds them up: its order is sum", s)
	}
	return b, nil
}

// period counts the seasons' boundaries up to at: Mondays or firsts of a month, 00:00 UTC.
func (b Board) period(at time.Time) int {
	switch b.Reset {
	case "weekly":
		return int(at.Sub(time.Date(1970, time.January, 5, 0, 0, 0, 0, time.UTC)) / week)
	case "monthly":
		return at.UTC().Year()*12 + int(at.UTC().Month()) - 1
	}
	return 0
}

// ends is when the season at at ends; nil for a board that never resets.
func (b Board) ends(at time.Time) *time.Time {
	var t time.Time
	switch b.Reset {
	case "weekly":
		t = time.Date(1970, time.January, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(b.period(at)+1) * week)
	case "monthly":
		t = time.Date(at.UTC().Year(), at.UTC().Month()+1, 1, 0, 0, 0, 0, time.UTC)
	default:
		return nil
	}
	return &t
}

// board is a leaderboard of this run with its scores, by season and player.
type board struct {
	Board
	id      string
	made    time.Time
	seasons map[int]map[string]standing
}

type standing struct {
	score float64
	at    time.Time
}

// played is a finished match in a player's history.
type played struct {
	MatchID string    `json:"matchId"`
	Place   *int      `json:"place,omitempty"`
	Score   *float64  `json:"score,omitempty"`
	Team    *int      `json:"team,omitempty"`
	EndedAt time.Time `json:"endedAt"`
}

// boards are this run's leaderboards by name, with the players' names and matches.
type boards struct {
	byName  map[string]*board
	names   map[string]string
	matches map[string][]played // by player, oldest first
}

func newBoards(all []Board, now time.Time) (boards, error) {
	b := boards{byName: map[string]*board{}, names: map[string]string{}, matches: map[string][]played{}}
	for _, x := range all {
		if b.byName[x.Name] != nil {
			return b, fmt.Errorf("two leaderboards named %s", x.Name)
		}
		b.byName[x.Name] = &board{Board: x, id: newID("lb"), made: now, seasons: map[int]map[string]standing{}}
	}
	return b, nil
}

func (b *board) season(at time.Time) int { return 1 + b.period(at) - b.period(b.made) }

// add counts a score, and answers false for a total past what a number holds.
func (b *board) add(player string, score float64, at time.Time) bool {
	season := b.season(at)
	if b.seasons[season] == nil {
		b.seasons[season] = map[string]standing{}
	}
	now, there := b.seasons[season][player]
	switch {
	case b.Order == "sum":
		if score += now.score; math.Abs(score) > maxScore {
			return false
		}
	case there && (b.Order == "highest" && score <= now.score || b.Order == "lowest" && score >= now.score):
		return true
	}
	b.seasons[season][player] = standing{score, at.UTC()}
	return true
}

// ranked is a player's place, as the platform answers it.
type ranked struct {
	Rank      int       `json:"rank"`
	Player    string    `json:"playerId"`
	Name      string    `json:"playerName"`
	Score     float64   `json:"score,omitzero"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ranks are a season's players from the best, equal scores sharing a rank.
func (b *boards) ranks(of *board, season int) []ranked {
	var out []ranked
	for p, s := range of.seasons[season] {
		out = append(out, ranked{Player: p, Name: b.name(p), Score: s.score, UpdatedAt: s.at})
	}
	slices.SortFunc(out, func(x, y ranked) int {
		by := cmp.Compare(y.Score, x.Score)
		if of.Order == "lowest" {
			by = -by
		}
		return cmp.Or(by, strings.Compare(x.Player, y.Player))
	})
	for i := range out {
		if out[i].Rank = i + 1; i > 0 && out[i].Score == out[i-1].Score {
			out[i].Rank = out[i-1].Rank
		}
	}
	return out
}

// name is what others see for a player: without a name, Player and the end of their ID.
func (b *boards) name(player string) string {
	if n := b.names[player]; n != "" {
		return n
	}
	return "Player " + player[max(0, len(player)-4):]
}

// readResults reads who played in a match's results in the platform's form (docs/game-server.md), or says why they are not
// in it: nothing of them is counted then.
func readResults(results map[string]any, seats map[string]*seat) ([]played, []string, string) {
	list, given := results["players"]
	if !given {
		return nil, nil, "they name no players"
	}
	for k := range results {
		if k != "players" && k != "grants" && k != "data" {
			return nil, nil, fmt.Sprintf("%q is not part of the form: put your own values in data", k)
		}
	}
	all, ok := list.([]any)
	if !ok {
		return nil, nil, "players is not a list"
	}
	var out []played
	var ids []string
	for i, x := range all {
		p, ok := x.(map[string]any)
		id, _ := p["playerId"].(string)
		switch {
		case !ok || id == "":
			return nil, nil, fmt.Sprintf("players[%d] has no playerId", i)
		case seats[id] == nil:
			return nil, nil, fmt.Sprintf("players[%d]: %s is not a player of the match", i, id)
		case slices.Contains(ids, id):
			return nil, nil, fmt.Sprintf("players[%d] names %s a second time", i, id)
		}
		var m played
		for k, v := range p {
			n, number := v.(float64)
			whole := number && n == math.Trunc(n) && math.Abs(n) <= math.MaxInt32
			switch {
			case k == "playerId":
			case k == "score" && number:
				m.Score = &n
			case k == "place" && whole && n >= 1:
				place := int(n)
				m.Place = &place
			case k == "team" && whole:
				team := int(n)
				m.Team = &team
			default:
				return nil, nil, fmt.Sprintf("players[%d].%s is not of the form", i, k)
			}
		}
		out, ids = append(out, m), append(ids, id)
	}
	return out, ids, ""
}

// apply counts a match's results on the leaderboards and in the players' matches. It answers why it did not, once the game
// has a leaderboard that waits for them.
func (b *boards) apply(match string, results map[string]any, seats map[string]*seat, now time.Time) string {
	all, ids, why := readResults(results, seats)
	if why != "" {
		for _, x := range b.byName {
			if x.Source != "player" {
				return why
			}
		}
		return ""
	}
	for i, p := range all {
		p.MatchID, p.EndedAt = match, now.UTC()
		b.matches[ids[i]] = append(b.matches[ids[i]], p)
		for _, x := range b.byName {
			switch {
			case x.Source == "match_score" && p.Score != nil && math.Abs(*p.Score) <= maxScore:
				x.add(ids[i], *p.Score, now)
			case x.Source == "match_wins" && p.Place != nil && *p.Place == 1:
				x.add(ids[i], 1, now)
			}
		}
	}
	return ""
}

func (p *Platform) listBoards(caller, *http.Request, []byte) (any, *refusal) {
	type info struct {
		ID     string     `json:"leaderboardId"`
		Name   string     `json:"name"`
		Order  string     `json:"order"`
		Reset  string     `json:"reset"`
		Source string     `json:"source"`
		Season int        `json:"season"`
		Ends   *time.Time `json:"seasonEndsAt,omitempty"`
		Made   time.Time  `json:"createdAt"`
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var out struct {
		Leaderboards []info `json:"leaderboards,omitempty"`
	}
	for _, name := range slices.Sorted(maps.Keys(p.boards.byName)) {
		b := p.boards.byName[name]
		out.Leaderboards = append(out.Leaderboards, info{b.id, name, "LEADERBOARD_ORDER_" + strings.ToUpper(b.Order), "LEADERBOARD_RESET_" + strings.ToUpper(b.Reset),
			"LEADERBOARD_SOURCE_" + strings.ToUpper(b.Source), b.season(now), b.ends(now), b.made.UTC()})
	}
	return out, nil
}

// find is the board a path names. The caller holds p.mu.
func (p *Platform) find(r *http.Request) (*board, *refusal) {
	name := r.PathValue("board")
	if len(name) > boardNameMax || strings.Trim(name, boardNameChars) != "" {
		return nil, invalid("a leaderboard's name has 1 to %d characters of a-z 0-9 - _", boardNameMax)
	}
	if b := p.boards.byName[name]; b != nil {
		return b, nil
	}
	return nil, refuse(http.StatusNotFound, "not_found", "no such leaderboard: make it here with arena dev --leaderboard %s", name)
}

// number reads a query's whole number, 0 without one.
func number(q url.Values, name string, bits int) (int, *refusal) {
	v, ok := q[name]
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseInt(v[0], 10, bits+1)
	if err != nil {
		return 0, invalid("the query does not fit the operation: %s %q", name, v[0])
	}
	return int(n), nil
}

// page reads which part of a list of n a query asks for.
func page(q url.Values, n, most int) (from, to int, next string, no *refusal) {
	size, no := number(q, "pageSize", 31)
	if no != nil {
		return 0, 0, "", no
	}
	if size < 0 {
		return 0, 0, "", invalid("the page size must not be negative")
	}
	if size == 0 || size > most {
		size = most
	}
	if t := q.Get("pageToken"); t != "" {
		b, err := base64.RawURLEncoding.DecodeString(t)
		at, err2 := strconv.Atoi(string(b))
		if err != nil || err2 != nil || at < 1 {
			return 0, 0, "", invalid("the page token is not one of this list's")
		}
		from = min(at, n)
	}
	if to = min(from+size, n); to < n {
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(to)))
	}
	return from, to, next, nil
}

func (p *Platform) boardScores(_ caller, r *http.Request, _ []byte) (any, *refusal) {
	q := r.URL.Query()
	season, no := number(q, "season", 32)
	if no != nil || season < 0 {
		return nil, cmp.Or(no, invalid("the query does not fit the operation: season"))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b, no := p.find(r)
	if no != nil {
		return nil, no
	}
	now := b.season(time.Now())
	if season == 0 {
		season = now
	}
	all := p.boards.ranks(b, season)
	from, to, next, no := page(q, len(all), boardPage)
	if no != nil {
		return nil, no
	}
	if season > now {
		return nil, refuse(http.StatusNotFound, "not_found", "the leaderboard has had no such season")
	}
	return struct {
		Scores []ranked `json:"scores,omitempty"`
		Next   string   `json:"nextPageToken,omitempty"`
		Season int      `json:"season"`
	}{all[from:to], next, season}, nil
}

func (p *Platform) boardScore(c caller, r *http.Request, _ []byte) (any, *refusal) {
	if r.PathValue("playerId") != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player asks for their own rank")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b, no := p.find(r)
	if no != nil {
		return nil, no
	}
	season := b.season(time.Now())
	all := p.boards.ranks(b, season)
	i := slices.IndexFunc(all, func(x ranked) bool { return x.Player == c.player })
	if i < 0 {
		return nil, refuse(http.StatusNotFound, "not_found", "the player has no score on this leaderboard this season")
	}
	return struct {
		Score  ranked   `json:"score"`
		Around []ranked `json:"around"`
		Season int      `json:"season"`
	}{all[i], all[max(0, i-boardAround):min(len(all), i+boardAround+1)], season}, nil
}

func (p *Platform) submitScore(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Score *json.Number `json:"score"` // a number, or one in quotes, as the platform takes
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if r.PathValue("playerId") != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player sends only their own score")
	}
	if in.Score == nil {
		return nil, invalid("score is required")
	}
	score, err := in.Score.Float64()
	if err != nil && !math.IsInf(score, 0) {
		return nil, invalid("the body does not fit the operation: score")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b, no := p.find(r)
	if no != nil {
		return nil, no
	}
	outside := refuse(http.StatusBadRequest, "score_out_of_bounds", "the score is outside what the leaderboard takes: a number within 2^53 of 0")
	switch {
	case b.Source != "player":
		return nil, refuse(http.StatusForbidden, "leaderboard_source", "this leaderboard takes scores from match results only")
	case math.Abs(score) > maxScore:
		return nil, outside
	}
	now := time.Now()
	if no := p.saves.count(c.player, now); no != nil {
		return nil, no
	}
	if !b.add(c.player, score, now) {
		return nil, outside
	}
	return struct {
		Score  float64 `json:"score,omitzero"`
		Season int     `json:"season"`
	}{b.seasons[b.season(now)][c.player].score, b.season(now)}, nil
}

func (p *Platform) listPlayed(c caller, r *http.Request, _ []byte) (any, *refusal) {
	if r.PathValue("playerId") != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player reads only their own matches")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	all := slices.Clone(p.boards.matches[c.player])
	slices.Reverse(all)
	from, to, next, no := page(r.URL.Query(), len(all), matchesPage)
	if no != nil {
		return nil, no
	}
	return struct {
		Matches []played `json:"matches,omitempty"`
		Next    string   `json:"nextPageToken,omitempty"`
	}{all[from:to], next}, nil
}

func (p *Platform) updatePlayer(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Name *string `json:"displayName"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if r.PathValue("playerId") != c.player {
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player changes only their own name")
	}
	if in.Name == nil {
		return nil, invalid("displayName is required: empty removes the name")
	}
	name := strings.TrimSpace(*in.Name)
	shows := name == ""
	for _, x := range name {
		switch {
		case x == '\u200c' || x == '\u200d': // joiners: Persian and many emoji need them
		case !unicode.IsGraphic(x):
			return nil, invalid("a name has no control characters, line breaks or marks that turn the text's direction")
		case !unicode.IsSpace(x) && !unicode.IsMark(x):
			shows = true
		}
	}
	switch n := utf8.RuneCountInString(name); {
	case n > playerNameMax:
		return nil, invalid("a name has at most %d characters, and this one %d", playerNameMax, n)
	case !shows:
		return nil, invalid("a name needs a character that shows")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.boards.names[c.player] = name
	return map[string]any{"player": struct {
		ID   string `json:"playerId"`
		Name string `json:"displayName,omitempty"`
	}{c.player, name}}, nil
}
