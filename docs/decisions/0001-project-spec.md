# 0001 — The project spec is one TOML file of services, hooks and ports

## Context

sbx turns a project's dev stack into a sandbox image and runs it on more than one host. Every host needs the same answers from the project: what the image builds from, which services run, how the stack is seeded, when it is ready, how new code goes live, which ports are published, which secrets arrive at launch, and how long a sandbox lives. Builds are content-addressed, so every input that changes the image has to be named and pinned.

## Decision

A project describes itself in one `sbx.toml` file, loaded by [`spec`](../../spec/README.md).

- **One file, TOML.** It holds the base image, services, seed, readiness check, deploy hook, ports, secrets and lifecycle policy. Every field is named by its dotted path in errors, and an unknown key is an error, so a typo never silently drops a setting.
- **The base is a Dockerfile or a devcontainer.** Either describes the image contents; sbx adds what neither says: how to seed, check readiness, deploy and host it.
- **Each service is a container or a process.** A service names a container `image` or a `command` built into the image, never both, so Docker is supported but not required. The spec picks per service, because a real stack mixes them: Theia runs its AWS emulator as a container and Chrome as a process.
- **Every image is pinned by digest.** Service images and extra pre-pulled images must be `@sha256:` references, so the image key a build computes changes exactly when an input does.
- **Commands are exec-form arrays.** A shell is one explicit `["sh", "-c", …]` away, and nothing is word-split behind the author's back.
- **Ports are named.** An `https` port is served on 443 at `<name>-<id>.<domain>` with the wildcard certificate; a `tls` port passes raw TLS through on its own public port, routed by the same name as SNI, so a device can do its own mutual TLS. A name rather than a number makes the URL readable (`core-<id>`), and the same guest port can be published both ways.
- **Secrets are names, not values.** The spec lists environment variable names; values arrive at launch and never enter the image.
- **Policy durations are optional.** An unset idle, suspended or lifetime duration leaves the provider's default, because each provider has its own caps.

## Consequences

- One spec runs unchanged on every provider; anything provider-specific belongs to the provider, never the spec.
- A floating tag such as `postgres:18` is refused, so authors resolve digests before committing a spec.
- A container that needs flags beyond `args`, `env` and `volumes` is started from the seed step or wrapped as a process service.

## Alternatives

- **devcontainer.json alone.** It describes the image contents but not seeding, readiness, deploy, ports or lifecycle, so sbx would still need a second file.
- **Compose files.** They describe containers only, so a process built into the image has no place, and they carry no seed, readiness or deploy hook.
- **YAML.** It works, but implicit typing (`no` as false, `08` as a string) is a common source of silent config errors that TOML's explicit types avoid.
- **BurntSushi/toml as the parser.** It reports a type mismatch only as a formatted string, so the field can't be named reliably; `pelletier/go-toml/v2` returns typed errors carrying the key path and line, for both type mismatches and unknown keys.
