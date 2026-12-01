# vercel

The `vercel` provider: each sandbox is a named, persistent Vercel Sandbox, a Firecracker microVM on Vercel's service, amd64 only. Every start is a cold boot from the image key's image in Vercel Container Registry (VCR), and a suspended sandbox keeps only its filesystem. The guest agent is reached through the sandbox's public HTTPS route on port 19080, which also carries the ingress's TCP-over-WebSocket bridges, because Vercel exposes no raw TCP. It calls Vercel's REST API (`api.vercel.com`) with a token, and VCR through `go-containerregistry`. Why it works this way is in [ADR 0007](../../docs/decisions/0007-vercel-provider.md).

| File | What it does |
| :--- | :--- |
| `vercel.go` | `Config`, whose `toml` tags make it the CLI config's `[providers.vercel]` table, `New` and `Provider`: publishing an image key by copying the builder's image into VCR, launch with its wait for VCR to prepare the image, the agent start and readiness wait, and deletion by name of a sandbox that never gets ready; get, list, suspend, resume and idempotent terminate of the configured repository's sandboxes only; exec, logs and deploy through the guest agent with `agent.NewClient` and the agent token; and routes through the sandbox's public route. Every Vercel or registry failure becomes a `provider.Error` with the vendor's code and message. |
| `vercel_test.go` | The Acceptance cases through the `provider.Provider` interface against a fake Vercel API speaking the REST shapes `@vercel/sandbox` calls, refusing a snapshot expiration out of Vercel's range, and an `httptest` agent: capabilities, launch to terminate with exec, logs, deploy and a device port resolved through `provider.Resolver`, suspend and a cold-boot resume, policy defaults, the 24-hour session cap and the one-day snapshot floor, a refusal keeping Vercel's code and message, the wait on `image_not_ready` and its log, cleanup of a launch that never gets ready or whose create answer is lost, and its log, the default guest command, an arm64 refusal before any call, and publish's copy, cache hit and refusals against in-memory registries. |

## What you set up on Vercel

| Resource | Used by | Notes |
| :--- | :--- | :--- |
| A Vercel project | everything | Sandboxes and the VCR repository belong to it; its id goes in `VERCEL_PROJECT_ID`. |
| An access token | everything | `VERCEL_TOKEN`, from the Account Tokens page, with access to the team; `VERCEL_TEAM_ID` names the team. |
| A VCR repository | publish, launch | `VCR`, the full reference `vcr.vercel.com/<team-slug>/<project>/<repository>`; the first push creates it. |
| A plan that fits the stack | launch | Hobby caps a session at 45 minutes, 4 vCPUs and 10 concurrent sandboxes; Pro at 24 hours, 8 vCPUs and 10,000. |
| A DNS zone | the ingress | `Domain`; `*.<domain>` points at the shared ingress. |

`New` reads `VERCEL_TOKEN`, `VERCEL_TEAM_ID` and `VERCEL_PROJECT_ID` from the environment. `Repo` is the builder's image repository, needed only to publish, and `VCPUs` sets the sandbox's vCPUs (2 GB of memory each), Vercel's default of 2 when zero. `Agent` is the guest command that starts `sbx-agent` with the image's `sbx.toml`, `provider.AgentCommand`, the image's own `ENTRYPOINT`, when unset, because Vercel runs no image `ENTRYPOINT` or `CMD`.

## What the guest needs

The image is `linux/amd64` with `/bin/sh` and `sbx-agent`, plus `dockerd` (Docker Engine) when the spec has container services; the agent starts and supervises it when no Docker daemon answers. Launch and resume run a shell as the image's user, root, without `sudo`, which the image need not have; the shell writes the launch config from the sandbox's `SBX_LAUNCH` environment variable to `/run/sbx/launch.json` with mode 0600, unsets the variable and execs `Agent`. The agent listens on 19080, checks `X-Sbx-Agent-Token` on every request, and bridges a WebSocket at `/tcp/<port>` to that guest port.
