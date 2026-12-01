# sbx-acceptance

The cross-provider acceptance run: one program that runs sbx's Acceptance cases against each named provider through the `sbx` CLI, from one project spec and one sbx config file, changing only `--provider`, and prints one line of JSON with each case's result and the build, cold start, resume and deploy times. It exits 0 when every case on every provider passes or does not apply, 1 when one fails, and 2 on a usage or config error. It never moves the project's checkout, branches or `HEAD`: the deploy case's temporary worktree is registered under `.git/worktrees` while it runs and removed afterwards, and its commit stays in the object store, unreachable, until git collects it. The report goes to stdout and sbx's own logs pass through to stderr. Why it works this way is in [ADR 0013](../../docs/decisions/0013-acceptance-run.md).

| File | What it does |
| :--- | :--- |
| `main.go` | `main` and `run`: the flags, the project's spec at `<project>/sbx.toml`, the acceptance config, the report on stdout and the exit code. |
| `config.go` | The acceptance config: strict TOML decoding that names an unknown or mistyped field, the deploy check and each device port checked against the spec's ports, and the device certificates and CAs loaded, relative to the config file. |
| `driver.go` | The cases in order for each provider, each `sbx` call with its timeout, interrupted with SIGINT, and the last line of its stderr as the reason, the `built` checks, the memory-snapshot time targets, the deploy commit in a temporary worktree, polling until the case timeout, and the report. |
| `probe.go` | The two probes: an HTTPS GET verified against the system trust store that keeps no connection open, and a TLS handshake with a port's device credentials that waits three seconds for the guest to refuse them. |
| `fake_test.go` | A fake `sbx`, the test binary itself behind a wrapper script, answering from a JSON script of per-provider capabilities, URLs, delays, failures and built architectures, keeping its sandboxes and its registry in files, and terminating a launch it is interrupted in. |
| `main_test.go` | Every case passing on three providers with times recorded, a cache hit for the second provider on the same architecture and resume not applicable without `auto_resume`; each case failing with its reason and the later cases left out, including an interrupted launch, a sandbox that is not running, and a rebuild; the memory-snapshot time targets and the short resume poll; an interrupt while the deploy worktree is added and during the deploy; usage and config errors; against a local HTTPS server and a mutual-TLS device server. |

## Run it

Build `sbx`, the run and the guest agent binaries from the same checkout, with the config file's `build.agent.<arch>` naming the agent binaries ([build/README.md](../../build/README.md)), then, from anywhere:

```sh
go build -o bin/sbx ./cmd/sbx
go build -o bin/sbx-acceptance ./cmd/sbx-acceptance
for arch in arm64 amd64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o dist/sbx-agent-linux-$arch ./cmd/sbx-agent
done
SBX_CONFIG=~/.config/sbx/config.toml API_KEY=... \
  bin/sbx-acceptance --sbx bin/sbx --project ../core --acceptance ../core/acceptance.toml \
  lambda-microvm vercel modal local | jq .
```

Before a run:

- **One sbx config file** holds every provider's `[providers.<name>]` table, the shared `domain`, `pins`, `build.repo`, `build.agent` and `[ingress]` ([cmd/sbx/README.md](../sbx/README.md)). The run passes no `--config`, so every `sbx` call reads the same file: `$SBX_CONFIG` or the default path.
- **Each provider's login** is in place: an AWS profile for `lambda-microvm`, Vercel's and Modal's tokens as their READMEs say, and QEMU with HVF or KVM for `local`.
- **The shared ingress serves the domain**: `sbx ingress` runs on the host `*.<domain>` points at, with a `[providers.<name>]` table for every provider, so each sandbox's `https` and `tls` names reach it ([ingress/README.md](../../ingress/README.md)).
- **The spec's secrets** are in the environment, as `sbx new` reads them.
- **The project is committed.** Deploys send commits, so `sbx.toml` and the deploy check's file path must be in the repository.

The run moves its own pin, `<spec name>/acceptance`, so it never moves the pin a project's CI publishes.

## The acceptance config

The project's own probes, which only the project knows. Paths are relative to the file:

```toml
timeout = "10m"                       # each case's limit; default 10m

[deploy]
file = "web/static/sbx-acceptance.txt"   # relative to the project; the run writes a fresh marker here in a new commit
port = "web"                             # an https port of the spec that serves it
path = "/static/sbx-acceptance.txt"      # the URL path at which it is served

[devices.device]                      # one table per tls port of the spec that needs credentials
cert = "certs/device.pem"             # the client certificate and key for mutual TLS, set together
key = "certs/device.key"
ca = "certs/device-ca.pem"            # the CA the guest's certificate chains to; default the system trust store
```

A `tls` port with no `[devices.<port>]` table is reached with no client certificate and verified against the system trust store.

## The cases

Each provider runs these in order. A failed `capabilities` or `publish` ends the provider; `https`, `devices`, `deploy` and `resume` run only on a sandbox `new` returned `running`; a case that does not run is left out of the report. `rm` runs whenever `new` printed a sandbox, even after a failure or an interrupt, and an interrupted `sbx new` gets SIGINT and a minute to let the provider terminate the sandbox it was launching.

| Case | What it checks | Time |
| :--- | :--- | :--- |
| `capabilities` | `sbx capabilities` prints the provider's declared capabilities, which the report carries and `resume` branches on. | |
| `publish` | `sbx publish --pin <pin>` succeeds with the same image key every earlier provider in the run published, and its `built` holds only architectures the provider runs and none an earlier provider published. It is a cache hit, `cache_hit: true`, when `built` is empty. | `build` |
| `ready` | `sbx new --pin <pin>` returns a sandbox in state `running`; `new` returns only once the spec's ready check passes. A provider that declares `memory_snapshot` must do so within 20 s. `cold_start` is all of `sbx new`: the pin lookup, the registry check, the provider's idempotent publish, the launch and the ready wait. | `cold_start` |
| `https` | Every `https` URL `new` printed answers over TLS verified against the system trust store, with any HTTP status. | |
| `devices` | For every `tls` URL, a TLS handshake to `<port>-<id>.<domain>:<public>` with that port's device credentials completes, and the guest does not end the connection within three seconds. | |
| `deploy` | The run checks the project's `HEAD` out in a temporary worktree, commits a fresh marker to `deploy.file` there, and runs `sbx deploy --spec <worktree>/sbx.toml <id>`; the case passes once `deploy` reports that commit and `deploy.port` serves the marker at `deploy.path`. The worktree is removed afterwards. | `deploy` |
| `resume` | Not applicable when the provider declares `auto_resume` false. Otherwise the run leaves the sandbox untouched for the spec's `policy.idle`, polls `sbx ls` until it reports the sandbox `suspended`, then times the first request until it answers, retrying every 100 ms; a provider that declares `memory_snapshot` must answer within 2 s. A spec with no `policy.idle` fails. | `resume` |
| `rm` | `sbx rm <id>` succeeds and `sbx ls` then no longer lists the sandbox. | |

Other waits poll every five seconds until the case timeout; an `sbx` call that outlives the timeout gets SIGINT, then is killed if it has not exited a minute later.

## The report

```json
{"pass": false, "providers": [
  {"provider": "lambda-microvm", "pass": true,
   "capabilities": {"isolation": "vm", "hosting": "self-hosted", "memory_snapshot": true, "auto_resume": true, "max_lifetime": "8h0m0s", "raw_tcp": false, "archs": ["arm64"]},
   "image": "<key>", "cache_hit": false,
   "times": {"build": 412.5, "cold_start": 18.2, "resume": 1.9, "deploy": 9.4},
   "cases": [{"case": "capabilities", "status": "pass"}, {"case": "resume", "status": "pass"}]},
  {"provider": "vercel", "pass": false, "cache_hit": false,
   "times": {"build": 300.1, "cold_start": 45.0, "resume": null, "deploy": null},
   "cases": [{"case": "deploy", "status": "fail", "reason": "sbx deploy: ..."},
             {"case": "resume", "status": "not_applicable", "reason": "the provider declares auto_resume false: a suspended sandbox does not resume on its next connection"}]}
]}
```

Times are seconds, `null` where the case did not run, does not apply, or failed before its time was taken. A case's `status` is `pass`, `fail` or `not_applicable`, with a `reason` for all but `pass`.
