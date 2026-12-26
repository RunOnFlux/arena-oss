package platform

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseBoard(t *testing.T) {
	for in, want := range map[string]Board{
		"laps":                       {"laps", "highest", "match_score", "never"},
		"wins:sum:match_wins:weekly": {"wins", "sum", "match_wins", "weekly"},
		"laps:lowest:player":         {"laps", "lowest", "player", "never"},
	} {
		if got, err := ParseBoard(in); err != nil || got != want {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "Wins", "a b", strings.Repeat("x", boardNameMax+1), "a:best", "a:sum:server", "a:sum:player:daily", "a:sum:player:never:x", "wins:highest:match_wins"} {
		if got, err := ParseBoard(in); err == nil {
			t.Errorf("%q is taken: %+v", in, got)
		}
	}
	if _, err := New(t.Context(), Config{Boards: []Board{{Name: "a"}, {Name: "a"}}}); err == nil {
		t.Error("two boards have one name")
	}
}

// TestBoards (arena plan P2.4 T35): leaderboards here answer as the platform's do. arena's script compares the two call by
// call; this holds the rules it does not reach.
func TestBoards(t *testing.T) {
	b := newBed(t, Config{Boards: []Board{{"best", "highest", "match_score", "never"}, {"wins", "sum", "match_wins", "weekly"},
		{"laps", "lowest", "player", "never"}, {"steps", "sum", "player", "never"}}})
	g := b.game(ServerConfig{})
	ann, bob := b.guest("ann"), b.guest("bob")
	get := func(who guest, path string) (int, map[string]any) {
		status, out, _ := b.call("GET", path, who.token, "")
		return status, out
	}
	// rows are a board's lines as text: rank, who, score.
	rows := func(board string) string {
		t.Helper()
		status, out := get(ann, "/v1/leaderboards/"+board+"/scores")
		if status != 200 {
			t.Fatalf("%s: %d %v", board, status, out)
		}
		var all []string
		list, _ := out["scores"].([]any)
		for _, x := range list {
			s := x.(map[string]any)
			who := map[any]string{ann.id: "ann", bob.id: "bob"}[s["playerId"]]
			all = append(all, fmt.Sprint(s["rank"], who, s["score"]))
		}
		return strings.Join(all, " ")
	}
	match := func(results func(ann, bob string) map[string]any) {
		t.Helper()
		one, two := b.queue(ann), b.queue(bob)
		a := b.wait(ann, one)
		b.wait(bob, two)
		m, err := g.Join(t.Context(), a.MatchID, ann.id, a.Seat(ann.id))
		if err != nil {
			t.Fatal(err)
		}
		m.End("won", results(ann.id, bob.id))
		b.event("the match's end", func(e Event) bool { return e.Type == Ended && e.MatchID == a.MatchID })
	}
	player := func(id string, place, score any) map[string]any {
		return map[string]any{"playerId": id, "place": place, "score": score}
	}

	match(func(ann, bob string) map[string]any {
		return map[string]any{"players": []any{player(ann, 1, 7), player(bob, 2, 3.5)}, "data": map[string]any{"map": "x"}}
	})
	match(func(ann, bob string) map[string]any {
		return map[string]any{"players": []any{player(ann, 1, 5), player(bob, 1, 9)}}
	})
	if got := rows("best"); got != "1bob9 2ann7" {
		t.Errorf("best: %s", got)
	}
	if got := rows("wins"); got != "1ann2 2bob1" {
		t.Errorf("wins: %s", got)
	}
	status, out := get(ann, "/v1/players/"+ann.id+"/matches")
	list, _ := out["matches"].([]any)
	if status != 200 || len(list) != 2 || list[0].(map[string]any)["score"] != 5.0 || list[1].(map[string]any)["place"] != 1.0 {
		t.Errorf("ann's matches: %d %v", status, out)
	}
	// One result that is not in the form counts nothing, and the log says why.
	for want, bad := range map[string]func(ann, bob string) map[string]any{
		"name no players": func(ann, _ string) map[string]any { return map[string]any{"winner": ann} },
		"put your own": func(ann, _ string) map[string]any {
			return map[string]any{"players": []any{player(ann, 1, 100)}, "map": "x"}
		},
		"players of": func(ann, _ string) map[string]any {
			return map[string]any{"players": []any{player(ann, 1, 100), player("ai", 2, 1)}}
		},
		"second time": func(ann, _ string) map[string]any {
			return map[string]any{"players": []any{player(ann, 1, 100), player(ann, 1, 1)}}
		},
		"players[0].place": func(ann, _ string) map[string]any {
			return map[string]any{"players": []any{player(ann, 0, 100)}}
		},
	} {
		if want == "players of" {
			want = "is not a player of the match"
		}
		match(bad)
		b.event("why it is not counted: "+want, func(e Event) bool {
			return e.Type == Logged && slices.ContainsFunc(e.Lines, func(l string) bool { return strings.Contains(l, want) })
		})
	}
	if best, wins := rows("best"), rows("wins"); best != "1bob9 2ann7" || wins != "1ann2 2bob1" {
		t.Errorf("results out of the form are counted: %s, %s", best, wins)
	}

	submit := func(who guest, board, player string, score float64) (int, any) {
		status, out, _ := b.call("POST", "/v1/leaderboards/"+board+"/scores/"+player, who.token, fmt.Sprintf(`{"score":%v}`, score))
		if status != 200 {
			return status, out["code"]
		}
		return status, out["score"]
	}
	for _, c := range []struct {
		what, board string
		player      string
		score       float64
		status      int
		answer      any
	}{
		{"a first lap", "laps", ann.id, 60, 200, 60.0},
		{"a slower lap", "laps", ann.id, 70, 200, 60.0},
		{"a faster lap", "laps", ann.id, 50, 200, 50.0},
		{"steps", "steps", ann.id, 2, 200, 2.0},
		{"more steps", "steps", ann.id, 3, 200, 5.0},
		{"a total past what is kept", "steps", ann.id, maxScore, 400, "score_out_of_bounds"},
		{"a score past what is kept", "laps", ann.id, math.MaxFloat64, 400, "score_out_of_bounds"},
		{"another's score", "laps", bob.id, 1, 403, "permission_denied"},
		{"a board of match results", "best", ann.id, 1000, 403, "leaderboard_source"},
		{"no such board", "none", ann.id, 1, 404, "not_found"},
	} {
		if status, answer := submit(ann, c.board, c.player, c.score); status != c.status || answer != c.answer {
			t.Errorf("%s: %d %v, want %d %v", c.what, status, answer, c.status, c.answer)
		}
	}

	if status, out, _ := b.call("POST", "/v1/leaderboards/laps/scores/"+ann.id, ann.token, `{"score":"49.5"}`); status != 200 || out["score"] != 49.5 {
		t.Errorf("a number in quotes: %d %v", status, out)
	}
	for _, bad := range []string{`{"score":""}`, `{"score":"fast"}`, `{"score":true}`} {
		if status, out, _ := b.call("POST", "/v1/leaderboards/laps/scores/"+ann.id, ann.token, bad); status != 400 || out["code"] != "invalid_argument" {
			t.Errorf("%s: %d %v", bad, status, out)
		}
	}

	name := func(n string) int {
		status, _, _ := b.call("PATCH", "/v1/players/"+ann.id, ann.token, fmt.Sprintf(`{"displayName":%q}`, n))
		return status
	}
	named := func() any {
		_, out := get(ann, "/v1/leaderboards/laps/scores/"+ann.id)
		s, _ := out["score"].(map[string]any)
		return s["playerName"]
	}
	if got := named(); got != "Player "+ann.id[len(ann.id)-4:] {
		t.Errorf("without a name: %v", got)
	}
	if status := name("  Ann ✈ "); status != 200 || named() != "Ann ✈" {
		t.Errorf("named: %d %v", status, named())
	}
	for _, bad := range []string{strings.Repeat("é", playerNameMax+1), "a\nb", "\u202eann", "\u200d"} {
		if status := name(bad); status != 400 || named() != "Ann ✈" {
			t.Errorf("%q: %d %v", bad, status, named())
		}
	}
	if status := name(""); status != 200 || named() == "Ann ✈" {
		t.Errorf("a removed name: %d %v", status, named())
	}
}

// TestSeasons: a season ends on Mondays or the first of the month, 00:00 UTC, and the next begins empty.
func TestSeasons(t *testing.T) {
	made := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) // a Saturday
	for reset, ends := range map[string]time.Time{
		"weekly": time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), "monthly": time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		all, err := newBoards([]Board{{"a", "sum", "player", reset}}, made)
		if err != nil {
			t.Fatal(err)
		}
		a := all.byName["a"]
		if got := a.ends(made); got == nil || !got.Equal(ends) {
			t.Errorf("%s: a season ends %v, want %v", reset, got, ends)
		}
		a.add("p_long", 1, ends.Add(-time.Nanosecond))
		a.add("p_long", 5, ends)
		if one, two := all.ranks(a, 1), all.ranks(a, 2); a.season(ends) != 2 || len(one) != 1 || one[0].Score != 1 || len(two) != 1 || two[0].Score != 5 {
			t.Errorf("%s: season %d at the end, %v then %v", reset, a.season(ends), one, two)
		}
	}
}

// Equal scores share a rank, and pages go through all of them once.
func TestRanks(t *testing.T) {
	all, _ := newBoards([]Board{{"a", "highest", "player", "never"}}, time.Now())
	a := all.byName["a"]
	for i, s := range []float64{5, 9, 5, 1} {
		a.add(fmt.Sprint("player", i), s, time.Now())
	}
	var got []int
	for _, r := range all.ranks(a, 1) {
		got = append(got, r.Rank)
	}
	if !slices.Equal(got, []int{1, 2, 2, 4}) {
		t.Errorf("ranks %v", got)
	}
	from, to, next, no := page(map[string][]string{"pageSize": {"3"}}, 4, boardPage)
	if from != 0 || to != 3 || next == "" || no != nil {
		t.Errorf("a first page: %d to %d, %q, %v", from, to, next, no)
	}
	if from, to, next, no = page(map[string][]string{"pageToken": {next}}, 4, boardPage); from != 3 || to != 4 || next != "" || no != nil {
		t.Errorf("a last page: %d to %d, %q, %v", from, to, next, no)
	}
}
