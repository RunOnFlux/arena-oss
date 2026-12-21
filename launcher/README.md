# Launcher

The entrypoint of FluxArena's runtime images (`runtime-go`, then `runtime-ts` and `runtime-native`): it runs a
studio's server code, uploaded as a [bundle](bundle), on Flux nodes, beside our agent, under limits the code
cannot lift (arena plan P2.8 D8–D12, T03, T04, T35).

**Status: in development.** The bundle format, the sandbox, the process's life and the wire to the agent
(`/launcher/v1/` with `LAUNCHER_KEY`, [`api/launcher.yaml`](api/launcher.yaml)) are built and tested; the command that
runs in the images and the images themselves come next (arena plan P2.8 T05, T10).

| Part | Where |
| --- | --- |
| The bundle: format, writer, capped reader | [`bundle/`](bundle) |
| The manifest's JSON Schema, for services that never open a bundle | [`bundle/schema/`](bundle/schema) |
| The wire to the agent: desired state, reports, log lines, the key | [`api/`](api) ([`launcher.yaml`](api/launcher.yaml)) |
| The sandbox: user, capabilities, no new privileges, call filter, limits, Landlock, the volume | [`sandbox/`](sandbox) |
| The process's life: desired state, start, stop, restart, backoff, crash loop, output, reaping | [`state.go`](state.go), [`launcher.go`](launcher.go) |
| The hostile-code corpus | [`hostile/`](hostile) |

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
  and, on `runtime-go`, `GOMEMLIMIT` and `GOMAXPROCS` from the server's size unless the build sets them. A build's
  variable may not start with `ARENA_`, `AGENT_`, `FLUX_`, `SLOT_`, `LAUNCHER_` or `LD_`, nor replace `HOME`,
  `TMPDIR`, `PATH`, `GAME_LOG_DIR` or `GAME_DUMP_DIR`.
- It reads the slot secret and certificate from `/data/.arena/` as any game does.
- Stopping: SIGTERM to its process group, then SIGKILL to every process of its user after the grace. Exit code 0:
  started again at once (exit and restart). Any other exit: started again after a backoff that doubles; too many
  crashes in a window and it is reported failed.
- What it prints on stdout and stderr goes to the agent as log lines, cut at a line length and dropped (and counted)
  when it prints faster than they can be sent; nothing reaches Docker's log.
- It may open Unix, IPv4 and IPv6 sockets, not raw or packet sockets, and may not trace processes, mount, make
  namespaces, use kernel keys, BPF, perf events, `io_uring`, System V IPC or POSIX message queues (the full list:
  `sandbox.RefusedCalls`). It is first in line for the kernel's out-of-memory killer. On `runtime-go` the entry must
  be a static linux/amd64 binary, as `arena build` makes it.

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
| TM18–TM20, TM23 (shared servers) | Not built: shared pools stay off (arena plan P2.8 Q2) |

The process's life (arena plan P2.8 L1–L10): `TestLauncher/start-stop`, `/exit0-restarts`, `/crash-backoff`,
`/crash-loop-reported`, `/zombies-reaped`, `/keeps-running-without-agent`.

The call filter and the Landlock rules are a **baseline**: their final form follows the measurement of what Flux
nodes give a container (arena plan P2.8 Q1, the probe in [`../images/probe`](../images/probe)) and Unity's needs.
