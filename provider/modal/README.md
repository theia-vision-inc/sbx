# modal

The `modal` provider: each sandbox is a Modal Sandbox on Modal's VM runtime, which Docker inside the guest needs. It is hosted on Modal, amd64 only, cold-booted from a named Modal image per image key, ended by Modal after its idle timeout or at most 24 hours, and reached through Modal's tunnels: an encrypted one to the guest agent and a raw TCP one, on a random public port, to each of the spec's guest ports. It calls Modal through the official Go SDK, `github.com/modal-labs/modal-client/go`. Why it works this way is in [ADR 0008](../../docs/decisions/0008-modal-provider.md).

| File | What it does |
| :--- | :--- |
| `modal.go` | `Config`, whose `toml` tags make it the CLI config's `[providers.modal]` table, `New` and `Provider`: the provider interface over Modal, with the launch config on stdin, exec, logs and deploy through the guest agent's encrypted tunnel with `agent.NewClientWith` and the agent token, and raw TCP routes; every Modal failure becomes a `provider.Error` with Modal's code and message. |
| `sdk.go` | The SDK adapter behind the provider's narrow `modalAPI` interface, under one Modal App it creates on first use; an id Modal cannot parse reads as a missing sandbox. |
| `modal_test.go` | The Acceptance cases through the `provider.Provider` interface against a fake Modal and an `httptest` TLS agent, deploy among them, the device port through `provider.Resolver`, each refusal, the default guest command, Modal's code and message kept, cleanup of a launch that never gets ready, and an id Modal cannot parse through the real SDK adapter against a stub control plane. |

## What you set up on Modal

| Item | Used by | Notes |
| :--- | :--- | :--- |
| A Modal account and token | everything | `modal token new`, or `MODAL_TOKEN_ID` and `MODAL_TOKEN_SECRET` in the environment; `MODAL_ENVIRONMENT` picks a Modal environment other than the default. |
| A Modal App name | everything | `App`; the App is created on first use, and its name, with `-amd64`, names the published images. |
| A Modal Secret with registry credentials | publish | `RegistrySecret`, needed only when `Repo` is private: `REGISTRY_USERNAME` and `REGISTRY_PASSWORD`, or for an ECR repository `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_REGION`. |
| The guest agent command in the image | launch | `Agent`, the image's command that starts the guest, `provider.AgentCommand`, the image's own entrypoint, when unset, since Modal runs this command instead of the image's own entrypoint. A spec with container services needs `dockerd` (Docker Engine) in the image; the agent starts and supervises it when no Docker daemon answers, so `Agent` need not. |
| A DNS zone | the ingress | `Domain`; `*.<domain>` points at the shared ingress, which dials each port's raw TCP tunnel. |

`Repo` is the builder's repository, and `Egress`, when set, is the list of domains the guest may reach over TLS on port 443, matched by SNI, with everything else blocked; `*.example.com` matches subdomains but not `example.com`, and an empty list leaves egress open. `MemoryMiB` sets each sandbox's memory request. Running sandboxes are bounded by the workspace's plan limits on concurrent Sandboxes, CPU and memory, and a launch past them fails with Modal's code and reason.

## What the guest receives

Modal runs `/bin/sh -c` with a short script that writes the launch config, sent as one JSON line on the sandbox's stdin, to `/run/sbx/launch.json` with mode 0600, then runs `Agent`. The launch config carries Modal's sandbox id and a fresh agent token, because Modal's tunnels are public.
