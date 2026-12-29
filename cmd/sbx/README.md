# sbx

The `sbx` command: build a project's sandbox image, publish it under a pin, and launch, list, reach, exec into, deploy to, recreate, resume and remove sandboxes on any provider. Every command prints its result as one line of JSON on stdout, which is the interface for agents and CI, and logs to stderr; `exec` passes the guest command's own output through instead. Why the CLI works this way is in [ADR 0010](../../docs/decisions/0010-cli.md).

| File | What it does |
| :--- | :--- |
| `main.go` | `main`, which fills the build's module version from `debug.ReadBuildInfo`, `run` and the command table; the common flags, the config file's path, and loading the spec and the provider; usage errors exit 2, failures print `sbx: <error>` on one stderr line with control characters shown as Go escapes (such as `\x1b` and `\r`) and exit 1, and `exec` exits with the guest command's code. |
| `config.go` | The config file: strict TOML decoding that names each unknown or mistyped field with its line, `build.agent` with one key per architecture, each `[providers.<name>]` table decoded strictly into that provider's own `Config` (less its `env`, whose names and values are checked as the table is decoded and against the spec's `secrets` by `new` and `recreate`), and the shared `domain` and `build.repo` filled in, refused in a provider table in any letter case. |
| `providers.go` | The provider registry, the one place a provider is named: one line maps each of `lambda-microvm`, `vercel`, `modal` and `local` to its constructor, through `noContext` for a `New` that takes no context. |
| `commands.go` | `build`, `publish`, `capabilities`, `version`, `new`, `ls`, `url`, `exec`, `recreate`, `resume` and `rm`, the JSON they print, secrets from the environment, the provider's `env` in each launch, public URLs and ids by unique prefix. |
| `forward.go` | `forward`: listens locally and tunnels each connection to a guest port through `ingress.Dial` and `bridge.Splice`, keeping the provider's route until it stops working or its `Route.Refresh` passes, looking it up again each `Route.Refresh` while a connection is open, and draining open connections on interrupt. |
| `deploy.go` | `deploy`: the project directory of the last commit as a gzip tar through `git archive`, handed to the provider's `Deploy`, which carries it to the guest agent with the provider's own credentials. |
| `ingress.go` | `ingress`: serves the shared ingress for the project's ports with the configured certificate, resolving each public name through the chosen provider, then every other configured provider, until it is idle. |
| `fake_test.go` | A provider kept in a JSON file, registered as `fake` and `fake-other`, whose capabilities, guest agent, agent token and routes come from its config table, with a route file read and a line logged on each lookup, and whose `ls` leaves out terminated sandboxes that `Get` still reports. |
| `main_test.go` | Exercises every command through `run` with a fake provider under two sets of capabilities, an in-process registry, a fake build CLI, a file pin store and the real guest agent. Checks configuration, command output and exit codes, failure diagnostics, multiline help and usage, ingress routing and port forwarding. |

## Install

Each release is a GitHub release named for its `v0.x.y` or `v1.x.y` tag, with `sbx`, `sbx-agent` and `sbx-acceptance` archives for darwin and linux on amd64 and arm64 (`sbx-agent` is linux only) and a `checksums.txt`. With Go installed, `go install github.com/theia-vision-inc/sbx/cmd/sbx@vX.Y.Z` installs the same version, and `sbx version` prints it. Why releases work this way is in [ADR 0014](../../docs/decisions/0014-releases.md).

## Setup

Setup is one provider login and one config file. The login is the provider's own (for `lambda-microvm`, an AWS profile from `aws sso login` or any other source the AWS SDK's default chain reads); registry pushes and pulls use Docker's credential config, `~/.docker/config.json` or else `$DOCKER_CONFIG/config.json` (so a process with no `HOME` sets `DOCKER_CONFIG`), which for ECR is the `docker-credential-ecr-login` helper on the same AWS login; with neither, they use Podman's `auth.json` from `$REGISTRY_AUTH_FILE`, `$XDG_RUNTIME_DIR/containers/` or `$XDG_CONFIG_HOME/containers/` (default `~/.config/containers/`). A registry is reached over HTTPS unless its host is `localhost`, a loopback address or an RFC 1918 address, so a registry elsewhere, a `.local` name included, serves HTTPS; a blob redirect from a registry to a private or link-local IP address on another host is refused. The config file is `--config`, else `$SBX_CONFIG`, else `$XDG_CONFIG_HOME/sbx/config.toml`, else `~/.config/sbx/config.toml`:

```toml
provider = "lambda-microvm"              # the default provider; --provider picks another
domain = "sbx.example.com"               # sandboxes are <port>-<id>.<domain>
pins = "ssm:/sbx/pins"                   # the pin store location (pin/README.md)

[build]
repo = "123456789012.dkr.ecr.us-east-1.amazonaws.com/sbx"
s3_cache = { bucket = "acme-sbx-cache", region = "us-east-1" }   # optional; default the repo's cache tags
agent = { arm64 = "dist/sbx-agent-linux-arm64", amd64 = "dist/sbx-agent-linux-amd64" }   # the guest agent per architecture

[ingress]                                # read only by sbx ingress
listen = ":443"                          # default :443; tls ports listen on the same host
idle = "15m"                             # default 15m; 0 never stops
cert = "/etc/sbx/wildcard.pem"           # PEM chain; key defaults to the same file
key = "/etc/sbx/wildcard.key"
# acme_dir = "/var/lib/sbx/acme"         # instead of cert: obtain *.<domain> from Let's Encrypt by DNS-01

[providers.lambda-microvm]
region = "us-east-1"
image = "theia"
egress = ["<egress network connector ARN>"]
bucket = "acme-sbx-artifacts"
build_role = "arn:aws:iam::123456789012:role/sbx-image-build"
base_image = "<base MicroVM image ARN>"
base_image_version = ""
memory_mib = 8192
env = { HTTPS_PROXY = "http://egress.internal:3128" }   # any provider's table; every sandbox launched on it gets these
```

`build.agent` names the `sbx-agent` binary the builder puts in each architecture's image, a path on this machine, relative to the working directory unless absolute; `build` and `publish` refuse an architecture the provider runs that has no binary, naming `build.agent.<arch>`. Build the binaries from the sbx checkout that matches the CLI, as [build/README.md](../../build/README.md) shows.

Each `[providers.<name>]` table is that provider's settings, the `toml` fields of its `Config`: [lambda-microvm](../../provider/lambdamicrovm/README.md), [vercel](../../provider/vercel/README.md) (`vcr`, `arch`, `agent`, `vcpus`), [modal](../../provider/modal/README.md) (`app`, `agent`, `registry_secret`, `egress`, `memory_mib`) and [local](../../provider/local/README.md) (`dir`, `memory_mib`, `cpus`, `disk_gib`). `agent`, the in-guest command that starts the guest agent, defaults to `["/usr/local/bin/sbx-agent", "/sbx/sbx.toml"]`, the image's own entrypoint. `domain` and `build.repo` are set once at the top and handed to the provider; a provider table that sets them (in any letter case), an unknown key or a table for a provider sbx doesn't know is refused, naming the field. `env`, in any provider's table and read by the CLI rather than the provider, is a table of environment variable names to strings that `new` and `recreate` put in the launch config's `Env`, so the guest agent gives them to every service, the ready and deploy commands and `exec` once the launch config is delivered; the seed and an image build's ready check run before that, so a project's `ready` must pass without them, as it must without secrets ([ADR 0012](../../docs/decisions/0012-guest-lifecycle.md)). A `PATH` set here reaches child processes but not the agent's own lookup of a command's program, so a program outside the agent's `PATH` is named by its full path. A provider with no `env` gives its sandboxes none; a name that is not an environment variable name, a value that is not a string or a string holding a NUL byte (which no process can receive in its environment) is refused when the table is decoded, and a name that is one of the spec's `secrets` is refused by `new` and `recreate` before they touch the provider, each naming `providers.<name>.env.<key>`. The project spec is `./sbx.toml` or `--spec`, and its directory is the project.

## Commands

Every command takes `--config`, `--spec` and `--provider` before its arguments. An id is any unique prefix of a live sandbox's id: an exact id wins, an ambiguous prefix fails listing its matches, and no match is `no sandbox <prefix>`.

| Command | What it does | stdout |
| :--- | :--- | :--- |
| `sbx build` | Builds the spec's sandbox image, the user's image plus the guest agent and the spec, for each architecture the provider runs; an image already in the registry is a cache hit, and `built` lists the architectures it built, empty when every one hit. | `{"image": "<key>", "archs": ["arm64"], "built": ["arm64"]}` |
| `sbx publish [--pin <name>]` | Builds as `build` does for every architecture the provider runs, printing `built` as `build` does, publishes the key to the provider for each, then points the pin (default the spec's `name`) at the key. | `{"image": "<key>", "archs": ["arm64"], "built": [], "pin": "demo"}` |
| `sbx capabilities` | Prints the provider's declared capabilities ([provider/README.md](../../provider/README.md#capabilities)), which the [acceptance run](../sbx-acceptance/README.md) branches on; `max_lifetime` is a Go duration, left out with `memory_quota` when the provider has none. | `{"isolation": "vm", "hosting": "self-hosted", "memory_snapshot": true, "auto_resume": true, "max_lifetime": "8h0m0s", "raw_tcp": false, "archs": ["arm64"], "memory_quota": "<limit>"}` |
| `sbx version` | Prints the module version this binary was built from: the release tag for `go install github.com/theia-vision-inc/sbx/cmd/sbx@<tag>`, a pseudo-version for a build from a checkout (the tag itself when the checkout is exactly at one, `+dirty` appended when the tree was modified). It reads no config file, spec or provider, and takes no arguments. | `{"version": "v1.2.3"}` |
| `sbx new [--pin <name>]` | Reads the spec's secrets from environment variables of the same names, refusing with the missing names; resolves the pin (default the spec's `name`), a missing pin naming the pin and its store; logs the provider's maximum lifetime when it has one; refuses, naming the architecture and `sbx publish --provider <name>`, when the registry lacks the image for the provider's first architecture; publishes the key for that architecture (a cache hit when published) and launches, returning once the sandbox is ready. The image carries its own spec, which the agent checks the secrets against, so the working tree's spec must be the one the pinned image was built with, or the sandbox fails to get ready when the secrets differ. | `{"id": "<id>", "state": "running", "image": "<key>", "arch": "arm64", "expires": "<RFC 3339>", "urls": {"web": "https://web-<id>.<domain>", "mqtt": "tls://mqtt-<id>.<domain>:8883"}}` |
| `sbx ls` | Lists the provider's live sandboxes. | `[{"id", "state", "image", "arch", "expires"}]` |
| `sbx url <id>` | The public URLs of the spec's ports. | `{"id": "<id>", "urls": {"web": "https://web-<id>.<domain>"}}` |
| `sbx exec <id> -- <command>...` | Runs the command in the sandbox and exits with its exit code. | the command's own stdout |
| `sbx forward [--listen 127.0.0.1:0] <id> <guest-port>` | Listens on the local address and tunnels each connection to the sandbox's guest port over the route the provider gives for it, so a local tool reaches a guest service the spec does not publish (Modal tunnels only the spec's ports, so there a port outside the spec is refused); the route is looked up when the forward has none, when a connection cannot be opened over the one it keeps, by the first connection after the `Refresh` the route names has passed, and again each `Refresh` while a connection is open, which keeps a Vercel sandbox up; a client that closes its write side still gets the guest's whole response on a direct route or a guest agent that negotiates the `sbx-half-close` bridge subprotocol (an older agent closes the connection at that point); a connection whose route or guest port fails is closed, an `Accept` error is logged and retried a second later, and the listener keeps serving until interrupted, then waits up to 5 s for open connections to finish; a guest port outside 1-65535 is a usage error. | `{"listen": "127.0.0.1:<port>"}` once listening |
| `sbx deploy <id>` | Sends the project directory as of the last commit (`git archive HEAD`; uncommitted changes are not sent) to the guest agent, which removes the files the commit deleted since the last deploy, runs the deploy hook and waits for ready; progress goes to stderr. | `{"id": "<id>", "revision": "<commit>"}` |
| `sbx recreate <id>` | Reads the spec's secrets as `new` does, launches a sandbox on the image key and architecture of sandbox `<id>`, returning once it is ready, then terminates `<id>`; an id that matches no live sandbox, such as one past its provider's lifetime, is taken as an exact id the provider still reports. If `<id>` cannot be terminated, it fails and logs the new sandbox's id. The image carries its own spec, which the agent checks the secrets against, so the working tree's spec must be the one `<id>`'s image was built with: run it from that commit, or the new sandbox fails to get ready when the secrets differ. | as `new`, for the new sandbox |
| `sbx resume <id>` | Starts a suspended sandbox again through the provider's `Resume` and prints it from `Get`, returning when `Resume` does: on Vercel once the guest agent is ready after a cold boot of the sandbox's own saved disk, so its files are kept, its processes start afresh and it keeps its id and URLs; on `local` once the paused VM continues; on `lambda-microvm` once AWS accepts the resume, so the sandbox may still be starting. It needs neither the spec's secrets nor a build. A provider that cannot resume the sandbox fails with its own error, as Modal always does and Vercel does once the sandbox's snapshot has expired, and `recreate` is then the way back. | `{"id", "state", "image", "arch", "expires"}` |
| `sbx rm <id>` | Terminates the sandbox; removing one that is already gone succeeds. | `{"id": "<id>"}` |
| `sbx ingress` | Serves the shared ingress for the spec's ports: the HTTPS front on `ingress.listen` and each `tls` port's public port, routing `<port>-<id>.<domain>` to the route for that guest port from the first provider that has sandbox `<id>`: the chosen provider, then each other provider with a `[providers.<name>]` table, until no connection has been open for `ingress.idle`. | nothing |

`expires` is left out where the provider doesn't know it. An `https` port's URL is `https://<port>-<id>.<domain>` on 443, and a `tls` port's is `tls://<port>-<id>.<domain>:<public>`, the name a client puts in its TLS server name.
