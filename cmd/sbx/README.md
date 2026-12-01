# sbx

The `sbx` command: build a project's sandbox image, publish it under a pin, and launch, list, reach, exec into, deploy to and remove sandboxes on any provider. Every command prints its result as one line of JSON on stdout, which is the interface for agents and CI, and logs to stderr; `exec` passes the guest command's own output through instead. Why the CLI works this way is in [ADR 0010](../../docs/decisions/0010-cli.md).

| File | What it does |
| :--- | :--- |
| `main.go` | `main`, `run` and the command table; the common flags, the config file's path, and loading the spec and the provider; usage errors exit 2, failures print `sbx: <error>` and exit 1, and `exec` exits with the guest command's code. |
| `config.go` | The config file: strict TOML decoding that names each unknown or mistyped field with its line, each `[providers.<name>]` table decoded strictly into that provider's own `Config`, and the shared `domain` and `build.repo` filled in. |
| `providers.go` | The provider registry, the one place a provider is named: one line maps a name to its constructor. |
| `commands.go` | `build`, `publish`, `new`, `ls`, `url`, `exec` and `rm`, the JSON they print, secrets from the environment, public URLs and ids by unique prefix. |
| `deploy.go` | `deploy`: the project directory of the last commit as a gzip tar through `git archive`, carried to the guest agent over the provider's route to port 19080 through a loopback forward. |
| `ingress.go` | `ingress`: serves the shared ingress for the project's ports with the configured certificate, resolving public names through the provider, until it is idle. |
| `fake_test.go` | A provider kept in a JSON file, registered as `fake`, whose capabilities come from its config table. |
| `main_test.go` | Every command end to end through `run` against the fake provider under two sets of capabilities, an in-process registry, a fake build CLI, a file pin store and the real guest agent; setup from one config file; config path precedence; ids by prefix; missing pins, secrets and commits; unsupported architectures; config errors; usage; the ingress. |

## Setup

Setup is one provider login and one config file. The login is the provider's own (for `lambda-microvm`, an AWS profile from `aws sso login` or any other source the AWS SDK's default chain reads); registry pushes and pulls use Docker's credential config, which for ECR is the `docker-credential-ecr-login` helper on the same AWS login. The config file is `--config`, else `$SBX_CONFIG`, else `$XDG_CONFIG_HOME/sbx/config.toml`, else `~/.config/sbx/config.toml`:

```toml
provider = "lambda-microvm"              # the default provider; --provider picks another
domain = "sbx.example.com"               # sandboxes are <port>-<id>.<domain>
pins = "ssm:/sbx/pins"                   # the pin store location (pin/README.md)

[build]
repo = "123456789012.dkr.ecr.us-east-1.amazonaws.com/sbx"
s3_cache = { bucket = "acme-sbx-cache", region = "us-east-1" }   # optional; default the repo's cache tags

[ingress]                                # read only by sbx ingress
listen = ":443"                          # default :443; tls ports listen on the same host
idle = "15m"                             # default 15m; 0 never stops
cert = "/etc/sbx/wildcard.pem"           # PEM chain; key defaults to the same file
key = "/etc/sbx/wildcard.key"
# acme_dir = "/var/lib/sbx/acme"         # instead of cert: obtain *.<domain> by ACME DNS-01
# acme_directory = ""                    # default Let's Encrypt production

[providers.lambda-microvm]
region = "us-east-1"
image = "theia"
egress = ["<egress network connector ARN>"]
bucket = "acme-sbx-artifacts"
build_role = "arn:aws:iam::123456789012:role/sbx-image-build"
base_image = "<base MicroVM image ARN>"
base_image_version = ""
memory_mib = 8192
```

Each `[providers.<name>]` table is that provider's settings: for `lambda-microvm`, the fields of its `Config` in [provider/lambdamicrovm/](../../provider/lambdamicrovm/README.md). `domain` and `build.repo` are set once at the top and handed to the provider; a provider table that sets them, an unknown key or a table for a provider sbx doesn't know is refused, naming the field. The project spec is `./sbx.toml` or `--spec`, and its directory is the project.

## Commands

Every command takes `--config`, `--spec` and `--provider` before its arguments. An id is any unique prefix of a live sandbox's id: an exact id wins, an ambiguous prefix fails listing its matches, and no match is `no sandbox <prefix>`.

| Command | What it does | stdout |
| :--- | :--- | :--- |
| `sbx build [--arch <arch>]...` | Builds the spec's image for each architecture the provider runs, or only the ones given, which must be among them; an image already in the registry is a cache hit. | `{"image": "<key>", "archs": ["arm64"]}` |
| `sbx publish [--pin <name>]` | Builds as `build` does for every architecture the provider runs, publishes the key to the provider for each, then points the pin (default the spec's `name`) at the key. | `{"image": "<key>", "archs": ["arm64"], "pin": "demo"}` |
| `sbx new [--pin <name> \| --image <key>]` | Reads the spec's secrets from environment variables of the same names, refusing with the missing names; resolves the pin (default the spec's `name`), a missing pin naming the pin and its store; logs the provider's maximum lifetime when it has one; publishes the key for the provider's first architecture (a cache hit when published) and launches, returning once the sandbox is ready. | `{"id": "<id>", "state": "running", "image": "<key>", "arch": "arm64", "expires": "<RFC 3339>", "urls": {"web": "https://web-<id>.<domain>", "mqtt": "tls://mqtt-<id>.<domain>:8883"}}` |
| `sbx ls` | Lists the provider's live sandboxes. | `[{"id", "state", "image", "arch", "expires"}]` |
| `sbx url <id> [<port>]` | The public URLs of the spec's ports, or of one port. | `{"id": "<id>", "urls": {"web": "https://web-<id>.<domain>"}}` |
| `sbx exec <id> -- <command>...` | Runs the command in the sandbox and exits with its exit code. | the command's own stdout |
| `sbx deploy <id>` | Sends the project directory as of the last commit (`git archive HEAD`; uncommitted changes are not sent) to the guest agent, which runs the deploy hook and waits for ready; progress goes to stderr. | `{"id": "<id>", "revision": "<commit>"}` |
| `sbx rm <id>` | Terminates the sandbox; removing one that is already gone succeeds. | `{"id": "<id>"}` |
| `sbx ingress` | Serves the shared ingress for the spec's ports: the HTTPS front on `ingress.listen` and each `tls` port's public port, routing `<port>-<id>.<domain>` to the provider's route for that guest port, until no connection has been open for `ingress.idle`. | nothing |

`expires` is left out where the provider doesn't know it. An `https` port's URL is `https://<port>-<id>.<domain>` on 443, and a `tls` port's is `tls://<port>-<id>.<domain>:<public>`, the name a client puts in its TLS server name.
