# provider

The one interface every sandbox host implements, and the host-neutral code built on it. A `Provider` publishes a built image key for one architecture, launches, gets, lists, suspends, resumes and terminates sandboxes, runs commands, reads service logs and deploys project files through the guest agent, each provider reaching it with the `agent` package's client, and gives the ingress a `Route` to a guest port. Each provider declares its `Capabilities`, and the CLI branches only on those, never on a provider's name. Why the interface has this shape is in [ADR 0004](../docs/decisions/0004-providers.md).

| File | What it does |
| :--- | :--- |
| `provider.go` | The `Provider` interface; `AgentCommand`, the in-guest command that starts the guest agent from `build.AgentPath` and `build.SpecPath`, which providers that ignore an image's `ENTRYPOINT` run by default; `Capabilities`; `Sandbox` with its open state vocabulary; `LaunchOptions` and the `LaunchConfig` a provider hands the guest agent, refusing secrets that aren't exactly the spec's names; `Route`, an alias of `ingress.Route`, so `Resolver` is the ingress's `Config.Resolve` as it is; the two errors, `NotFoundError` and `Error` with the host's code and message; `Resolver`, which maps a public name `<port>-<id>.<domain>` on its listener port to the provider's route for the spec's guest port; and `Recreate`, which relaunches a sandbox's image key and architecture and terminates the old one. |
| `provider_test.go` | `Resolver` over HTTPS and TLS names, hyphenated port names and ids, the guest port it asks for on a TLS port whose public and guest ports differ, every name it refuses, and its use as the ingress's `Config.Resolve`; the launch config's secrets rule. |
| [`lambdamicrovm/`](lambdamicrovm/README.md) | The `lambda-microvm` provider: AWS Lambda MicroVMs in your own account. |
| [`vercel/`](vercel/README.md) | The `vercel` provider: Vercel Sandbox, hosted and cold-booted. |
| [`local/`](local/README.md) | The `local` provider: QEMU virtual machines on this Mac (HVF) or Linux machine (KVM). |
| [`modal/`](modal/README.md) | The `modal` provider: Modal Sandboxes on Modal's VM runtime. |

## Capabilities

| Field | Meaning |
| :--- | :--- |
| `Isolation` | `vm` when each sandbox is its own virtual machine, `other` otherwise. |
| `Hosting` | `self-hosted` when sandboxes run in your own cloud account or machine, `hosted` on the provider's service. |
| `MemorySnapshot` | A launch or resume restores memory, so services are already running. |
| `AutoResume` | A suspended sandbox resumes on its next connection. |
| `MaxLifetime` | The host's cap on a sandbox's total lifetime, zero for none; past it, `Recreate` relaunches the same image key. |
| `RawTCP` | The host exposes raw TCP ports itself; without it, `tls` ports reach the guest through the shared ingress's bridges. |
| `Archs` | The architectures the host runs, as OCI names (`arm64`, `amd64`); the builder builds only these. |
| `MemoryQuota` | The account limit that bounds how much sandbox memory runs at once, named so a refused launch can be explained. |

Sandbox states are `pending`, `running`, `suspending`, `suspended`, `terminating` and `terminated`; a provider may report a state outside that set, and callers handle it.
