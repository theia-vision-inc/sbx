# spec

The project spec: one `sbx.toml` that says what goes into a sandbox image and how the sandbox runs. `Load` reads it and returns a validated `Spec`, or a `*spec.Error` naming every invalid field by its dotted path (`services.web.image`, `secrets[0]`), with the line for a TOML syntax or type error. Why the spec has this shape is in [ADR 0001](../docs/decisions/0001-project-spec.md).

| File | What it does |
| :--- | :--- |
| `spec.go` | The `Spec` types, `Load`, and the validation behind every rule below. |
| `spec_test.go` | Loads Theia's stack, checks the defaults, and checks that each invalid spec fails naming its field. |
| `testdata/theia.toml` | Theia's sandbox stack written as a spec, the fixture that proves a real multi-service stack fits. |

## Fields

| Field | Required | Rule |
| :--- | :--- | :--- |
| `name` | yes | A DNS label: lowercase letters, digits and hyphens, at most 63. |
| `image.dockerfile` or `image.devcontainer` | exactly one | A relative path inside the project. |
| `image.context` | no | Dockerfile only; a relative path inside the project, `.` by default. |
| `image.pull` | no | Extra images pre-pulled into the sandbox image, each pinned as `<image>@sha256:<64 hex>`. |
| `services.<name>` | at least one | A DNS-label name, and either `image` (a container, pinned by digest, with optional `args` and `volumes` of `<guest path>:<container path>`) or `command` (a process built into the image), never both. `env` sets variables for either. |
| `seed` | no | A command run once while preparing the image, after the services start. |
| `ready.command` | yes | The readiness check: the sandbox is ready once it exits 0. |
| `ready.timeout` | no | A positive Go duration, 60s by default. |
| `deploy.command`, `deploy.paths` | no | The hook that puts new project files live, and the relative paths it is sent. |
| `ports.<name>` | no | A DNS-label name, a `guest` port and a `protocol`. `https` is served on 443 at `https://<name>-<id>.<domain>` with the wildcard certificate. `tls` passes raw TLS through untouched on its `public` port, routed by the same name as SNI, so clients can do their own mutual TLS. |
| `secrets` | no | Environment variable names whose values are injected at launch into every service, seed, ready and deploy command, and never baked into the image. |
| `policy.idle`, `policy.suspended_ttl`, `policy.max_lifetime` | no | Go durations for idle suspend, how long a suspended sandbox lives, and total lifetime; unset leaves the provider's default. |

Commands are exec-form arrays (`["sh", "-c", "…"]` for a shell). An unknown key fails like an invalid one.
