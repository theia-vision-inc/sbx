# 0006 — A guest agent supervises the services and serves ready, exec, logs and deploy on port 19080

## Context

Every provider boots the same sandbox image, and something inside it has to turn the spec into a running stack: start each service as a process or a container, inject the secrets and per-sandbox config that must never be baked into the image, decide when the sandbox is ready, put new project files live for `sbx deploy`, and answer `exec` and `logs` for the provider interface. Providers differ in how they reach the guest (AWS's MicroVM ingress with a port-scoped token, a local port forward, a hosted SDK), so the guest side has to be one plain HTTP surface they all can front. Theia's reference is a Python deploy listener on 19080 beside a boot script that drives its stack; sbx needs the same for any spec, in the single static Go binary the project ships.

## Decision

[`agent`](../../agent/README.md) is one Go package with the server and its client, and [`cmd/sbx-agent`](../../cmd/sbx-agent/README.md) is the binary the image starts.

- **One HTTP API on guest port 19080**: `GET /healthz`, `POST /exec`, `GET /logs`, `POST /deploy`, with NDJSON streams for everything that produces output over time. An exec chunk holds back a trailing partial UTF-8 character until the next read, so a character split across pipe reads arrives whole; output that is not UTF-8 is not carried intact, because chunks are JSON strings. Plain HTTP, because the provider's ingress authenticates the port; a provider without one sets `agent_token` in the launch config, and every request, on every path, must then carry `X-Sbx-Agent-Token`, compared in constant time, or gets 403. The same listener serves a TCP-over-WebSocket bridge at `/tcp/<port>` to any guest port 1-65535, behind the same authentication as `/exec`, so `sbx forward` reaches a guest service the spec does not publish while the public ingress still resolves only the spec's ports, and any provider guest hooks the binary mounts ([ADR 0012](0012-guest-lifecycle.md)).
- **The launch config is the only source of secrets.** The agent reads `/run/sbx/launch.json` (or `--launch`) at boot and refuses to start unless its `secrets` names are exactly the spec's; a prepared agent instead gets it later through `Agent.Deliver`, with the same check ([ADR 0012](0012-guest-lifecycle.md)). Values travel only in process environments: each service, the ready command, the deploy command and every exec get the agent's environment plus `SBX_ID`, `SBX_DOMAIN`, the service's `env`, the launch `env`, the secrets and an exec's own `env`, later entries winning, read from the launch config the agent holds when the process starts. The deploy command also gets `SBX_REVISION`, the revision its deploy names, so it can record or report what it puts live, and that value wins over any other `SBX_REVISION`; the agent sets it for no other process, so a service, ready or exec sees one only when its own environment sources name it. The seed gets no launch value, as in prepare, so it runs the same on every provider ([ADR 0012](0012-guest-lifecycle.md)). A container gets them as `docker run --env NAME` with the value in the docker CLI's environment, so no value appears on a command line. The agent logs names, programs and exit codes, never values, and writes nothing to disk but the project files and, in its state directory (`Config.State`, required), its seed marker and the record of the files the last deploy delivered.
- **Process services are supervised by the agent.** Each runs in its own process group from the project directory; it restarts on a deploy and on delivery, and when it exits the agent restarts it after 1 s, a fixed delay because a crash loop in a sandbox costs one process start a second and nobody reads a backoff curve, and stopping sends SIGTERM to the group, then SIGKILL after 5 s. Output lines go into a bounded per-service buffer of the last 1000 lines that `/logs` serves and follows; a follower that falls 256 lines behind loses lines rather than stalling the service.
- **Container services are Docker's to supervise.** The agent stops any leftover `sbx-<service>` with `docker stop --time 5`, the SIGTERM and 5 s a process service gets, removes it and runs `docker run --detach --name sbx-<service> --restart unless-stopped --network host`, with `--volume` per spec volume; host networking keeps every service on guest loopback, where the ready check and the ingress bridges expect it. `/logs` streams `docker logs --tail 1000`, the same window a process service keeps, so docker's own error reaches the reader as a `stderr` line. The agent runs the `docker` CLI found on `PATH`, and its failures are one error type holding the command and its last stderr line; tests put a fake `docker` on `PATH` rather than the agent carrying a seam only they use. Containers start in the background after the API is serving, and one that fails to start is logged and retried every second until docker runs it, so a daemon that comes up after the agent costs a retry rather than the sandbox, and `exec` and `logs` can diagnose a sandbox that never turns ready. Delivery recreates each container with the new environment, abandoning a start still in progress; the recreate starts from the image, so container state a seed writes must live in a spec `volumes` bind mount ([ADR 0012](0012-guest-lifecycle.md)).
- **The agent starts `dockerd` when no daemon answers.** Docker in the guest is the default, but a provider that runs the guest command itself (Vercel, Modal) or an image whose ENTRYPOINT is `sbx-agent` (Lambda MicroVMs, local) starts nothing else. So when the spec has container services or `image.pull` and `docker version` reaches no daemon, the agent starts `dockerd --pidfile <state>/docker.pid` from `PATH`, supervised like a process service (restarted 1 s after it exits, stopped with the agent), first removing that pid file, since a disk restored from a snapshot taken with `dockerd` running holds one naming a pid that a process of the new boot may hold, and `dockerd` refuses to start over a live pid; the pid file lives in the agent's state directory, where the agent knows its path; the agent waits until `docker version` answers before the first `docker run`; a guest with no `dockerd` logs that as the reason its containers cannot start. The guest image ships Docker Engine whenever the spec has container services or `image.pull`. A spec with neither never calls docker.
- **Pulled images load before the seed.** The image holds each `image.pull` ref as an OCI layout archive under `/sbx/images` ([ADR 0002](0002-image-builder.md)), or the directory `sbx-agent --images` names. When the spec has `image.pull`, the agent waits for the daemon, and unless `docker image inspect` finds every pulled ref already in Docker, as on a disk restored from a Vercel snapshot, runs `docker load -i` on every file in that directory in name order, and only then starts container services and runs the seed, so a seed or a container that uses a pulled ref finds it without registry access. A load that fails fails the boot as a failed seed does: the error and docker's last stderr line are logged, the seed never runs, and the sandbox is never prepared or ready.
- **Ready is the spec's ready command exiting 0** since the launch config arrived (at boot, or on delivery to a prepared agent, after the seed) or since the last deploy, retried every 500 ms on the agent's own context until it passes, with no timeout: whoever polls `/healthz` (a provider's launch wait, a CI job) owns the deadline, and a stack that comes up late still turns ready. A failing check logs `Ready check failed` with the last line the command printed on stdout or stderr, from the last 4 KiB of its output (its error when it printed none), every launch secret value in it replaced by `[redacted]`, whenever that reason differs from the last one the check logged; a check that keeps failing the same way logs once, while one whose line changes every poll, such as one carrying a timestamp, logs every poll. A check a deploy superseded or the agent's shutdown interrupted logs nothing. The output goes through a pipe the agent drains after it kills the command's process group, so a child the command leaves running in the background cannot hold a passing check open. A deploy starts a new ready generation, so a check still running from before it can never mark the new code ready, and its handler only waits on that generation's check, which keeps running if the deploy's client leaves.
- **Deploy swaps project files in place.** One deploy at a time; another gets 409, and a deploy frees its slot before its final line, so the next one can follow as soon as the client reads the result. The gzip tar body is extracted as it arrives, before the first progress line, because Go's HTTP/1 server closes the request body once the response starts. Each entry meets the rules of Python tarfile's `data` filter, except that hard links are refused too: absolute or escaping paths and symlinks that leave the project directory are refused, only files, directories and symlinks are accepted, and files keep only `0755` mode bits plus owner read and write, and their archive modification times, so an mtime-driven deploy command such as `make` redoes only the work whose inputs changed. Extraction goes through `os.Root`, and the two steps it lacked in Go 1.24, when extraction was written, creating a symlink and setting a file's times, go through a path resolved and checked to be inside the project, so no write follows an existing symlink out of the project; Go 1.25's `Root.Symlink` and `Root.Chtimes` could take over both. sbx builds the archive itself and never emits a hard link, so accepting them would only add code. Once the archive is unpacked, the agent removes every file and symlink the last unpacked archive delivered whose location, with the symlinks in its parent directories resolved, this archive's entries and their parents do not also reach, through the same `os.Root`, so a file the new commit moved across an in-project symlink is never removed under its old name; it then records this archive's files and symlinks in `<state>/delivered`, NUL-separated so any filename round-trips. A file or symlink no deploy delivered (the image's own files, or what the seed, the deploy command or a service wrote) is never removed, a directory is never removed, so one a commit emptied stays empty, and the first deploy, with no record, removes nothing. The agent then runs the spec's deploy command, streaming its output as progress, restarts every process service, and waits for ready, ending with `{"revision"}` or `{"error"}`.
- **The client is the seam providers call.** `NewClient(baseURL, headers)` carries the provider's ingress headers and the agent token on every call, and `NewClientWith(baseURL, headers, client)` does the same through the caller's `*http.Client`, such as one trusting a provider's tunnel certificate; `Exec`, `Logs`, `Ready` and `Deploy` return one `*agent.Error` holding the HTTP status of a refusal, the sentence the agent reported, or the transport's cause.

## Consequences

- A file a deploy delivered and a later commit deleted leaves the sandbox on the next deploy, so a deleted migration or route does not linger. A file the image carried that a commit deleted before the sandbox's first deploy stays until `sbx publish` builds a new image, because no deploy delivered it; republish after deleting a file that matters. An archive refused partway leaves the entries before the refused one written and the record unchanged, so the next deploy that unpacks still removes what the last unpacked archive delivered; the deploy fails and the sandbox stays not ready.
- A failed deploy leaves the sandbox not ready until a later deploy passes its ready check, since the stack may be half updated; a client that leaves before the deploy command finishes fails the deploy, while one that leaves during the ready wait does not.
- Process services restart on every deploy; a container whose code comes from the project files is restarted by the project's deploy command (`docker restart sbx-<service>`), because its image does not change.
- An agent takes one launch config, at boot or by delivery; a sandbox restored from a snapshot gets its own through its provider's hook ([ADR 0012](0012-guest-lifecycle.md)).
- Docker keeps a container's environment in its own state on the guest disk; that disk belongs to the running sandbox, never to the image the builder pushes.
- The agent and its process control are Unix-only (process groups and signals), which matches every guest and every host the CLI targets.

## Alternatives

- **systemd units generated from the spec.** systemd restarts and logs services well, but not every base image runs it as PID 1 (a container-built image or a devcontainer often does not), and exec, deploy and the ready report still need an API, so the agent would exist anyway with systemd beside it.
- **supervisord or s6.** Both supervise processes, but each is another runtime in every image (Python for supervisord), neither serves exec or deploy, and s6's service directories would be generated from the spec just as the agent reads it directly.
- **Docker's restart policy for every service.** It covers containers, which is why containers use it, but process services built into the image have no Docker around them, and Docker is supported, not required.
- **gRPC or a WebSocket protocol.** Streaming NDJSON over plain HTTP passes through every provider ingress, including AWS's MicroVM ingress, and needs nothing beyond the standard library on either side.
- **Writing secrets into an env file the services source.** It puts values on the guest disk and in every snapshot taken after boot; process environments hold them only in memory.
- **Extracting with a library such as `mholt/archives`.** It unpacks many formats but does not apply tarfile's `data` rules; the standard library's `archive/tar` with `os.Root` enforces them in one small function.

## History

### 2026-12-04 — A failing ready check logs its reason (THE-1444)

**Was.** The ready command ran with its output discarded, and only a pass was logged.

**Why then.** Ready was a yes or no that whoever polled `/healthz` acted on.

**Why changed.** A check that kept failing left a launch or deploy timing out with no reason in the sandbox's logs.

### 2026-12-02 — a deploy removes the files its commit deleted, and every agent has a state directory (THE-1372)

**Was.** A deploy overlaid the archive: a file the commit deleted stayed in the project directory until the deploy command removed it, and only a spec with a seed, containers or pulled images needed `Config.State`.

**Why then.** The deploy command could clean up, and the agent kept no record of what a deploy had put there.

**Why changed.** A deleted file left behind, such as a migration or a route, still ran in the sandbox, and a deploy command cannot tell a file a commit deleted from one the image or the seed made; the agent records what each deploy delivered so it removes only those, and that record needs the state directory on every agent.

### 2026-12-02 — the deploy command gets `SBX_REVISION` (THE-1372)

**Was.** The deploy command got the same environment as every other command, and the revision a deploy named appeared only in the agent's log and its final line.

**Why then.** No deploy command needed to know which revision it was putting live.

**Why changed.** A deploy command that records or reports the revision it puts live, such as a build stamp the app serves, had no way to learn it; only the deploy command gets it, because a service outlives the deploy that started it.

### 2026-12-02 — the bridge reaches any guest port, not only the spec's (THE-1372)

**Was.** The agent mounted `/tcp/<port>` only for each spec port's `guest` and answered 404 for any other port.

**Why then.** The bridge's one caller was the ingress, which routes only the spec's public names.

**Why changed.** `sbx forward` exists to reach a guest service the spec does not publish, such as Chrome's debugging port, and anyone who can call the bridge can already run any command through `/exec`, so limiting it to spec ports protected nothing.

### 2026-12-02 — `dockerd`'s pid file lives in the state directory and a stale one is removed (THE-1372)

**Was.** The agent started `dockerd` with no flags, so its pid file was `/var/run/docker.pid`, and a spec with containers ran without a state directory.

**Why then.** Every boot started from a fresh disk, where no pid file existed.

**Why changed.** A sandbox booted from a filesystem snapshot taken with `dockerd` running keeps `/var/run/docker.pid`, and `dockerd` refused to start over it ([ADR 0007](0007-vercel-provider.md)); a pid file at a path the agent controls can be cleared before each start and tested without root.

### 2026-12-02 — Docker starts for pulled images, which load before the seed (THE-1372)

**Was.** The agent started Docker only for container services, and `image.pull` images reached the guest through nothing the agent did.

**Why then.** The specs the agent ran used pulled images only as service images, which `docker run` fetched from the registry.

**Why changed.** Theia's dev sandbox seeds with images it never runs as services and must not depend on a registry at boot, so the image carries them and the agent loads them before anything needs them.

### 2026-12-01 — the seed gets no launch value, containers stop gracefully, and the agent starts `dockerd` (THE-1372)

**Was.** The seed got the same environment as every other command, so with a launch config at boot it saw the secrets; the agent recreated a container with `docker rm --force`; and it relied on something else in the guest to start the Docker daemon.

**Why then.** One environment rule for every command was the simplest statement, `rm --force` was the one call that cleared a leftover container whatever its state, and the plan's guests were expected to run Docker as a system service.

**Why changed.** A seed that read a secret passed on cold-boot providers and failed in the Lambda image build, which prepares with none ([ADR 0012](0012-guest-lifecycle.md)); `rm --force` SIGKILLed a container mid-write; and nothing starts `dockerd` on a provider that runs the guest command itself or in an image whose ENTRYPOINT is the agent, so container services never started there.
