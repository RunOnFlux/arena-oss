// The sample web game's page (arena plan P2.G T13): plain JavaScript, no framework, read from top to bottom.
//
//  1. read config.json, which `web-game -page` writes from its flags: the API, the game's client key, the queue;
//  2. sign in as a guest (POST /v1/auth/players/anonymous with the client key);
//  3. queue a ticket (POST /v1/matchmaking/tickets with the player's token) and poll it until HOST_ASSIGNED;
//  4. read the assignment: the game server's addresses, its certificate's hashes and this player's seat;
//  5. connect straight to the game server: WebTransport pinned by the hash first, else WebSocket (ws://);
//  6. join with the seat and play: the arrow keys or WASD move your dot; the field arrives 20 times a second. A
//     ticket may join a match already running (late join) or give you your seat back (rejoin): the ticket says which,
//     and the game tells the players in the match who is coming.
//
// ?transport=ws or ?transport=webtransport in the page's URL forces one transport.
"use strict";

const POLL_MS = 1000; // between two reads of the ticket
const CONNECT_MS = 4000; // how long WebTransport may take to connect before ws:// is tried
const PING_MS = 1000; // between two pings: the round trip shown, and what keeps the player in the match
const JOIN_TRIES = 10; // joins refused with no_match (the game has not taken the match yet) before giving up

const $ = (id) => document.getElementById(id);
const show = (id, text) => { $(id).textContent = text; };
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// 1. The page's config.
let config;
async function loadConfig() {
  const r = await fetch("config.json");
  config = await r.json();
  for (const region of config.regions || []) $("region").add(new Option(region, region));
  $("regionPick").hidden = !(config.regions || []).length;
}

// The API's address: a URL, or ":<port>" for this page's own host on that port.
function api(path) {
  const base = config.api.startsWith(":") ? `${location.protocol}//${location.hostname}${config.api}` : config.api;
  return base.replace(/\/$/, "") + path;
}

// call makes one API call with a Bearer credential, and throws the API's error code and message.
async function call(method, path, credential, body) {
  const headers = { Authorization: `Bearer ${credential}` };
  if (body) headers["Content-Type"] = "application/json";
  const r = await fetch(api(path), { method, headers, body: body && JSON.stringify(body) });
  const json = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${json.code || ""} ${json.message || ""}`);
  return json;
}

// 2. Guest sign-in. The device ID is kept for this tab only, so two tabs play as two players.
async function signIn() {
  let deviceId = sessionStorage.getItem("deviceId");
  if (!deviceId) {
    // crypto.randomUUID needs a secure context; a page on http://<address> is not one.
    deviceId = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
    sessionStorage.setItem("deviceId", deviceId);
  }
  const { tokens } = await call("POST", "/v1/auth/players/anonymous", config.clientKey, { deviceId });
  return tokens; // playerId, accessToken, ...
}

// 3. A ticket, polled until its match has a server. A chosen region is sent as the only latency.
async function findMatch(tokens) {
  const player = { playerId: tokens.playerId };
  if ($("region").value) player.latenciesMs = { [$("region").value]: 1 };
  let { ticket } = await call("POST", "/v1/matchmaking/tickets", tokens.accessToken, { queue: config.queue, players: [player] });
  while (!ticket.state.endsWith("HOST_ASSIGNED")) {
    if (/CANCELLED|FAILED/.test(ticket.state)) throw new Error(`no match: ${ticket.state} ${ticket.reason || ""}`);
    show("status", `Looking for players (${ticket.state.replace("TICKET_STATE_", "").toLowerCase()})...`);
    await sleep(POLL_MS);
    ({ ticket } = await call("GET", `/v1/matchmaking/tickets/${ticket.ticketId}`, tokens.accessToken));
  }
  return ticket; // its assignment, and joined: "late_join", "rejoin" or nothing for a new match
}

// 4. The assignment, read in this one place. Its transports: webtransport (url, certSha256 and, around a certificate
// rotation, nextCertSha256) and ws (url). The seat is this player's join token.
function connectOptions(assignment, playerId) {
  const transport = (type) => (assignment.transports || []).find((t) => t.type === type);
  const seat = (assignment.seats || []).find((s) => s.playerId === playerId);
  const wt = transport("webtransport");
  const ws = transport("ws");
  return {
    matchId: assignment.matchId,
    playerId,
    seat: seat ? seat.joinToken : "",
    webtransport: wt && { url: wt.url, hashes: [wt.certSha256, wt.nextCertSha256].filter(Boolean) },
    ws: ws && { url: ws.url },
  };
}

// 5. Connect. WebTransport needs a secure context (an https:// page, or http://localhost); a page on http://<address>
// gets ws:// only. Both give the same connection: send(message), onmessage, onclose, close().
async function connect(options) {
  const forced = new URLSearchParams(location.search).get("transport");
  if (options.webtransport && window.WebTransport && forced !== "ws") {
    try {
      return await openWebTransport(options.webtransport);
    } catch (e) {
      console.warn("WebTransport did not connect; trying ws://", e);
    }
  }
  if (options.ws && forced !== "webtransport") return openWebSocket(options.ws.url);
  throw new Error("the game server offers no transport this page can use");
}

async function openWebTransport({ url, hashes }) {
  const hex = (h) => new Uint8Array(h.match(/../g).map((b) => parseInt(b, 16)));
  const wt = new WebTransport(url, { serverCertificateHashes: hashes.map((h) => ({ algorithm: "sha-256", value: hex(h) })) });
  const timeout = sleep(CONNECT_MS).then(() => { throw new Error("timed out"); });
  try {
    await Promise.race([wt.ready, timeout]);
  } catch (e) {
    wt.close();
    throw e;
  }
  // One bidirectional stream, one JSON message per line each way.
  const stream = await wt.createBidirectionalStream();
  const writer = stream.writable.getWriter();
  const encoder = new TextEncoder();
  const conn = {
    name: "WebTransport",
    send: (m) => writer.write(encoder.encode(JSON.stringify(m) + "\n")).catch(() => {}),
    close: () => wt.close(),
  };
  (async () => {
    const reader = stream.readable.pipeThrough(new TextDecoderStream()).getReader();
    let buffered = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buffered += value;
        let end;
        while ((end = buffered.indexOf("\n")) >= 0) {
          conn.onmessage(JSON.parse(buffered.slice(0, end)));
          buffered = buffered.slice(end + 1);
        }
      }
    } catch (e) {
      // the session closed
    }
    conn.onclose();
  })();
  return conn;
}

function openWebSocket(url) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(url);
    const conn = {
      name: "WebSocket",
      send: (m) => ws.readyState === WebSocket.OPEN && ws.send(JSON.stringify(m)),
      close: () => ws.close(),
    };
    ws.onopen = () => resolve(conn);
    ws.onerror = () => reject(new Error(`could not connect to ${url}`));
    ws.onmessage = (e) => conn.onmessage(JSON.parse(e.data));
    ws.onclose = () => conn.onclose && conn.onclose();
  });
}

// 6. Join, retrying while the game has not taken the match yet, then play until the match ends.
async function play(options) {
  for (let tries = 1; ; tries++) {
    const conn = await connect(options);
    const answer = await new Promise((resolve) => {
      conn.onmessage = resolve;
      conn.onclose = () => resolve({ type: "refused", reason: "hung up" });
      conn.send({ type: "join", matchId: options.matchId, playerId: options.playerId, seat: options.seat });
    });
    if (answer.type === "joined") return run(conn, answer);
    conn.close();
    const retry = answer.reason === "no_match" || answer.reason === "agent_unavailable";
    if (!retry || tries >= JOIN_TRIES) throw new Error(`the game refused the join: ${answer.reason}`);
    await sleep(POLL_MS);
  }
}

// run plays one match on a joined connection, and resolves when it is over.
function run(conn, joined) {
  const canvas = $("field");
  canvas.width = joined.width;
  canvas.height = joined.height;
  show("transport", conn.name);
  show("match", joined.matchId);
  show("status", "Playing: move with the arrow keys or WASD.");

  // Input: the direction held, sent when it changes.
  const held = new Set();
  let sent = "0,0";
  const steer = () => {
    const axis = (minus, plus) => (plus.some((k) => held.has(k)) ? 1 : 0) - (minus.some((k) => held.has(k)) ? 1 : 0);
    const dx = axis(["ArrowLeft", "a"], ["ArrowRight", "d"]);
    const dy = axis(["ArrowUp", "w"], ["ArrowDown", "s"]);
    if (`${dx},${dy}` !== sent) {
      sent = `${dx},${dy}`;
      conn.send({ type: "input", dx, dy });
    }
  };
  const down = (e) => { held.add(e.key.length === 1 ? e.key.toLowerCase() : e.key); steer(); };
  const up = (e) => { held.delete(e.key.length === 1 ? e.key.toLowerCase() : e.key); steer(); };
  addEventListener("keydown", down);
  addEventListener("keyup", up);

  // The round trip: a ping every second, answered by a pong with the same t.
  const ping = () => conn.send({ type: "ping", t: performance.now() });
  ping();
  const pinger = setInterval(ping, PING_MS);

  return new Promise((resolve) => {
    let over = false;
    const finish = (text) => {
      if (over) return;
      over = true;
      clearInterval(pinger);
      removeEventListener("keydown", down);
      removeEventListener("keyup", up);
      conn.close();
      show("status", text);
      resolve();
    };
    conn.onmessage = (m) => {
      if (m.type === "state") draw(canvas, m.dots || [], joined.playerId);
      if (m.type === "pong") show("rtt", `${(performance.now() - m.t).toFixed(1)} ms`);
      if (m.type === "ended") finish(`The match is over (${m.reason}). Press Play for another.`);
      if (m.type === "seat") show("news", m.rejoin ? `${m.playerId} is coming back` : `${m.playerId} is joining late`);
    };
    conn.onclose = () => finish("Disconnected from the game server. Press Play to try again.");
  });
}

// draw paints the field: every player's dot, yours ringed.
function draw(canvas, dots, me) {
  const g = canvas.getContext("2d");
  g.clearRect(0, 0, canvas.width, canvas.height);
  for (const d of dots) {
    let hue = 0;
    for (const c of d.id) hue = (hue * 31 + c.charCodeAt(0)) % 360;
    g.beginPath();
    g.arc(d.x, d.y, 12, 0, 2 * Math.PI);
    g.fillStyle = `hsl(${hue} 70% 60%)`;
    g.fill();
    if (d.id === me) {
      g.lineWidth = 3;
      g.strokeStyle = "#fff";
      g.stroke();
    }
  }
  show("players", String(dots.length));
}

// The Play button runs steps 2 to 6.
$("play").addEventListener("click", async () => {
  $("play").disabled = true;
  try {
    show("status", "Signing in...");
    const tokens = await signIn();
    show("status", "Looking for players...");
    const ticket = await findMatch(tokens);
    const options = connectOptions(ticket.assignment, tokens.playerId);
    const joining = { late_join: "Joining a match in progress...", rejoin: "Back to your match..." }[ticket.joined];
    show("status", joining || "Connecting to the game server...");
    await play(options);
  } catch (e) {
    show("status", `Error: ${e.message}`);
  } finally {
    $("play").disabled = false;
  }
});

loadConfig().catch((e) => show("status", `Error: config.json: ${e.message}`));
