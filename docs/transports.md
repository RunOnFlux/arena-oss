# Transports: how players reach your game

Players connect **straight to the node** that runs your server, at its IP address and the match's public port: no
domain, no proxy in between. For a browser that means WebTransport, pinned to the slot's own certificate by its hash,
or plain WebSocket; for a native client, UDP or TLS over TCP. The sample web game serves the browser transports on
one port with FluxArena's Go framework ([`framework/transport`](../framework/transport), [framework.md](framework.md)),
which does what this page describes.

Related: [game-server.md](game-server.md), [player-flow.md](player-flow.md).

## What an assignment lists

A player's assignment ([player-flow.md](player-flow.md#3-the-assignment)) carries `transports`, a list of ways to
reach the match, best first, each for the match's public port. A client takes the first one it can use and skips
types it does not know:

| `type` | Fields | The game serves it on | For |
| --- | --- | --- | --- |
| `webtransport` | `url` (`https://<node ip>:<public port><path>`), `certSha256`, `nextCertSha256` | The port's **UDP** side: HTTP/3 with the slot certificate | Browsers in a secure context |
| `ws` | `url` (`ws://<node ip>:<public port><path>`) | The port's **TCP** side: plain WebSocket, no certificate | Browsers on a page served over `http://` |
| `tcp-tls` | `host`, `port`, `certSha256`, `nextCertSha256` | The port's **TCP** side: TLS with the slot certificate | Native clients that want a stream |
| `udp` | `host`, `port` | The port's **UDP** side: your own protocol | Native clients |

`certSha256` is the lower-case hex SHA-256 of the slot certificate's DER; `nextCertSha256` is set only around a
rotation (below). A client accepts a certificate that matches **either**.

Which types your game's assignments list, in which order and at which path, is a setting of each build: **how players
connect** in the console, `--transport` of `arena deploy`, `transports` in an AI agent's tool
([deploy.md](deploy.md#how-players-connect)). Each is written `type` or `type:path`, such as `webtransport:/play`. A build
that does not say keeps what the environment's current build has; on our framework the first one gets
`webtransport:/play` and `ws:/play`, and on nothing of ours FluxArena's default. Your game must serve each type listed on
the first port of every match, and the build's check looks for it there: `webtransport` and `udp` need the port to answer
over UDP, `ws` and `tcp-tls` over TCP.

A match may have more ports than one ([game-server.md](game-server.md#ports)). `transports` is always the first one's; the
assignment's `ports` lists each with its `name`, `host`, `port`, `protocol` and its own `transports`: those of the build
that the protocol can carry (`udp` and `webtransport` over UDP, `ws` and `tcp-tls` over TCP). A client never falls back
from one port to another: it asks for a port by name.

## One port, both sides

FluxOS maps every container port for TCP and for UDP. So one declared port serves a UDP transport and a TCP
transport at once:

```go
tcp, _ := net.Listen("tcp", ":7001")        // WebSocket and tcp-tls
udp, _ := net.ListenPacket("udp", ":7001")  // WebTransport (HTTP/3)
```

`ws` and `tcp-tls` both live on the TCP side. A game that offers both tells them apart by the first byte a client
sends: a TLS connection starts with a handshake record, `0x16`; an HTTP request (the WebSocket upgrade) starts with a
letter (`G` of `GET`).

## The slot certificate

FluxArena mints a certificate for every deployment of your server: **ECDSA P-256, self-signed, no host name, valid 13
days**. That is what WebTransport's `serverCertificateHashes` requires (an ECDSA certificate valid for less than 14
days), so a browser accepts it by its hash with no CA and no domain. Native clients pin it the same way.

The agent writes it to your volume, as your image's user:

| File | What |
| --- | --- |
| `/data/.arena/tls/cert.pem` | The certificate, PEM |
| `/data/.arena/tls/key.pem` | Its private key, PEM, mode 0600 |
| `/data/.arena/tls/cert.next.pem`, `key.next.pem` | The next pair, from day 10 of the current certificate until it is promoted |

No contract call carries the certificate, and the agent never tells your game it changed: **your game reads the
folder itself**, at start and whenever it changes. Rules that follow from how the agent writes it:

- **The files may appear after your game starts.** A new deployment's agent fetches them once it has connected. Start
  anyway, serve what does not need them (`ws`), and pick them up when they appear.
- **The agent renames `cert.pem` and `key.pem` separately.** Each file is written whole and renamed into place, but
  one after the other, in no fixed order. For a moment the folder can hold the new certificate with the old key (or
  the reverse). Load a pair only when the key matches the certificate (Go's `tls.LoadX509KeyPair` fails otherwise),
  keep serving the pair you had, and try again shortly. The same holds for `cert.next.pem` and `key.next.pem`.
- **Never restart to reload.** Serve the certificate through a callback (`tls.Config.GetCertificate` in Go) that
  returns the pair loaded last.

The sample polls the folder every second and reloads when a file's size or time changed
([`framework/slotcert`](../framework/slotcert), `load`).

### Rotation

A slot can outlive its 13-day certificate. On day 10, FluxArena mints the next one and the agent writes
`cert.next.pem` and `key.next.pem`. From then on assignments carry both hashes, `certSha256` (current) and
`nextCertSha256` (next), and clients accept either. Once the current one expires, the next pair becomes the current
one: the agent rewrites `cert.pem` and `key.pem` with it and removes the `next` files.

Which one to serve: **`cert.pem` until `cert.next.pem` has existed for 24 hours, then the next pair** (at once if
`cert.pem` has expired). 24 hours outlasts any match, so every player still holding an assignment from before the next
certificate existed has finished by then, and every newer assignment lists both:

```go
// get is tls.Config.GetCertificate (framework/slotcert).
cert := c.current
if c.next != nil && (cert == nil || time.Since(c.nextAt) >= 24*time.Hour || time.Now().After(cert.Leaf.NotAfter)) {
	cert = c.next
}
```

`nextAt` is `cert.next.pem`'s modification time, so a restart does not reset the 24 hours.

## WebTransport

HTTP/3 on the UDP side, with the slot certificate. In Go, with
[`quic-go/webtransport-go`](https://github.com/quic-go/webtransport-go) (as `framework/transport`, `quic`):

```go
wt := &webtransport.Server{
	H3: &http3.Server{Handler: mux, TLSConfig: &tls.Config{
		GetCertificate: certs.get, NextProtos: []string{http3.NextProtoH3}, MinVersion: tls.VersionTLS13}},
	CheckOrigin: func(*http.Request) bool { return true },
}
mux.HandleFunc("/play", func(w http.ResponseWriter, r *http.Request) {
	sess, err := wt.Upgrade(w, r)
	// ... sess.AcceptStream(ctx): the stream the player opens
})
go wt.Serve(udp)
```

In the browser (the Web SDK's [`net.ts`](../sdk/web/src/net.ts), `webTransport`):

```js
const hex = (h) => new Uint8Array(h.match(/../g).map((b) => parseInt(b, 16)));
const hashes = [t.certSha256, t.nextCertSha256].filter(Boolean);
const wt = new WebTransport(t.url, {
  serverCertificateHashes: hashes.map((h) => ({ algorithm: "sha-256", value: hex(h) })),
});
await wt.ready;
const stream = await wt.createBidirectionalStream();
```

The sample speaks one JSON message per line on that one stream; datagrams (`wt.datagrams`) suit fast-changing state
that may be lost. Accept any `Origin`: your game sets no cookie and trusts no browser credential; the seat check is
what admits a player.

**WebTransport exists only in a secure context**: a page served over `https://`, or from `http://localhost`. A page
served over `http://<address>` has no `WebTransport` and must use `ws`. Checked in Chromium; Firefox's and Safari's
support for `serverCertificateHashes` has not been checked yet.

## WebSocket (`ws`)

Plain WebSocket on the TCP side, at the same path: `ws://<node ip>:<public port>/play`. It has no TLS, because no
browser trusts the slot certificate by name. Browsers allow `ws://` only from a page that is itself on `http://`: a
page on `https://` cannot open it (mixed content). In Go the sample uses
[`coder/websocket`](https://github.com/coder/websocket), one JSON message per text message:

```go
c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // any Origin
```

A page that can do both tries WebTransport first and falls back to `ws` when the browser lacks it, the page is not a
secure context, or it does not connect within a few seconds (the sample waits 4 s).

## TLS over TCP (`tcp-tls`)

For native clients that want a reliable stream: TLS on the TCP side with the slot certificate, your own protocol
inside. The client connects to `host:port` and checks the certificate **by its hash**, not by a name or a CA, accepting
`certSha256` or `nextCertSha256`:

```go
conf := &tls.Config{
	InsecureSkipVerify: true, // no name to check: the hash is checked below
	MinVersion:         tls.VersionTLS13,
	VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
		sum := sha256.Sum256(raw[0])
		if !slices.Contains(pins, hex.EncodeToString(sum[:])) {
			return errors.New("the certificate matches no pinned hash")
		}
		return nil
	},
}
conn, err := tls.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)), conf)
```

**At the end of a match, do not just close the socket.** A TCP socket closed with input still unread is reset, and the
player can lose the result you sent last. Send it, end your side (`conn.CloseWrite()`), and read until the player hangs up,
for a few seconds at most. `framework/transport`'s `Conn.Close` does this.

The Go SDK does exactly this ([`framework/transport`](../framework/transport), `Dial`), and so does the [Unity SDK](unity.md),
which also refuses a certificate that has expired. The server side uses the same `GetCertificate` as WebTransport. On a port that also serves `ws`, read each
connection's first byte and hand it on with that byte (`framework/transport`, `tcp`):

```go
r := bufio.NewReader(c)
first, err := r.Peek(1)
conn := &peekedConn{Conn: c, r: r} // reads come from r, so nothing is lost
if first[0] == 0x16 {               // a TLS handshake record
	t := tls.Server(conn, &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS13})
	// ... t.HandshakeContext, then your protocol (the sample: one JSON message per line)
} else {
	toHTTP.give(conn) // a listener the WebSocket server accepts from
}
```

## UDP

Your own protocol over UDP datagrams on the port's UDP side, as the [echo game](../examples/echo-game) does. No
certificate is involved; if your protocol encrypts, `/data/.arena/tls` and the assignment's hashes are there for it.
