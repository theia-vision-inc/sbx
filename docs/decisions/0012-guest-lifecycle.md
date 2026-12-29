# 0012 — The guest prepares with no secrets, seeds once, and takes its launch config later through a provider hook

## Context

Plan B.3 builds a prepared snapshot: boot the image, seed it, wait for ready, and capture memory and disk, so a new sandbox on a memory-snapshot provider is ready in 20 s or less with its services already running (A.3). The snapshot is shared by every sandbox launched from it, so it must hold no secrets (A.6), yet the services in it are running and each sandbox needs its own secrets, id and agent token. The guest agent of [ADR 0006](0006-guest-agent.md) read its launch config once at boot, which a restored guest never repeats, and it never ran `seed`. Docker writes a container's environment to `/var/lib/docker/containers/*/config.v2.json` and a process keeps its environment in memory, so services started with secrets put them in any snapshot taken after. AWS Lambda MicroVMs, the one memory-snapshot provider, signal the guest over HTTP on the image's hooks port: the image build waits on a ready hook before it snapshots, and each launch posts a run hook carrying the payload the provider set. Theia's reference guest answers both hooks and applies its launch settings to a stack that is already running.

## Decision

- **The agent can start prepared.** With a nil `Config.Launch` (the binary's `--hooks` without `--launch`, or `SBX_AGENT_TOKEN` set in its environment, which reads no launch file and makes that token `Config.Token`), [`agent.Serve`](../../agent/README.md) starts prepared: services start with the spec's `env`, `SBX_ID` and `SBX_DOMAIN` empty and no secrets, so nothing secret exists in the guest, its memory or its disk until a launch config arrives, and a snapshot taken in prepare holds none.
- **The seed runs once, before the first ready check.** At boot the agent runs the spec's `seed` with no launch value (no secret, no launch `env`, `SBX_ID` and `SBX_DOMAIN` empty), whether it booted with a launch config or is delivered one while the seed runs, so a seed behaves the same on every provider and one that passes on a cold boot passes in the image build; then it runs the ready check; success is recorded as `<state>/seeded` (`--state`, default `/var/lib/sbx`), so a cold boot of an already-seeded disk skips it and a restored snapshot, past the seed in memory, never repeats it. A failed seed is logged with its exit code and the last 4 KiB of its combined stdout and stderr, which holds the step that failed unless the seed prints more than that after it, and leaves the sandbox neither prepared nor ready, because a stack missing its data is not one to snapshot or hand out. A failed marker write is logged and the agent carries on; the cost is a second seed on a later cold boot of that disk.
- **The launch config is delivered through the agent's Go API.** `Agent.Deliver(Launch)` checks its secrets are exactly the spec's, takes it once (a second gets `ErrDelivered`), starts a new ready generation at once, waits for a seed still running, then restarts every process service and recreates every container concurrently (`docker stop` with 5 s to exit, `docker rm` and `docker run` with the new environment, abandoning a start still in progress) and re-runs ready. Every command after delivery, exec and deploy included, gets the new environment, and the token check reads the delivered `agent_token`. A boot with a launch config is the same agent already delivered, so cold-boot providers keep [ADR 0006](0006-guest-agent.md)'s flow plus the seed.
- **`/healthz` is ready only once the launch config has arrived** and the ready check has passed since then (or since the last deploy). `Agent.Prepared` is the separate answer for an image build: seeded, and the ready check passed since boot; `/healthz` carries it as `prepared` beside `ready`, and `Client.Prepared` reads it, for a provider that prepares over the agent's API rather than through hooks. A failed image load sets `load_error` with the archive path, its `image.pull` ref when the filename matches the builder’s `<index>.tar`, and Docker’s last stderr line if any, or the directory error if the agent cannot read the images directory. `Client.Prepared` returns it as a `*LoadError`. A failed seed is also carried, as `seed_error` with its exit code and last output line, or the error that stopped it when it could not start or did not finish cleanly, which `Client.Prepared` returns as a `*SeedError`, so a provider waiting for prepared stops at once with the reason instead of waiting out its timeout. A restored guest therefore never reports ready on the strength of the image build's check, before AWS has delivered its launch config.
- **Provider hooks live in the provider's tree, mounted by the agent.** `agent.Config.Hooks` receives the `*Agent` and returns a handler the agent serves under its own routes and token check. [`provider/lambdamicrovm/guest`](../../provider/lambdamicrovm/guest/README.md) imports no AWS SDK and answers `POST /aws/lambda-microvms/runtime/v1/ready` with 200 once prepared and 503 before, and `POST …/run` by decoding `{"microvmId", "runHookPayload"}`, taking the payload as the launch config with its `id` set to `microvmId`, delivering it and answering 200 at once, because the provider's launch waits on `/healthz` for ready. A repeat is AWS retrying and answers 200 without delivering again; a MicroVM's hooks reach only its own guest, so no other MicroVM's run hook arrives. `sbx-agent --hooks lambda-microvm` selects it; `agent` and the CLI never name a provider.
- **The agent bridges any guest port.** At `/tcp/<port>`, for any port 1-65535, the agent serves `bridge.Handler("127.0.0.1:<port>", "")` from [`ingress/bridge`](../../ingress/bridge/README.md) behind its token check, which covers every path, so a provider whose route to a port is the agent's port (AWS's ingress, or Vercel's URL for 19080) reaches it without a second credential ([ADR 0006](0006-guest-agent.md)).
- **As PID 1, `sbx-agent` is its own init.** An image whose ENTRYPOINT is the agent with no init leaves orphans that nothing reaps, so when `os.Getpid() == 1` the binary starts itself again as the agent, forwards SIGTERM, SIGINT and SIGHUP to it, reaps every child with `wait4(-1)`, and exits with the agent's status. The agent stops its services on each of those signals, so a forwarded one never leaves them running. The agent itself never reaps by pid -1, which would steal the exit status its own `exec.Cmd` waits for.
- **The capture is the provider's.** The guest's part is to be ready to snapshot (prepared, no secrets) and to take its launch config after restore. AWS's image build takes the memory snapshot once the ready hook answers 200 and restores it on every launch; vercel has no memory snapshot but snapshots the filesystem of a guest started with `SBX_AGENT_TOKEN` once `/healthz` reports it prepared, and boots every sandbox from that disk with `--launch`, so the marker skips the seed ([ADR 0007](0007-vercel-provider.md)); modal and local have neither, so every sandbox there cold-boots with `--launch` and seeds. Within this repository the 20 s target is proved for the guest half: a prepared agent, with process services and with containers through a fake `docker`, is ready well inside 20 s of its launch config, with every service restarted holding the secret, the seed not re-run and no secret on disk before delivery. The restore time itself is AWS's, so it is measured on AWS.

## Consequences

- Delivery restarts every service at once, so a restored sandbox pays one restart of its stack, not a cold boot: the slowest service's stop and start plus the ready check, which is what the 20 s target is spent on.
- A recreated container starts from its image, so what a seed writes into a container's writable layer or into an anonymous volume its image declares (postgres's data directory, say) is gone after delivery, and the seed marker keeps it from being seeded again. Container state a seed writes must live in a spec `volumes` bind mount, which the recreate keeps.
- The seed and the boot's ready check run without launch values, and prepared means both passed, so a project's `ready` must pass without secrets as well as with them. A step that needs launch values belongs in a service or the deploy command, which run after delivery; Theia's WorkOS seed is such a step.
- A prepared agent with no `Config.Token` has an open API until delivery, which is how AWS runs it: AWS fronts port 19080 with its own authenticated ingress and reaches the guest only through its hooks during the image build. A provider whose route to the guest is public prepares with a token in the agent's environment, which also starts it prepared, which the agent unsets before starting anything, so the token never reaches a service, the seed, the disk or a snapshot ([ADR 0007](0007-vercel-provider.md)).
- A deploy and a delivery may overlap; both restart the process services, each read the launch config of the moment, and the later ready generation decides `/healthz`.
- A guest that delivers after a failed seed still reaches ready on delivery, since only the boot's ready check waits on the seed; on AWS that cannot happen, because the image build never snapshots a guest whose ready hook never answered.
- The bridge package imports only the WebSocket library, so `sbx-agent` links neither the ingress's ACME client nor the AWS SDK.

## Alternatives

- **Snapshot with secrets, then rotate them on restore.** Every sandbox would start from memory holding another sandbox's (or a build-time) secret, and anything the snapshot captured, process memory or Docker's container state, would keep it; plan A.6 forbids it.
- **Read the launch config from a file after restore.** The guest would poll for a file some agent of the provider writes, which AWS has no way to do; its run hook is the delivery channel, and a Go call from the hook keeps the agent the one place that validates and applies a launch config.
- **Recreate a container with `--volumes-from` the old one.** It keeps anonymous volumes, but adds a rename and two docker calls to every delivery and still loses the writable layer; a bind mount keeps both and is already in the spec.
- **Restart only the services that name secrets.** The spec does not say which services read which secrets, the launch `env`, `SBX_ID` and `SBX_DOMAIN` reach every service, and one restart of the stack is inside the 20 s budget.
- **systemd units or a separate init (tini, dumb-init).** systemd is not PID 1 in every base image and would still need the agent beside it ([ADR 0006](0006-guest-agent.md)); tini or dumb-init would be one more binary for the image builder to place and pin, for a loop of a dozen lines the agent's own binary can run.
- **A reaper goroutine inside the agent process.** Reaping any child from the agent's own process races `exec.Cmd.Wait` for its services and commands, which then fail with "no child processes"; a separate parent process reaps without that race.
- **A run hook that answers once ready.** It would hold AWS's hook open with a deadline under Lambda's 60 s cap and a poll of its own, while the provider's launch already waits on `/healthz`; answering on delivery keeps one readiness wait.
- **Provider hooks in the `agent` package.** The agent would carry provider names and payload shapes; a provider subpackage the binary selects keeps provider differences in the provider.

## History

### 2026-12-29 — `/healthz` reports image load failures (THE-1546)

**Was.** A failed image load stopped boot and logged the error without exposing it to the client.

**Why then.** The boot sequence only needed to know whether to run the seed.

**Why changed.** A provider polling for preparation could not distinguish a rejected archive from one still loading.

### 2026-12-04 — `/healthz` carries a failed seed as `seed_error` (THE-1437)

**Was.** A failed seed was only logged on the guest's stderr, and `/healthz` kept answering `prepared: false`.

**Why then.** A failed seed leaves the sandbox neither prepared nor ready, and the providers' waits time out on that.

**Why changed.** On Vercel the prepare's wait is 40 minutes and the guest's stderr never reaches the person publishing, so a failed seed cost the whole timeout and reported no reason.

### 2026-12-04 — A failed seed logs the tail of its output (THE-1441)

**Was.** A failed seed was logged with its exit code and last output line.

**Why then.** One line was enough to show the error.

**Why changed.** The last line was often a trailer from a later tool, not the step that failed, so the log could not say which seed step broke.

### 2026-12-02 — `SBX_AGENT_TOKEN` starts the agent prepared, replacing `--prepared` (THE-1372)

**Was.** `--prepared` started the agent prepared and required `SBX_AGENT_TOKEN`; Vercel inserted the flag right after the first word of `Agent`.

**Why then.** A flag named the mode beside the other start flags.

**Why changed.** Inserting a flag after the first word breaks an `Agent` that is a wrapper, such as a shell that execs the agent, and the token was already required for that mode alone, so its presence selects the mode and the configured command runs unchanged.

### 2026-12-02 — `--prepared` and `prepared` in `/healthz`, for a provider that snapshots a disk (THE-1372)

**Was.** Only `--hooks` without `--launch` started the agent prepared, with no token, and only the Lambda MicroVM ready hook reported `Agent.Prepared`; `/healthz` carried `ready` alone.

**Why then.** AWS was the one provider that captured a prepared guest, and it reads prepare through its hook.

**Why changed.** Vercel prepares by snapshotting the filesystem of a guest it reaches only over the agent's public API, so it needs to start the agent prepared without hooks, guarded by a token no launch config carries, and to read prepare from `/healthz`.

### 2026-12-01 — the seed gets no launch value, and delivery stops containers gracefully and restarts services concurrently (THE-1372)

**Was.** The seed read the launch config of the moment, so a cold boot with `--launch`, or a delivery that landed before the seed started, gave it the secrets; delivery recreated containers with `docker rm --force` and restarted services one after another; and the agent died on SIGHUP, which the PID 1 supervisor forwarded, leaving its services running.

**Why then.** The seed shared every command's environment rule, and the restarts were written as one loop.

**Why changed.** What a seed could read depended on the provider, so a seed that passed on vercel, modal or local failed the Lambda image build; `rm --force` SIGKILLed a container mid-write; serial restarts spent the 20 s budget on the sum of the services' stops instead of the slowest; and a forwarded SIGHUP should stop the agent as SIGTERM does.
