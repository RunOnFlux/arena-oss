// The Web SDK's leaderboards against a small stand-in of the API (arena plan P2.4 T35): what each call sends, and what the
// game gets back. That the platform and `arena dev` answer so is arena's own test (TestFirstGame/arena-dev).
import { test } from "node:test";
import assert from "node:assert/strict";
import { Leaderboards } from "../dist/src/index.js";

function standIn(answers) {
  const calls = [];
  const fetch = async (url, init) => {
    const u = new URL(url);
    calls.push([init.method, u.pathname + u.search, init.body && JSON.parse(init.body)]);
    const [status, body] = answers.shift();
    return new Response(JSON.stringify(body), { status });
  };
  return { calls, boards: new Leaderboards({ api: "http://api.test/", playerId: "p_1", token: () => "tok", fetch }) };
}

test("boards and scores are read as words and numbers", async () => {
  const { calls, boards } = standIn([
    [200, { leaderboards: [{ leaderboardId: "lb_1", name: "wins", order: "LEADERBOARD_ORDER_SUM", reset: "LEADERBOARD_RESET_WEEKLY", source: "LEADERBOARD_SOURCE_MATCH_WINS", season: 3, seasonEndsAt: "2026-12-28T00:00:00Z" }] }],
    [200, { scores: [{ rank: 1, playerId: "p_2", playerName: "Ann" }], nextPageToken: "n+1", season: 2 }],
    [200, { season: 3 }],
  ]);
  assert.deepEqual(await boards.list(), [{ name: "wins", order: "sum", reset: "weekly", source: "match_wins", season: 3, seasonEndsAt: "2026-12-28T00:00:00Z" }]);
  const page = await boards.top("wins", { season: 2, next: "a b" });
  assert.deepEqual(page, { season: 2, scores: [{ rank: 1, playerId: "p_2", playerName: "Ann", score: 0 }], next: "n+1" }); // the API leaves out a 0
  assert.deepEqual(await boards.top("wins"), { season: 3, scores: [], next: undefined });
  assert.deepEqual(calls.map((c) => c[1]), ["/v1/leaderboards", "/v1/leaderboards/wins/scores?season=2&pageToken=a+b", "/v1/leaderboards/wins/scores"]);
});

test("one's own rank, score, name and matches", async () => {
  const me = { rank: 4, playerId: "p_1", playerName: "Player p_1", score: 7 };
  const { calls, boards } = standIn([
    [200, { score: me, around: [me], season: 1 }],
    [404, { code: "not_found", message: "no score" }],
    [200, { season: 1 }],
    [403, { code: "leaderboard_source", message: "from match results only" }],
    [200, { player: { playerId: "p_1", displayName: "Ann" } }],
    [200, { matches: [{ matchId: "mt_1", place: 1, endedAt: "2026-12-26T12:00:00Z" }] }],
  ]);
  assert.deepEqual(await boards.mine("wins"), { score: me, around: [me], season: 1 });
  assert.equal(await boards.mine("wins"), undefined);
  assert.equal(await boards.submit("laps", 0), 0);
  await assert.rejects(boards.submit("wins", 5), (e) => e.name === "ArenaError" && e.code === "leaderboard_source");
  await boards.setName("Ann");
  assert.equal((await boards.matches("n")).matches[0].place, 1);
  assert.deepEqual(calls.slice(2), [
    ["POST", "/v1/leaderboards/laps/scores/p_1", { score: 0 }],
    ["POST", "/v1/leaderboards/wins/scores/p_1", { score: 5 }],
    ["PATCH", "/v1/players/p_1", { displayName: "Ann" }],
    ["GET", "/v1/players/p_1/matches?pageToken=n", undefined],
  ]);
});
