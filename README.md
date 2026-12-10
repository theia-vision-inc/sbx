# sbx

sbx turns a project's dev stack into a sandbox image, builds it fast with caching, and runs it on any supported host behind one interface: AWS Lambda MicroVMs, Vercel Sandbox, Modal, or a Mac or Linux machine. Each sandbox gets a public HTTPS name, suspends when idle and starts in seconds. It is a single static Go binary, licensed under [Apache-2.0](LICENSE).

## The CLI

Setup is one provider login and one config file, `~/.config/sbx/config.toml`, naming the default provider, the public domain, the pin store, the image repository and each provider's settings. Every command prints its result as one line of JSON on stdout and logs to stderr, and takes a sandbox id by any unique prefix. The commands are `build`, `publish`, `capabilities`, `version` (the build's module version), `new`, `ls`, `url`, `exec`, `forward`, `deploy`, `recreate` (a new sandbox on an old one's image, as when it reaches its lifetime cap), `resume` (a suspended sandbox started again on its own disk), `rm` and `ingress`. The config file, each command's flags and JSON, and setup are in [cmd/sbx/README.md](cmd/sbx/README.md), and why in [ADR 0010](docs/decisions/0010-cli.md).

## The project spec

A project describes its sandbox in one `sbx.toml`: the base image, its services, a seed step, a readiness check, a deploy hook, ports, secrets and a lifecycle policy. The fields and their rules are in [spec/README.md](spec/README.md), and why the spec has this shape is in [ADR 0001](docs/decisions/0001-project-spec.md).

```toml
name = "demo"
ready = ["curl", "-fsS", "http://127.0.0.1:8080/healthz"]
secrets = ["API_KEY"]

[image]
dockerfile = "Dockerfile"

[services.db]
image = "docker.io/library/postgres:18@sha256:<64 hex>"

[services.web]
command = ["./web"]

[ports.web]
protocol = "https"
guest = 8080
```

## Builds

A build is content-addressed: the spec's image inputs, build context, spec file and guest agent binaries hash to an image key, and each architecture's image is pushed to an OCI registry under that key. The sandbox image is the image the project's Dockerfile or devcontainer.json builds plus one layer holding `sbx-agent` and the spec, which the image starts. An unchanged key is a cache hit with nothing rebuilt, a new agent or spec only recomposes, and a changed build context reuses BuildKit's layer cache from the registry or S3. The details are in [build/README.md](build/README.md) and [ADR 0002](docs/decisions/0002-image-builder.md).

## Pins

CI publishes a build by moving a pin, a name such as `theia/main` that points at an image key, and `sbx new` reads the pin to launch the latest published image. Pins live in a directory, in AWS SSM Parameter Store, or as tags in an OCI repository, picked by one location string; the location syntax and name rule are in [pin/README.md](pin/README.md), and why in [ADR 0003](docs/decisions/0003-pin-store.md).

## Providers

Every host sits behind one provider interface: publish an image key, launch, get, list, suspend, resume, terminate, exec, logs and deploy. Each provider declares its capabilities, such as memory snapshots, auto-resume and a maximum lifetime, and the CLI branches only on those; the interface and the capabilities are in [provider/README.md](provider/README.md).

`lambda-microvm` runs each sandbox as an AWS Lambda MicroVM in your own account, arm64 only, for at most eight hours; the AWS resources it needs are in [provider/lambdamicrovm/README.md](provider/lambdamicrovm/README.md), and why both work this way is in [ADR 0004](docs/decisions/0004-providers.md). `vercel` runs each sandbox on Vercel Sandbox, amd64 only, cold-booted on every start from a filesystem snapshot of its image in Vercel Container Registry taken once it had seeded, and kept as a filesystem snapshot while suspended; what to set up on Vercel is in [provider/vercel/README.md](provider/vercel/README.md), and why in [ADR 0007](docs/decisions/0007-vercel-provider.md). `local` runs each sandbox as a QEMU virtual machine on a Mac with HVF or on Linux with KVM, in the host's architecture, from a golden it builds from the same image; the tools it needs are in [provider/local/README.md](provider/local/README.md), and why in [ADR 0009](docs/decisions/0009-local-provider.md). `modal` runs each sandbox as a Modal Sandbox on Modal's VM runtime, amd64 only, cold-booted every launch, for at most 24 hours, with raw TCP on random ports; what to set up on Modal is in [provider/modal/README.md](provider/modal/README.md), and why in [ADR 0008](docs/decisions/0008-modal-provider.md).

## Ingress

Where a provider lacks public ports, one small ingress process serves every sandbox: an HTTPS front on 443 with the wildcard certificate for `*.<domain>`, an SNI router that passes extra TLS ports through untouched, and TCP-over-WebSocket bridges into the guest. It stops after a set idle time with no connection open. The routing, bridges and certificate sources are in [ingress/README.md](ingress/README.md), and why in [ADR 0005](docs/decisions/0005-ingress.md).

## The guest agent

Inside every sandbox, `sbx-agent` starts the spec's services with the launch config's secrets and env injected, runs the readiness check, and serves exec, logs and deploy on port 19080, the API every provider reaches through the `agent` client. `sbx deploy` sends the project files to it through the provider, and it runs the deploy hook and waits for ready again, so new code is live in seconds. The API and its rules are in [agent/README.md](agent/README.md), and why in [ADR 0006](docs/decisions/0006-guest-agent.md).

## CI

A project's GitHub Actions workflow uses the composite action `theia-vision-inc/sbx/actions/preview` to publish its image on every push to the default branch, and to give each pull request its own sandbox with one comment holding its URLs, replaced on every push and removed when the pull request closes. It calls only the `sbx` CLI, with the provider's credentials as secrets the workflow maps. Its inputs, permissions and an example workflow are in [actions/preview/README.md](actions/preview/README.md), and why in [ADR 0011](docs/decisions/0011-ci-recipe.md).

## Releases

A maintainer pushes a `vX.Y.Z` tag and GitHub Actions publishes a release for it with the `sbx`, `sbx-agent` and `sbx-acceptance` binaries and a `checksums.txt`; `go install github.com/theia-vision-inc/sbx/cmd/sbx@vX.Y.Z` installs the same version. The workflow, and why a tag drives it, are in [ADR 0014](docs/decisions/0014-releases.md).

## Acceptance

`sbx-acceptance` runs the release's Acceptance cases against each named provider through the `sbx` CLI, from one spec and one config file, changing only `--provider`: publish, a ready sandbox, HTTPS with no setup, device ports with mutual TLS, a deploy that puts a new commit live, suspend and resume as the provider declares, and `rm`. It prints one line of JSON with each case's result and the build, cold start, resume and deploy times. How to run it against real providers is in [cmd/sbx-acceptance/README.md](cmd/sbx-acceptance/README.md), and why in [ADR 0013](docs/decisions/0013-acceptance-run.md).

## Design defaults

These are defaults, not requirements; each provider declares where it differs.

- **One VM per sandbox, in your own cloud.** A provider may instead be hosted (Modal, Vercel) and isolate by other means.
- **Docker is supported, not required.** A service runs as a container or as a process built into the image.
- **An ACME wildcard certificate** serves every sandbox's HTTPS name. A private CA remains an option.
- **No infrastructure tooling ships with it.** Each provider lists the cloud resources it needs, and you create them with the tool you already use.

## Develop

Go 1.26 or later. `./bin/verify` runs the same gate as CI: `gofmt`, `go vet`, staticcheck, `go mod tidy -diff` and `go test -race`. Run one test with `go test ./spec -run TestLoadTheiaStack`. The docs check, which CI also runs, is `node bin/check-docs.mjs` from the repo root; `bin/check-docs.mjs` and `bin/shared-rules.mjs` are copies of Theia's shared docs check from `ai/bin/`, kept here because a public repository's workflow cannot use an action from a private one.

`INDEX.md` maps topics to paths.
