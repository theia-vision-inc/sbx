# Decisions

Architecture decision records, one per topic, in [MADR](https://adr.github.io/madr/) shape. Each record's headline describes the current design; a change rewrites it in place and adds a `## History` entry.

| ADR | Decision |
| :--- | :--- |
| [0001](0001-project-spec.md) | The project spec is one TOML file of services, hooks and ports. |
| [0002](0002-image-builder.md) | Images are keyed by their inputs and built per architecture with buildx. |
| [0003](0003-pin-store.md) | A pin is a named image key in a directory, SSM or an OCI tag. |
| [0004](0004-providers.md) | One provider interface with declared capabilities; lambda-microvm runs AWS Lambda MicroVMs through the SDK. |
| [0008](0008-modal-provider.md) | modal runs Modal Sandboxes on the VM runtime through Modal's Go SDK, cold-booted, with raw TCP tunnels. |
