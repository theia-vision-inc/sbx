# 0008 — modal runs Modal Sandboxes on the VM runtime through Modal's Go SDK, cold-booted, with raw TCP tunnels

## Context

Modal Sandboxes are hosted containers that Modal starts from a Modal image and reaches through tunnels. Modal's sandbox guide sets the limits sbx has to declare: a sandbox lives for at most 24 hours (5 minutes unless a timeout is given), an idle timeout ends a sandbox with no running command, no stdin writes and no open tunnel connection, and the VM runtime runs a sandbox in its own virtual machine with its own kernel, which is how Docker runs inside one. Its tunnels guide gives each encrypted tunnel a random URL whose TLS Modal terminates, and each unencrypted tunnel a raw TCP socket on a random public port. Its memory snapshot guide marks memory snapshots alpha: they expire 7 days after creation, taking one terminates the sandbox, a restore gets a new sandbox, and open TCP connections close. Its images guide builds for `linux/amd64` unless an image names `linux/arm64`. Its VM sandboxes guide documents filesystem snapshots, not memory snapshots, and does not mention arm64.

Modal publishes a Go SDK, `github.com/modal-labs/modal-client/go` (formerly `github.com/modal-labs/libmodal/modal-go`, deprecated in its favour). v0.12.0 declares `go 1.25`, which sbx's module (Go 1.26) meets. It creates, lists, tags, polls, tunnels and terminates sandboxes, writes their stdin, and builds and names images from a registry; a `Runtime` parameter picks the VM runtime, an `OutboundPolicy` limits egress by route, and an image `Platform` asks for arm64. It does not check a sandbox id's shape, and turns Modal's invalid-argument answer to a tags lookup into an `InvalidError`.

## Decision

[`modal`](../../provider/modal/README.md) implements the [provider interface](0004-providers.md) over the Go SDK v0.12.0.

- **The VM runtime is a create parameter.** Launch sets `Runtime` to `SandboxRuntimeVM`, so each sandbox has its own kernel and Docker runs inside it.
- **Capabilities say what this provider does.** Isolation `vm` and hosting `hosted`; no memory snapshot and no auto-resume, because every launch is a cold boot and Modal documents no memory snapshot for VM sandboxes; a 24-hour maximum lifetime; raw TCP, because unencrypted tunnels carry raw TCP, on a random public port that the shared ingress dials; `amd64` only, because Modal documents arm64 images but not arm64 on the VM runtime, so declaring it would send arm64 launches to a runtime not known to take them; and the memory quota named as the workspace's plan limits on concurrent Sandboxes, CPU and memory.
- **Suspend and resume refuse.** With no memory snapshot there is no suspended state: each returns a `provider.Error` naming the missing memory snapshot before any Modal call, and the CLI, which branches on `MemorySnapshot`, never needs to call them. The spec's `idle` becomes Modal's idle timeout, which ends the sandbox, and `suspended_ttl` has nothing to apply to.
- **Publish names a Modal image per image key.** It builds the builder's `<Repo>:<key>-amd64` in Modal, pulling with `RegistrySecret` (as AWS credentials for an ECR repository, as a username and password otherwise), and names it `<App>-amd64:<key>`, the 64-hex key fitting Modal's 64-character tag. An existing name is a cache hit, so switching to this provider never rebuilds what the builder pushed; Modal keeps the image, so publish runs once per key, not once per launch. Launch refuses a key with no such name, naming the key.
- **Launch sends the launch config on stdin.** The sandbox runs `/bin/sh -c` with a script that writes stdin to `/run/sbx/launch.json` under umask 077 and then runs `Agent`, the image's command that starts the guest. The provider writes the launch config as one JSON line once Modal has assigned the sandbox id, so the config carries the real id; no value travels in an environment variable or a Modal Secret, and nothing reaches the image.
- **The agent sits behind a token on an encrypted tunnel.** Modal's tunnels are public, so each launch makes a 32-byte agent token, puts it in the launch config and keeps it as a sandbox tag; every agent call (the ready check, exec, logs and deploy, through the `agent` package's client) carries it as `X-Sbx-Agent-Token`. Port 19080 is the one encrypted tunnel, and each distinct spec guest port gets an unencrypted one.
- **Egress is an outbound policy.** With `Egress` set, a sandbox gets an `OutboundPolicy` of one TLS route to those domains and a last route that blocks everything else: the guest reaches the listed domains over TLS on port 443, matched by SNI, and `*.example.com` matches subdomains at any depth but not `example.com`. An empty `Egress` sets no policy and leaves egress open.
- **A route is `tcp://<host>:<port>`**, Modal's raw TCP socket for that guest port, with no headers: the ingress splices bytes, so device mutual TLS on a `tls` port passes through untouched, and no guest-side bridge is needed.
- **Tags carry what Modal does not report.** A sandbox is created with the tags `sbx-app` (the App), `sbx-image` (the image key), `sbx-expires` (launch time plus its lifetime, which Modal's listing does not give) and `sbx-token`. `Get`, `Terminate`, `Exec`, `Logs` and `Route` treat a sandbox without this App's tags as missing; `List` lists the App's running sandboxes. A sandbox that has exited is `terminated` to `Get` and missing to the calls that need it running. An id Modal cannot parse is missing too: the adapter turns the `InvalidError` Modal answers for its tags into not-found, so `sbx rm` with an id prefix and the ingress's lookup of a stray name see a missing sandbox.
- **A launch is ready when the agent says so.** It waits for the tunnels, then polls `/healthz` for up to five minutes, the longer wait because every launch boots cold, checking between polls whether the sandbox has exited. An exit fails the launch with the exit code; any other failure or cancellation before ready terminates the sandbox, with a context that survives the caller's cancellation. Nothing is retried, because the SDK already retries Modal's retryable gRPC errors.
- **Modal's errors keep their code.** An SDK error type (`NotFoundError`, `InvalidError`, `RemoteError` and the rest) becomes its type name and exception, and a gRPC status becomes its code name (`ResourceExhausted`) and message, in a `provider.Error` whose cause is the SDK's error.

## Consequences

- Every launch is a cold boot of the image and the spec's services, so this provider is not held to the 20-second start, and recorded start times show it.
- An idle sandbox is ended, not suspended, and its state is lost; `provider.Recreate` relaunches the same image key. Modal counts an open tunnel connection as activity, so a connected browser or device keeps a sandbox alive.
- The agent token is a sandbox tag, readable by anyone in the Modal workspace, who can already exec into the sandbox through Modal; it guards the agent against the public internet, not against the workspace.
- Modal never runs an image's entrypoint, so `Agent` names the guest command, `provider.AgentCommand` when unset. A spec with container services needs `dockerd` (Docker Engine) in the image, which the agent starts and supervises when no Docker daemon answers ([ADR 0006](0006-guest-agent.md)), so `Agent` need not start it.
- The SDK carries image platforms and experimental memory snapshots; declaring arm64 or a memory snapshot waits on Modal documenting them for VM sandboxes.

## Alternatives

- **Memory snapshots through the SDK's experimental snapshot calls.** Modal documents only filesystem snapshots for VM sandboxes; a restore gets a new sandbox id, so sbx ids would need a mapping of their own; snapshots expire in 7 days; and the guest agent reads its launch config once at boot, so a restored guest would keep the secrets and id of the sandbox it was snapshotted from. A cold boot is honest and declared.
- **The deprecated `libmodal/modal-go` module.** It is the same SDK under its old path, deprecated in favour of this one.
- **A hand-rolled gRPC client over the SDK's generated stubs.** It would duplicate the SDK's authentication, retries and image build streaming, for no call the SDK lacks.
- **The SDK's `OutboundDomainAllowlist`.** It takes the same domain list, but the SDK deprecates it in favour of `OutboundPolicy`, marks it for removal and logs a warning in every process that sets it.
- **The launch config as environment variables or a Modal Secret.** The SDK turns environment variables into a server-side Secret, the id is not known before create, and the values would sit in every process's environment until removed; stdin carries them once.
- **Writing the launch config through the SDK's filesystem calls.** The boot command would have to wait for a file to appear; stdin blocks until the line arrives.
- **Routes through the agent's `/tcp/<port>` bridge.** Modal gives raw TCP itself, so the bridge would add a hop and a guest-side dependency for nothing.
- **Modal sandbox names as sbx ids.** A name is unique within the App and could be chosen before create, but the SDK finds only running sandboxes by name, so `Get` could not report an ended one for recreate.

## History

### 2026-12-01 — the VM runtime from the SDK's `Runtime` parameter, on SDK v0.12.0 and Go 1.25 (THE-1372)

**Was.** SDK v0.9.0, the last release declaring Go 1.24, built with one gRPC unary interceptor, `vmRuntime`, that set the sandbox definition's `runtime` to `vm` on each `SandboxCreate`; egress went through `OutboundDomainAllowlist`.

**Why then.** Every later SDK release declares Go 1.25, and raising sbx's minimum Go version for one provider looked costlier than one interceptor.

**Why changed.** Review found the VM runtime unverifiable: v0.9.0's own proto documents that field as `runc` or `gvisor`, the client announces itself as 0.9.0 on every call, and nothing reads the runtime back, so a sandbox could boot on gVisor and fail only at the five-minute ready wait. sbx ships as a static binary, CI takes Go from go.mod, and `GOTOOLCHAIN=auto` fetches Go 1.25 for anyone on 1.24, so the raise costs little, and v0.12.0 sets the runtime through a parameter. v0.12.0 deprecates `OutboundDomainAllowlist`, so egress moved to `OutboundPolicy`.
