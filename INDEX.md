# INDEX

| Topic | Path |
| :--- | :--- |
| What sbx is, design defaults, how to develop | [README.md](README.md) |
| Working agreement for people and agents | [CLAUDE.md](CLAUDE.md) |
| Project spec (`sbx.toml`): fields, loader, Theia fixture | [spec/](spec/README.md) |
| Image builder: image key, registry cache check, buildx and devcontainer builds, the guest agent and spec composed into the image | [build/](build/README.md) |
| Pin store: named image keys in a directory, SSM or an OCI tag | [pin/](pin/README.md) |
| Provider interface, capabilities, public-name routing, recreate-on-expiry | [provider/](provider/README.md) |
| lambda-microvm provider: AWS Lambda MicroVMs, resources it needs | [provider/lambdamicrovm/](provider/lambdamicrovm/README.md) |
| Lambda MicroVM guest hooks: the run hook's launch config, the image build's ready hook | [provider/lambdamicrovm/guest/](provider/lambdamicrovm/guest/README.md) |
| Shared ingress: HTTPS front, SNI passthrough, TCP-over-WebSocket bridges, wildcard certificates | [ingress/](ingress/README.md) |
| Guest-side TCP-over-WebSocket bridge, free of the ingress's dependencies | [ingress/bridge/](ingress/bridge/README.md) |
| Guest agent: services, seed, prepare and launch delivery, ready check, exec, logs, deploy, port bridges, its client | [agent/](agent/README.md) |
| vercel provider: Vercel Sandbox, what to set up on Vercel | [provider/vercel/](provider/vercel/README.md) |
| local provider: QEMU with HVF or KVM, goldens, host tools, runtime directory | [provider/local/](provider/local/README.md) |
| modal provider: Modal Sandboxes on the VM runtime, what to set up on Modal | [provider/modal/](provider/modal/README.md) |
| The `sbx` CLI: setup, the config file, commands and their JSON | [cmd/sbx/](cmd/sbx/README.md) |
| The `sbx-agent` binary that runs in the guest: flags, provider hooks, PID 1 | [cmd/sbx-agent/](cmd/sbx-agent/README.md) |
| Cross-provider acceptance run: the cases, the acceptance config, the report and its times | [cmd/sbx-acceptance/](cmd/sbx-acceptance/README.md) |
| GitHub Actions recipe: publish on push, a sandbox and a comment per pull request | [actions/preview/](actions/preview/README.md) |
| Decisions | [docs/decisions/](docs/decisions/README.md) |
| The local and CI gate | [bin/verify](bin/verify) |
| The docs check, copied from `ai` | [bin/check-docs.mjs](bin/check-docs.mjs) |
| CI, PR template, dependency updates | [.github/](.github/) |
| Release workflow: a GitHub release with binaries on a `v0.x.y` or `v1.x.y` tag on `main`, and its GoReleaser config | [.github/workflows/release.yml](.github/workflows/release.yml), [.goreleaser.yaml](.goreleaser.yaml), [ADR 0014](docs/decisions/0014-releases.md) |
| Module and pinned tools | [go.mod](go.mod) |
