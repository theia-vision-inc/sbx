# Decisions

Architecture decision records, one per topic, in [MADR](https://adr.github.io/madr/) shape. Each record's headline describes the current design; a change rewrites it in place and adds a `## History` entry.

| ADR | Decision |
| :--- | :--- |
| [0001](0001-project-spec.md) | The project spec is one TOML file of services, hooks and ports. |
| [0002](0002-image-builder.md) | Images are keyed by their inputs, built per architecture with buildx, and composed with the guest agent. |
| [0003](0003-pin-store.md) | A pin is a named image key in a directory, SSM or an OCI tag. |
| [0004](0004-providers.md) | One provider interface with declared capabilities; lambda-microvm runs AWS Lambda MicroVMs through the SDK. |
| [0005](0005-ingress.md) | One ingress process fronts HTTPS with a wildcard and passes extra TLS ports through by SNI. |
| [0006](0006-guest-agent.md) | A guest agent supervises the services and serves ready, exec, logs and deploy on port 19080. |
| [0007](0007-vercel-provider.md) | vercel runs named, persistent Vercel Sandboxes over the REST API, cold-booted from a seeded filesystem snapshot. |
| [0008](0008-modal-provider.md) | modal runs Modal Sandboxes on the VM runtime through Modal's Go SDK, cold-booted, with raw TCP tunnels. |
| [0009](0009-local-provider.md) | The local provider runs QEMU with HVF or KVM over a packaged golden. |
| [0010](0010-cli.md) | One `sbx` binary prints JSON, reads one config file and names providers in one registry. |
| [0011](0011-ci-recipe.md) | A composite action runs a tested script that publishes on push and keeps one sandbox and one comment per pull request. |
| [0012](0012-guest-lifecycle.md) | The guest prepares with no secrets, seeds once and takes its launch config later; provider hooks deliver it. |
| [0013](0013-acceptance-run.md) | A Go program drives the `sbx` CLI through the Acceptance cases on each provider and prints a JSON report. |
| [0014](0014-releases.md) | A version tag pushed by hand on `main` has GoReleaser publish a GitHub release when Go's build info reports that version. |
