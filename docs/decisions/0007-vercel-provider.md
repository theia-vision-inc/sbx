# 0007 — vercel runs named, persistent Vercel Sandboxes over the REST API, cold-booted from a seeded filesystem snapshot

## Context

The first release runs the same project spec on Vercel Sandbox ([ADR 0004](0004-providers.md) has the interface). Vercel Sandbox runs each sandbox as a Firecracker microVM on Vercel's service. A sandbox is named and unique per project; each run of it is a session, capped at 45 minutes on Hobby and 24 hours on Pro and Enterprise; a persistent sandbox keeps its filesystem as a snapshot when its session stops and restores it on the next one. It keeps no memory, so every start is a cold boot. It starts from an OCI image in Vercel Container Registry (VCR), which serves Sandbox only `linux/amd64` and `linux/arm64` images it has prepared, and it takes its architecture from the image or snapshot it starts from; arm64 runs only in the `iad1` region. It runs no image `ENTRYPOINT` or `CMD`. Up to 15 ports in 1024–65535 are exposed, each as its own public HTTPS URL; there is no raw TCP. Docker and other privileged processes run in the guest.

Vercel ships SDKs for JavaScript (`@vercel/sandbox`) and Python, and no Go SDK. The sources for this provider are Vercel's REST reference (`vercel.com/docs/rest-api/sandboxes`, its pages for creating, getting, listing and deleting a named sandbox and for running a command), the `@vercel/sandbox` 5.0.0 package from the npm registry (`dist/api-client/api-client.js` for the endpoints and their bodies, `validators.js` for the response shapes, `base-client.js` and `sandbox.js` for the error body and its codes), and the Sandbox docs on images, regions, pricing and quotas and the VCR docs.

## Decision

[`vercel`](../../provider/vercel/README.md) implements `provider.Provider` over Vercel's REST API at `api.vercel.com`.

- **A small REST client, authenticated by an access token.** Every request carries `Authorization: Bearer $VERCEL_TOKEN` and `teamId=$VERCEL_TEAM_ID`, and names the project from `VERCEL_PROJECT_ID`, all read from the environment by `New`. It calls the endpoints `@vercel/sandbox` 5.0.0 calls: `POST /v3/sandboxes`, `GET`/`DELETE /v2/sandboxes/{name}`, `GET /v2/sandboxes`, `POST /v2/sandboxes/sessions/{id}/cmd`, `POST /v2/sandboxes/sessions/{id}/stop`, `POST /v2/sandboxes/sessions/{id}/extend-timeout`, `POST /v3/sandboxes/sessions/{id}/snapshot` and `GET /v2/sandboxes/snapshots`.
- **Vercel's errors cross the seam with their code.** A non-2xx answer carries `{"error": {"code", "message"}}`; it becomes a `provider.Error` with that code and message, the HTTP status kept in the cause, and the status as the code when the body has none. A 404 for a sandbox is a `provider.NotFoundError`, and so is a sandbox without this provider's repository tag.
- **Capabilities say what Vercel does.** Isolation is a VM and hosting is hosted. No memory snapshot, so every launch and resume is a cold boot, of a disk that has already seeded. No auto-resume, because Vercel resumes a stopped sandbox only on an API call, never on traffic to its URL. No maximum lifetime, because the cap applies to a session and a persistent sandbox outlives it, stopping into the suspended state. No raw TCP. The one architecture is the configured one, below. The memory quota names the plan limits.
- **The architecture is a provider setting.** `Config.Arch` (`arch`) is `amd64` when unset or `arm64`, and `New` refuses anything else. The provider declares that one architecture, because `sbx new` launches the first a provider declares, tags images with it, reports it for every sandbox, and refuses a publish or launch of the other before any call. On `arm64` every create, a prepare's and a launch's, sends `region: "iad1"`, because Vercel runs arm64 nowhere else and otherwise uses the project's default region; on `amd64` no region is sent. The create sends no `architecture`: the builder's images hold one architecture each, which Vercel infers, and it refuses the field beside a snapshot.
- **Publish copies the image key into VCR.** Sandbox starts only from VCR, so Publish copies the builder's `<Repo>:<key>-<arch>` to `<VCR>:<key>-<arch>` with `go-containerregistry`'s `crane`, signing in to VCR with the team id and token as Vercel documents for OCI tools, and skips the copy when VCR already holds that digest. Before the copy it writes each layer of the image to VCR, one at a time, through one `go-containerregistry` `remote.Pusher`, which skips a layer VCR already holds and a nondistributable layer as `crane` does; and every copy goes through a transport that sends a blob upload's one `PATCH` as `PATCH`es of at most 16 MiB, each with its `Content-Range` and sent to the `Location` VCR returned for the previous chunk, following a redirect within the chunk and trying a chunk at most three times in all in the same upload while VCR answers 408 or 5xx, because `crane` sends a whole layer in one request and VCR answers 408 to a request that outlasts its timeout. A 16 MiB chunk takes about 13 s at 1.2 MB/s; a link too slow to send one within VCR's timeout still fails. `crane` then finds the layers and sends only the config and the manifest. A failed layer names its digest, the registry's code and its HTTP status; a failure without a registry answer shows the network error without the request's URL, which for a redirected blob can carry a signed query. It then prepares the image key, below. VCR prepares each pushed image before Sandbox can use it and has no documented call to read that state, so a create from the image is retried while Vercel answers `image_not_ready`, until the readiness wait runs out.
- **Prepare boots the image once and snapshots its seeded disk.** A spec's seed can take tens of minutes, and with no memory snapshot every launch would otherwise run it. Each prepare runs in its own sandbox, `sbx-prepared-<first 16 of the key>-<16 hex>`, tagged with the repository and the image key, so `sbx ls` lists it. Prepare lists the repository's sandboxes and looks up the latest snapshot in state `created` of each ended (stopped, failed or aborted) prepare sandbox of the image key, with `GET /v2/sandboxes/snapshots?name=…&sortOrder=desc`, and uses the first it finds, skipping a snapshot whose `creationMethod` is `automatic`, which Vercel takes of a persistent sandbox whenever its session ends, seeded or not. Only when the key has no snapshot does prepare look further: while a prepare sandbox of the key is still active, another caller is preparing it, so prepare refuses with a retryable error. Otherwise it deletes and logs every ended prepare sandbox of the repository left without such a snapshot, whose snapshot expired or whose prepare failed or was cut off, then creates a sandbox under a fresh name from the VCR image with no agent token tag, no `SBX_LAUNCH` and one environment variable, `SBX_AGENT_TOKEN`, a fresh random token made as a launch's agent token is, starts `Config.Agent` unchanged, whose agent the token in its environment starts prepared, so it seeds and runs the ready check with no launch config ([ADR 0012](0012-guest-lifecycle.md)), polls `/healthz` with that token until it reports `prepared`, failing at once with the reported reason on `load_error` or `seed_error`, within `PrepareTimeout` (`prepare_timeout`, 40 minutes by default, so with the agent's start it fits the 45-minute session of Vercel's Hobby plan), and takes `POST /v3/sandboxes/sessions/{id}/snapshot` with a 30-day expiration; that call stops the session itself, so no stop call follows. The agent reads the token from its environment and unsets it, so it is never on the guest's disk, never in the snapshot and never in a tag, and it guards every agent route as a launch's agent token does, because the route to the prepare is as public as any sandbox's. A prepare that fails or times out deletes its own sandbox, which no other caller can hold under that name. The prepared sandbox is kept, stopped, so its snapshot can be found by its name; no secret ever reaches it. Publish prepares, and Launch prepares first when the snapshot has expired or was never taken.
- **Launch is create, start the agent, wait.** It names the sandbox `sbx-<16 hex>`, so the launch config has its id before any call. It creates the sandbox from the prepared snapshot, `source: {"type": "snapshot", "snapshotId": …}`, with port 19080 exposed, `persistent: true`, a session timeout of the spec's `idle` plus the five-minute ready wait when `idle` is set, and otherwise its `max_lifetime` (24 hours when unset, and a spec asking for more is refused naming the cap), never past that lifetime, a snapshot expiration from `suspended_ttl`, only the last snapshot kept, and `VCPUs` when set. Vercel accepts a snapshot expiration only of 0 or between one day and ten years, so an unset `suspended_ttl` sends none and leaves Vercel's 30-day default, and a shorter one is raised to one day, which keeps a spec written for another provider launching here at the cost of a day's snapshot storage. It then runs a shell as the image's user, root, without Vercel's `sudo` option, which needs a `sudo` binary the image need not have; the shell writes the launch config to `/run/sbx/launch.json` under umask 077 scoped to that write, so the agent and the directories it creates keep the inherited umask, and execs the configured agent command, and polls the agent's `/healthz` through the public route for up to five minutes; the agent finds the seed marker on the restored disk and skips the seed, reading the sandbox's status between polls. A sandbox that stops first fails the launch with Vercel's stop reason. Any failure or cancellation from the create on, a create whose answer never arrived included, deletes the sandbox by its name, with a context that survives the caller's cancellation, and logs a warning naming it; the wait on VCR's preparation logs one warning when it starts.
- **The launch config rides in the sandbox's environment.** The create body sets one environment variable, `SBX_LAUNCH`, holding the launch config's JSON. Vercel keeps a sandbox's environment across sessions, so a resume can write the file again without the provider holding the secrets, and the start shell unsets the variable before it execs the agent, so services never inherit it. The file is on `/run`, never in the image.
- **The agent token is a sandbox tag.** The public route has no authentication of its own, so each sandbox gets a random agent token, written into the launch config and kept as the `sbx-agent-token` tag, which Exec, Logs and Route read back. Anyone who can read the tag through Vercel's API can already run commands in the sandbox as root through the same API, so the tag exposes nothing new. Tags also scope the provider: `sbx-repository` holds the VCR repository's name, and List filters on it, and `sbx-key` holds the image key, because Vercel reports the image only by digest.
- **Suspend is a session stop; resume is a cold boot.** Suspend stops the session, which Vercel snapshots; Resume gets the sandbox with `resume=true`, which starts a new session from the snapshot, then starts the agent and waits for ready as launch does. Both leave a sandbox already in the target state as it is. A suspended sandbox whose snapshot has expired fails to resume with Vercel's code.
- **The spec's `idle` is a short session that use extends.** Vercel has no idle detection, and a guest cannot end its own session: powering off or rebooting from inside leaves the session running and billed with a dead VM, and the guest holds no Vercel token. So a sandbox launched with `idle` starts with the short session above, tagged `sbx-idle` and `sbx-lifetime` (its `max_lifetime`, 24 hours when unset), and Vercel saves that timeout as the sandbox's default, so every resumed session starts with it too. Every exec, logs, deploy and route lookup, which all reach the sandbox through the provider, first moves the session's end to `idle` from now with `POST /v2/sandboxes/sessions/{id}/extend-timeout`, which adds the given milliseconds to the session's deadline, never past the session's start plus its lifetime, and only once the end has fallen half a refresh, a sixth of `idle`, behind, so a burst of use costs one call. Because the call only adds, lookups that would extend take a lock for the session inside the provider and measure from the later of Vercel's end and the end that provider last set, so simultaneous lookups in one process, such as a browser opening several connections through the ingress, send one extend. A call that stays open, a followed log or a long exec, extends again each refresh until it returns, and a route carries the refresh as `Route.Refresh`, so the ingress and `sbx forward` look a connection's route up again on that interval while it is open ([ADR 0005](0005-ingress.md), [ADR 0010](0010-cli.md)). A sandbox nobody uses stops between five sixths of `idle` and `idle` after its last use, plus the ready wait right after a launch or resume, and stays suspended until resumed. A sandbox launched without `idle` keeps the lifetime-long session and is never extended.
- **Exec, logs, deploy and routes go through the agent's public route.** The route for port 19080 is Vercel's `url` for it, which the `agent` package's client calls with `X-Sbx-Agent-Token`; a route for a guest port is `wss://<that host>/tcp/<port>` with `X-Sbx-Agent-Token`, which the agent bridges to the port. A suspended sandbox refuses all four until it is resumed.

## Consequences

- Every start pays a cold boot of the whole stack but never the seed; the 20-second start target applies only to memory-snapshot providers.
- The first publish of an image key, or the first launch after its snapshot expires, pays the seed; a prepared snapshot lives 30 days, and its prepare sandbox, stopped, is deleted by the first prepare after the snapshot expires.
- The prepare's token lives in the prepare sandbox's environment on Vercel, readable through Vercel's API by anyone with a team token, who can already run commands in that sandbox through the same API.
- A prepare of an image key that starts while another runs, with no snapshot of the key to use, fails with a retryable error and succeeds when run again. Two that start within the same listing both prepare and leave two snapshots, either of which later launches use.
- A prepare sandbox shows in `sbx ls` as running while it prepares and as suspended once stopped, and `sbx rm` deletes it.
- The restored disk holds what the prepare left in `/run`, `/var/run` and `/tmp`, such as stale pid files; the agent clears the one that blocks `dockerd` ([ADR 0006](0006-guest-agent.md)).
- An image load or seed failure ends the prepare's wait at once: the agent's `/healthz` carries the reason ([ADR 0012](0012-guest-lifecycle.md)), the publish fails with it, and the prepare sandbox is deleted.
- `tls` ports and HTTPS services reach the guest only through the shared ingress's bridges over the agent's route, so Vercel's per-port URLs are not used for services.
- Each architecture needs its own VCR repository. The image key is the same for both, and prepare sandboxes are found by repository and key, so a provider switched to the other `arch` on a repository in use would launch the first architecture's snapshot and report the wrong one.
- A sandbox costs one exposed port, leaving 14 of Vercel's 15 unused.
- The image needs `/bin/sh`, `sbx-agent` and the agent command in `Config.Agent`, `provider.AgentCommand` when unset; Vercel never runs its entrypoint. A spec with container services also needs `dockerd` (Docker Engine) in the image, which the agent starts and supervises when no Docker daemon answers ([ADR 0006](0006-guest-agent.md)).
- Anyone with a token for the team can list, exec into and delete every sandbox in the project; there is no per-user ownership.
- An idle sandbox suspends rather than waking on traffic: its URLs stop answering until `sbx resume`, a cold boot of its saved disk, because auto-resume is off.
- Only use that goes through sbx keeps a sandbox up. Work inside the guest with no exec, logs, deploy or routed connection open, such as a job started by an earlier exec, does not, and the sandbox suspends under it after `idle`.
- An ingress or forward that cannot reach Vercel logs a warning at each refresh, and the connection stays open until the session ends.
- The lock and the remembered end live in one process's memory. Two processes, such as the ingress and a CLI command, that extend the same session at the same moment both add the gap since the last extend, at most a refresh in steady use, so the session can outlast `idle`, or its lifetime, by that much.
- A suspended sandbox keeps its snapshot for at least a day, whatever shorter `suspended_ttl` the spec sets.

## Alternatives

- **Driving `@vercel/sandbox` or the `sandbox` CLI from Go.** It would add a Node.js runtime to a single static binary for a handful of JSON calls.
- **Declaring both architectures.** `sbx build` and `sbx publish` cover every architecture a provider declares, so each publish would build and seed twice, and `sbx new` would still launch only the first.
- **Tagging prepare sandboxes with their architecture.** One repository could then hold both, at the cost of another tag and filter; a repository per architecture needs neither.
- **Raising a timeout instead of chunking.** The 408 is VCR's limit on one request, not a client timeout; sbx sets none on the copy, and `go-containerregistry` has no chunked upload to switch on.
- **Uploading the layers with hand-written registry requests.** It would repeat what `go-containerregistry` already does for each layer: the existence check, cross-repository mounts, skipping nondistributable layers and restarting a failed upload; a transport under `crane` changes only how one `PATCH` is sent.
- **Vercel's generated `@vercel/sdk` or the OpenAPI document as a Go client.** There is no Go client to import, and generating one for six endpoints adds far more code than it saves.
- **Exec and logs through Vercel's own command API.** Vercel can run commands itself, but ADR 0004 sends exec and logs through the guest agent on every provider, so logs mean the same thing everywhere.
- **Writing the launch config with Vercel's file API.** The file would then exist only for the session that wrote it, and the provider would have to hold the secrets to write it again on resume; a file in `/vercel/sandbox` would land in the snapshot.
- **A non-persistent sandbox.** Stopping it would delete it, leaving no suspend at all.
- **Resuming in `Route`, so traffic wakes a suspended sandbox.** A cold boot takes far longer than the ingress should hold a connection, so auto-resume stays off.
- **Seeding on every launch.** The spec's seed runs at every cold boot of a fresh disk, which for a real stack is minutes to tens of minutes per `sbx new`.
- **Launching each sandbox by resuming one shared sandbox.** A persistent sandbox has one session at a time; a snapshot can seed any number of new sandboxes.
- **A separate stop after the snapshot.** Vercel's v3 snapshot call stops the session itself, so a stop call would do nothing.
- **The guest stopping itself when idle.** The agent sees every request, but a guest that powers off or reboots leaves Vercel's session running and billed with a dead VM, and stopping it through the API would put a team token, which can exec into every sandbox in the project, inside a guest that runs deployed code.
- **The agent reporting idle time to a scheduled reaper.** A `sbx` command run on a schedule could suspend sandboxes whose agent reports them idle, but it needs a scheduler outside sbx, an agent API and a new command, and a sandbox outlives `idle` by up to the schedule's interval.
- **Only lowering the session timeout.** A `max_lifetime` of a few hours bounds what a forgotten sandbox costs, but stops one in use just as surely.
- **A pinned VCR digest instead of the key tag.** The tag is already content-addressed by the image key, and a digest would need a registry read on every launch.

## History

### 2026-12-29 — an image load failure ends prepare immediately (THE-1546)

**Was.** Only a seed failure stopped polling on an unprepared health response.

**Why then.** The agent reported no reason when Docker rejected an archive before the seed ran.

**Why changed.** The agent exposes `load_error`, so publish can return Docker's reason and delete the sandbox without waiting for `prepare_timeout`.

### 2026-12-24 — the architecture is a provider setting, and arm64 runs in `iad1` (THE-1372)

**Was.** The provider ran `amd64` only, a constant.

**Why then.** Vercel's product docs described no other architecture for Sandbox, though the REST schema listed an `architecture` field.

**Why changed.** Vercel Sandbox runs arm64 images, in `iad1` only, and some guests exist only for arm64.

### 2026-12-09 — the spec's `idle` is a short session that use extends (THE-1679)

**Was.** The spec's `idle` was not applied, and every session ran for its `max_lifetime`, 24 hours when unset, unless something suspended it.

**Why then.** Vercel has no idle detection, and the first sandboxes were short runs that `sbx rm` removed.

**Why changed.** Sandboxes left running by interrupted runs billed their whole 24-hour session: two in `theia-sandbox` each billed 384 GB-hours of provisioned memory for about 1.4 hours of CPU. The guest cannot end its own session, so the provider, which every use already passes through, keeps a short session alive instead.

### 2026-12-04 — a failed seed ends the prepare at once with its reason (THE-1437)

**Was.** The prepare polled `/healthz` until it reported `prepared` or `PrepareTimeout` ran out, so a failed seed ended the publish only at the timeout, with no reason.

**Why then.** `/healthz` answered only `ready` and `prepared`, so a failed seed looked the same as one still running.

**Why changed.** The seed's reason reached only the guest's stderr, which Vercel never returns to the person publishing, so a failed seed cost the whole 40-minute timeout; `/healthz` now carries it ([ADR 0012](0012-guest-lifecycle.md)).

### 2026-12-04 — each prepare runs under its own name and is listed (THE-1511)

**Was.** The image key's prepare sandbox had one name, `sbx-prepared-<first 16 of the key>`, and no tags. A prepare deleted any sandbox by that name before creating its own, and a failed prepare deleted by that name; nothing listed or deleted a prepare sandbox once its snapshot expired.

**Why then.** One fixed name let prepare find the snapshot with one call and needed no listing.

**Why changed.** Two publishes of one key at once deleted each other's prepare in progress, and prepare sandboxes piled up unseen. A fresh name per prepare means a caller only ever deletes a sandbox it created or one that has stopped without a snapshot, and the tags put every prepare sandbox in `sbx ls`.

### 2026-12-04 — publish uploads layers in chunks (THE-1482)

**Was.** `crane.Copy` copied the whole image, sending each layer in one `PATCH`.

**Why then.** It is one call that skips what VCR already holds, and the images published so far crossed fast links.

**Why changed.** From a laptop at about 1.2 MB/s a 757 MB layer outlasted VCR's request timeout and failed with 408 on every retry; 16 MiB chunks keep each request to about 13 s on that link.

### 2026-12-02 — launches boot from a seeded filesystem snapshot that publish prepares (THE-1372)

**Was.** Publish only copied the image into VCR, and Launch created each sandbox from that image, so every new sandbox ran the spec's seed on its cold boot.

**Why then.** The specs the provider ran seeded in seconds, and Vercel keeps no memory, so there was no snapshot to restore from.

**Why changed.** A real development stack seeds for minutes to tens of minutes, which every `sbx new` paid; Vercel can snapshot a running session's filesystem and create any number of sandboxes from it, so the seed runs once per image key.
