// The page of the coins game: sign in, find a match, play it. sdk/ holds the Web SDK's files (docs/web-sdk.md).
import { Auth, Leaderboards, Matchmaking, Saves, join } from "./sdk/index.js";

const $ = (id) => document.getElementById(id);
const field = $("field");
const draw = field.getContext("2d");
const scale = field.width / 100;
let connection;
let voice;

// Where the API is, the client key and the queue. `arena dev` answers this address itself; on your own site put a file
// arena.json beside this page: {"api": "https://…", "clientKey": "ck_…", "queue": "default"}.
const game = await (await fetch("/arena.json")).json();
const auth = new Auth(game);

async function play() {
  $("again").hidden = true;
  try {
    const { playerId } = await auth.signIn();
    showBest(playerId);
    const matchmaking = new Matchmaking({ api: game.api, token: () => auth.token() });
    const ticket = await matchmaking.createTicket(game.queue, [{ playerId }]);
    $("status").textContent = "Waiting for another player";
    const { assignment } = await matchmaking.wait(ticket.ticketId);
    ({ connection } = await join(assignment, playerId));
    $("status").textContent = "Run to the coin";
    void talk(assignment, playerId);
    let over = false;
    // The server takes a player it hears nothing from for 10 seconds for gone, and one may just watch.
    const pings = setInterval(() => connection?.send(JSON.stringify({ type: "ping" })), 2000);
    connection.onmessage = (text) => {
      const m = JSON.parse(text);
      if (m.type === "state") show(m, playerId);
      if (m.type === "ended") {
        over = true;
        if (m.winner === playerId) keepWin(playerId);
        setTimeout(() => showBest(playerId), 2000); // the match's result is counted a moment after its end
        finish(!m.winner ? `The race is over: ${m.reason}` : m.winner === playerId ? "You won" : "You lost");
      }
    };
    connection.onclose = () => {
      clearInterval(pings);
      if (!over) finish("The connection was lost");
    };
  } catch (e) {
    finish(`${e.code ?? "error"}: ${e.message}`);
  }
}

// The player's wins are a save the platform keeps (docs/web-sdk.md, Saves). Two devices may win at once: the one that
// comes second is told version_conflict, reads the other's count and adds its win to that. A page can write any count it
// likes, so this is for the player to see, and no ranking.
async function keepWin(playerId) {
  const saves = new Saves({ api: game.api, playerId, token: () => auth.token() });
  try {
    for (;;) {
      const kept = await saves.get("wins");
      const wins = (kept ? JSON.parse(kept.text()).wins : 0) + 1;
      try {
        await saves.put("wins", JSON.stringify({ wins }), { expectedVersion: kept?.version ?? 0 });
        $("wins").textContent = `Your wins: ${wins}`;
        return;
      } catch (e) {
        if (e.code !== "version_conflict") throw e;
      }
    }
  } catch (e) {
    console.warn("the win is not saved:", e.code ?? e.message); // such as a game without Player data
  }
}

// Who won most: the leaderboard "wins", which FluxArena fills from the matches' results, so no page can fake it. A game
// has it once you made it: in the console, or `arena dev --leaderboard wins:sum:match_wins`.
async function showBest(playerId) {
  const boards = new Leaderboards({ api: game.api, playerId, token: () => auth.token() });
  try {
    const { scores } = await boards.top("wins");
    $("best").replaceChildren(...scores.slice(0, 10).map((s) => Object.assign(document.createElement("li"), { textContent: `${s.rank}. ${s.playerName}: ${s.score}` })));
    $("named").hidden = false;
    $("name").onchange = async () => {
      await boards.setName($("name").value).catch((e) => ($("status").textContent = e.message));
      showBest(playerId);
    };
  } catch (e) {
    if (e.code !== "not_found") console.warn("no leaderboard:", e.code ?? e.message);
  }
}

// The players talk and write to each other, where the queue says so (docs/web-sdk.md, Voice): try it with
// `arena dev --voice all --text all`.
async function talk(assignment, playerId) {
  const { joinVoice } = await import("./sdk/voice.js");
  try {
    voice = await joinVoice({
      api: game.api,
      assignment,
      playerId,
      onmessage: (m) => $("said").append(Object.assign(document.createElement("li"), { textContent: `${m.from === playerId ? "You" : "Other"}: ${m.text}` })),
      onspeaking: (who) => ($("speaking").textContent = who.length ? "They are talking" : ""),
      onclose: () => ($("talk").hidden = true),
    });
    $("mic").hidden = voice.reach.voice === "off";
    $("say").hidden = voice.reach.text === "off";
    $("said").replaceChildren();
    $("talk").hidden = false;
  } catch (e) {
    if (e.code !== "comms_off") console.warn("no voice:", e.code ?? e.message); // the game goes on without
  }
}

const hold = (on) => voice?.talk(on).catch((e) => console.warn("no microphone:", e.message)); // the player may refuse it
$("mic").addEventListener("pointerdown", () => hold(true));
for (const end of ["pointerup", "pointerleave", "pointercancel"]) $("mic").addEventListener(end, () => hold(false));
$("talk").addEventListener("submit", (e) => {
  e.preventDefault();
  const text = $("say").value;
  $("say").value = "";
  voice?.say(text).catch((e) => ($("speaking").textContent = e.message));
});

function finish(text) {
  connection = undefined;
  voice?.close();
  voice = undefined;
  $("talk").hidden = true;
  $("status").textContent = text;
  $("again").hidden = false;
}

function show(state, me) {
  draw.clearRect(0, 0, field.width, field.height);
  const dot = (at, r, color) => {
    draw.fillStyle = color;
    draw.beginPath();
    draw.arc(at.x * scale, at.y * scale, r * scale, 0, 2 * Math.PI);
    draw.fill();
  };
  dot(state.coin, 2, "#ffd34d");
  field.dataset.coin = JSON.stringify(state.coin);
  for (const p of state.players) {
    dot(p.at, 3, p.id === me ? "#5fd38d" : "#e07a5f");
    draw.fillStyle = "#fff";
    draw.fillText(p.coins, p.at.x * scale - 3, p.at.y * scale + 3);
  }
}

field.addEventListener("pointerdown", (e) => {
  const at = field.getBoundingClientRect();
  connection?.send(JSON.stringify({ type: "move", x: ((e.clientX - at.left) / at.width) * 100, y: ((e.clientY - at.top) / at.height) * 100 }));
});
$("again").addEventListener("click", play);
play();
