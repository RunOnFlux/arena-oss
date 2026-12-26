// The page of the planes game: sign in, find a match, fly. sdk/ holds the Web SDK's files (docs/web-sdk.md).
import { Auth, Matchmaking, Snapshots, join } from "./sdk/index.js";

const $ = (id) => document.getElementById(id);
const field = $("field");
const draw = field.getContext("2d");
const SIZE = 100;
const scale = field.width / SIZE;
const SPEED = 25; // units a second, as the server has it (sky.go): faster is put back
const TURN = 3; // radians a second
const SEND_MS = 50; // between two places sent
const BEHIND_MS = 100; // the others are drawn this far in the past, between two states

const HOW = { new: "Your plane is number", took_over: "You took over an AI player's plane, number", back: "You are back in your plane, number" };

// Where the API is, the client key and the queue. `arena dev` answers this address itself; on your own site put a file
// arena.json beside this page: {"api": "https://…", "clientKey": "ck_…", "queue": "default"}.
const game = await (await fetch("/arena.json")).json();
const auth = new Auth(game);

// One match at a time.
let connection;
let me; // your plane: its number, where this page has it, and the number of the last place the server gave
let last; // the last state
let states;
let ahead; // this page's clock less the server's, by the quickest state
const pointer = { x: SIZE / 2, y: SIZE / 2 };
const held = new Set();

const say = (m) => connection?.send(JSON.stringify(m));

async function play() {
  $("again").hidden = true;
  $("status").textContent = "Looking for a match";
  try {
    const { playerId } = await auth.signIn();
    const matchmaking = new Matchmaking({ api: game.api, token: () => auth.token() });
    const ticket = await matchmaking.createTicket(game.queue, [{ playerId }]);
    const { assignment } = await matchmaking.wait(ticket.ticketId);
    const { connection: c, joined } = await join(assignment, playerId);
    states = new Snapshots();
    ahead = Infinity;
    last = undefined;
    me = { n: joined.plane, x: SIZE / 2, y: SIZE / 2, a: 0, placed: 0 };
    $("plane").textContent = `${HOW[joined.how]} ${me.n + 1}.`;
    connection = c;
    let over = false;
    c.onmessage = (text) => {
      const m = JSON.parse(text);
      if (m.type === "placed") Object.assign(me, { x: m.x, y: m.y, placed: m.n });
      if (m.type === "state") take(m);
      if (m.type === "ended") {
        over = true;
        finish(m.winner ? `${m.winner === playerId ? "You" : short(m.winner)} won the last round` : `The match is over: ${m.reason}`);
      }
    };
    c.onclose = () => over || finish("The connection was lost");
  } catch (e) {
    finish(`${e.code ?? "error"}: ${e.message}`);
  }
}

const short = (name = "") => (name.startsWith("AI ") ? name : name.slice(0, 2) + name.slice(-4));

function take(state) {
  if (!last) me.a = state.planes.find((p) => p.n === me.n).a; // go on as the plane flies
  last = state;
  ahead = Math.min(ahead, performance.now() - state.at);
  states.add(state.at, state.planes);
  field.dataset.state = JSON.stringify(state);
  $("status").textContent = {
    lobby: state.left ? `The round starts in ${state.left} s` : "Waiting for people",
    fly: `Fly! ${state.left} s left`,
    vote: `${short(state.winner)} won the round. Again? ${state.left} s: ${state.votes?.again} yes, ${state.votes?.stop} no`,
  }[state.phase];
  $("ready").hidden = state.phase !== "lobby";
  $("vote").hidden = state.phase !== "vote";
  const line = (p) => `${p.n === me.n ? "You" : short(p.name)}: ${p.score}`;
  $("scores").replaceChildren(...state.planes.toSorted((a, b) => b.score - a.score).map((p) => Object.assign(document.createElement("li"), { textContent: line(p) })));
}

function finish(text) {
  connection = last = undefined;
  $("status").textContent = text;
  $("ready").hidden = $("vote").hidden = true;
  $("again").hidden = false;
}

// Your plane is moved here at once, and the server told where it is. A hidden tab's timer runs slower, and the plane goes
// on by the time that passed.
let moved = performance.now();
setInterval(() => {
  const now = performance.now();
  const dt = (now - moved) / 1000;
  moved = now;
  if (!last) return;
  if (last.phase !== "fly") {
    say({ type: "ping" }); // or the server takes a silent player for gone
    return;
  }
  const keys = held.has("ArrowRight") - held.has("ArrowLeft");
  const to = Math.atan2(pointer.y - me.y, pointer.x - me.x);
  const off = keys ? keys * Math.PI : steering ? Math.atan2(Math.sin(to - me.a), Math.cos(to - me.a)) : 0;
  me.a += Math.min(Math.max(off, -TURN * dt), TURN * dt);
  me.x = Math.min(Math.max(me.x + Math.cos(me.a) * SPEED * dt, 0), SIZE);
  me.y = Math.min(Math.max(me.y + Math.sin(me.a) * SPEED * dt, 0), SIZE);
  say({ type: "fly", n: me.placed, x: me.x, y: me.y, a: me.a });
  if (held.has(" ")) say({ type: "shoot" }); // the server takes four a second
}, SEND_MS);

// mix draws a plane between two states; one that was placed elsewhere meanwhile jumps.
const mix = (a, b, at) =>
  b.map((p) => {
    const q = a.find((q) => q.n === p.n);
    if (!q || Math.hypot(p.x - q.x, p.y - q.y) > SIZE / 10) return p;
    return { ...p, x: q.x + (p.x - q.x) * at, y: q.y + (p.y - q.y) * at };
  });

function frame() {
  requestAnimationFrame(frame);
  if (!last) return;
  draw.clearRect(0, 0, field.width, field.height);
  for (const p of states.at(performance.now() - ahead - BEHIND_MS, mix)) {
    const mine = p.n === me.n;
    const at = mine && last.phase === "fly" ? me : p;
    draw.save();
    draw.translate(at.x * scale, at.y * scale);
    draw.fillStyle = "#fff";
    draw.fillText(mine ? "you" : short(p.name), 12, -8);
    draw.rotate(at.a);
    draw.fillStyle = mine ? "#5fd38d" : p.ai ? "#9aa7b5" : "#e07a5f";
    draw.beginPath();
    for (const [x, y] of [[12, 0], [-8, 8], [-4, 0], [-8, -8]]) draw.lineTo(x, y);
    draw.fill();
    draw.restore();
  }
  draw.fillStyle = "#ffd34d";
  for (const [x, y] of last.shots) draw.fillRect(x * scale - 2, y * scale - 2, 4, 4);
}

let steering = true; // by the pointer, until a key is used
field.addEventListener("pointermove", (e) => {
  const at = field.getBoundingClientRect();
  pointer.x = ((e.clientX - at.left) / at.width) * SIZE;
  pointer.y = ((e.clientY - at.top) / at.height) * SIZE;
  steering = true;
});
field.addEventListener("pointerdown", () => held.add(" "));
addEventListener("pointerup", () => held.delete(" "));
addEventListener("blur", () => held.clear());
addEventListener("keydown", (e) => {
  if (![" ", "ArrowLeft", "ArrowRight"].includes(e.key) || e.target.tagName === "BUTTON" && e.key === " ") return;
  e.preventDefault(); // the page does not scroll
  if (e.key !== " ") steering = false;
  held.add(e.key);
});
addEventListener("keyup", (e) => held.delete(e.key));
$("ready").addEventListener("click", () => say({ type: "ready" }));
$("voteAgain").addEventListener("click", () => say({ type: "vote", choice: "again" }));
$("voteStop").addEventListener("click", () => say({ type: "vote", choice: "stop" }));
$("again").addEventListener("click", play);
frame();
play();
