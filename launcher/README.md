# Launcher

The entrypoint of FluxArena's runtime images (`runtime`, and `runtime-go` before it): it runs a
studio's server code, uploaded as a [bundle](bundle), on Flux nodes, beside our agent, under limits the code
cannot lift (arena plan P2.8 D8–D12, T03, T04, T35).

**Status: in development.** The bundle format, the sandbox, the process's life, the wire to the agent
(`/launcher/v1/` with `LAUNCHER_KEY`, [`api/launcher.yaml`](api/launcher.yaml)), the agent's side of it
([`agent/code`](../agent/code)), the command ([`cmd/launcher`](cmd/launcher)) and the images are built and tested;
TypeScript comes later.

| Part | Where |
| --- | --- |
| The bundle: format, writer, capped reader | [`bundle/`](bundle) |
| The manifest's JSON Schema, for services that never open a bundle | [`bundle/schema/`](bundle/schema) |
| The wire to the agent: desired state, reports, log lines, the key | [`api/`](api) ([`launcher.yaml`](api/launcher.yaml)) |
| What a native server may be and need, checked by `arena build` and here from its files, never by running it | [`native/`](native) |
| The sandbox: user, capabilities, no new privileges, call filter, limits, Landlock, the volume | [`sandbox/`](sandbox) |
| The process's life: desired state, start, stop, restart, backoff, crash loop, output, reaping | [`state.go`](state.go), [`launcher.go`](launcher.go) |
| The hostile-code corpus | [`hostile/`](hostile) |
| The command the images run: the key and the agent's address from the environment | [`cmd/launcher/`](cmd/launcher) |
| The agent's side: fetch by link, check the SHA-256, unpack, cache, copy, serve the desired state | [`../agent/code/`](../agent/code) |
| The runtime image, for Go and native Linux servers | [`../images/runtime/`](../images/runtime) |
| The Go runtime image, for servers that have it still | [`../images/runtime-go/`](../images/runtime-go) |

## What your server finds on a runtime (the process contract)

Arena plan P2.8 D10, D28. This is what code built with `arena build` may rely on, `runtimeApi` 1.

- It runs as an unprivileged user drawn for the game (never root), with no other group and no capability, and
  cannot gain any: setuid files and file capabilities give nothing.
- Its working directory is `/data/home`. It may write only `/data/home`, `/data/tmp`, `/data/logs` and
  `/data/crash`; the volume's root, `/data/.arena/` (where its code and the agent's files are) and the image are
  read-only to it.
- Its environment is exactly: `ARENA_PORTS` (the ports to listen on, comma-separated, as many as the build
  declares), `ARENA_DATA_DIR` (`/data/home`), `AGENT_URL`, `FLUX_APP_NAME`, `HOME` (`/data/home`), `TMPDIR`
  (`/data/tmp`), `GAME_LOG_DIR` (`/data/logs`), `GAME_DUMP_DIR` (`/data/crash`), `PATH`, the build's own variables
  and, for a Go server, `GOMEMLIMIT` and `GOMAXPROCS` from the server's size unless the build sets them; for a native one,
  `LD_LIBRARY_PATH`, the folder of its program. A build's
  variable may not start with `ARENA_`, `AGENT_`, `FLUX_`, `SLOT_`, `LAUNCHER_` or `LD_`, nor replace `HOME`,
  `TMPDIR`, `PATH`, `GAME_LOG_DIR` or `GAME_DUMP_DIR`.
- It reads the slot secret and certificate from `/data/.arena/` as any game does: on a runtime those files are its
  user's and the folders root's, so it never writes `.arena/ready` or `.arena/ended`: it speaks the agent API (contract
  level 1 or higher, arena plan P2.8 Q16) or, at level 0, exits when its match is over.
- Without a valid `LAUNCHER_KEY` and `AGENT_URL` the launcher runs no code: it logs why and waits to be stopped.
- Stopping: SIGTERM to its process group, then SIGKILL to every process of its user after the grace. Exit code 0:
  started again at once (exit and restart). Any other exit: started again after a backoff that doubles; too many
  crashes in a window and it is reported failed.
- What it prints on stdout and stderr goes to the agent as log lines, cut at a line length and dropped (and counted)
  when it prints faster than they can be sent; nothing reaches Docker's log.
- It may open Unix, IPv4 and IPv6 sockets, not raw or packet sockets, and may not trace processes, mount, make
  namespaces, use kernel keys, BPF, perf events, `io_uring`, System V IPC or POSIX message queues (the full list:
  `sandbox.RefusedCalls`). It is first in line for the kernel's out-of-memory killer. A Go server's entry must
  be a static linux/amd64 binary, as `arena build` makes it; a native server's is described below.

## Native servers

Arena plan P2.8 container lending D24, D25, `runtime` `native` at `runtimeApi` 1: a server in C, C++, .NET, Godot or another
engine, on the image [`runtime`](../images/runtime). It has the process contract above, and:

- Its entry is an ELF program for linux/amd64, static or with the image's loader, `/lib64/ld-linux-x86-64.so.2`. It is not a
  script: the image has no shell, and no program but the launcher.
- The image has the C library (glibc 2.41, whose names, time zones and CA certificates work as on Debian), the C and C++
  runtimes (GCC 14's `libgcc_s` and `libstdc++`), zlib, zstd and OpenSSL 3 (`libssl`, `libcrypto`), and nothing else. Its
  locales are `C` and `C.UTF-8`. The exact list, and the newest version of each a program may ask for, is
  [`native.Libraries` and `native.Versions`](native/native.go).
- Any other library is in the bundle: in the folder of the entry, or where the program's own run path (`$ORIGIN/…`) says.
- `arena build` and the launcher check all of it from the program's header and its libraries', and never run it to find out.
  What a server loads by itself later, such as an engine's plugins, cannot be known: `arena build` only warns of one that is too
  new.

### What native servers ask for and do not get

Measured by `TestNativeCalls` ([`images/runtime/calls_test.go`](../images/runtime/calls_test.go)): each sample runs under the
sandbox with strace beside it, and the test fails when a row changes. Each does all of its work, so **the call filter is the
same for native servers as for Go ones**: nothing was let through for them.

| Sample | Refused by the filter | Refused by Docker | Looked for and not there | Memory at its peak |
| --- | --- | --- | --- | --- |
| C (`gcc`, with OpenSSL, names and time zones) | `clone3`, `AF_NETLINK` sockets | — | — | 7 MB |
| C++ (`g++`, threads, locale, random numbers) | `clone3` | — | — | 4 MB |
| .NET 10, self-contained ([`examples/dotnet-server`](../examples/dotnet-server)) | `clone3` | `get_mempolicy` | `liblttng-ust` (tracing) | 63 MB |
| Godot 4.8, dedicated server export | `clone3`, `AF_NETLINK` sockets | — | `libdbus-1`, `libfontconfig`, `libudev` (a desktop's) | 86 MB |

- `clone3` answers *not implemented*, and the C library starts its threads with `clone`, whose flags the filter can read.
- Without `AF_NETLINK` the C library cannot list the network's addresses. Names still resolve. A server that asks which
  addresses it has (`getifaddrs`) gets an error: listen on every address, as the contract asks.
- The missing libraries are optional: each server goes on without them.
- Unity and Unreal are not measured yet.

`ARENA_GODOT=1` lets the test download Godot's editor and Linux template, about 100 MB; without them its Godot row is skipped.

## Beside another game

A server's containers may work for different games, whose network they share. Then the agent names the TCP ports the game may
listen on (`tcpPorts`: the build's and the control API's) and, where the node's Landlock confines TCP (ABI 4, Linux 6.7), the
launcher keeps the game to them and reports `tcpConfined`. The call filter then also refuses the streams Landlock does not see:
Multipath TCP, SCTP and SMC. What it does not stop:

- UDP ports, and connections to the other container: today's kernels cannot confine them by port.
- A TCP socket that listens without having been bound: the kernel gives it a port of its choice and Landlock is not asked.
- Everything of this on a kernel without Landlock's ABI 4. The launcher says so in its log, and the agent in its announcements.

The launcher also counts what its container sent and received (`sentBytes`, `receivedBytes`, from `/proc/net/dev`, without
loopback) and reports it every `reportEvery`.

## The dev launcher

Built with the tag `devlauncher` (`go build -tags devlauncher ./launcher/cmd/launcher`), the launcher runs code with
no sandbox and without root, for `arena-dev`'s simulated fleet (arena plan P2.8 D24): the same control loop, API and
environment; the game runs as the launcher's own user in a process group of its own, which stands for its user when
it is stopped; the entry must be that user's. It says so in its log (`started version … with no sandbox
(devlauncher)`). The released launcher and the runtime images are built without the tag and have no switch for it.
`go test -tags devlauncher ./launcher/devtest/` tests it as a user other than root.

## The threat model, test by test

Every sandbox and corpus test runs as root in a container made as a Flux node makes one (Docker's defaults, a
world-writable volume at `/data`), through [`internal/rootrun`](internal/rootrun): `make test MOD=launcher` with
Docker. The threats are arena plan P2.8's.

| Threat | Tests |
| --- | --- |
| TM9 a hostile bundle attacks whoever unpacks it | `TestBundle/rejects` (a case per rule), `/caps`, `FuzzBundleRead` |
| TM12 studio code becomes root, or rewrites what root owns | `TestSandbox/user-and-capabilities`, `/no-new-privileges`, `/calls-refused`, `/writable-paths`, `/refuses-without-sandbox`; `TestEscape/TM12`; `TestFilter` |
| TM13 studio code attacks the launcher | `TestSandbox/cannot-signal-launcher`; `TestEscape/TM26` (it listens on nothing) |
| TM14 raw sockets, other families, namespaces | `TestSandbox/raw-socket`; `TestEscape/TM14`; `TestFilter` |
| TM16 exhaustion: processes, memory, files, disk, logs | `TestSandbox/limits`, `/fork-bomb`, `/oom-kills-game-not-launcher`; `TestLauncher/log-flood`, `/kills-every-descendant`; `TestEscape/TM16` |
| TM17 the game reads credentials it should not have | `TestSandbox/cannot-read-launcher-env`; `TestLauncher/env-scrubbed`; `TestEscape/TM17` |
| TM26 the launcher attacked through what it reads | `TestDesiredValidate`, `FuzzDesiredState`, `TestLauncher/bad-state`, `/bad-entry`; `TestEscape/TM26` |
| TM18–TM20, TM23 a game attacks the one in the server's other container | `TestEscape/neighbour/api`, `/volume`, `/secret`, `/signal`: the hostile game knows everything of the other but its keys, on a real agent with two launchers; `TestSandbox/tcp-bind`, `TestFilterTCPOnly`; in the agent, `TestAgentAPI`, `TestTwoTenants` |

The process's life (arena plan P2.8 L1–L10): `TestLauncher/start-stop`, `/exit0-restarts`, `/crash-backoff`,
`/crash-loop-reported`, `/zombies-reaped`, `/keeps-running-without-agent`.

The call filter and the Landlock rules are a **baseline**: their final form follows the measurement of what Flux
nodes give a container (arena plan P2.8 Q1, the probe in [`../images/probe`](../images/probe)) and Unity's needs.
