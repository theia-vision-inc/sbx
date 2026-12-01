# 0013 — A Go program drives the `sbx` CLI through the Acceptance cases on each provider and prints a JSON report

## Context

sbx's first release passes when one project spec runs on all four providers by changing only `--provider`: the sandbox is ready, its HTTPS URL opens with no setup, a device connects with mutual TLS on its extra ports, `sbx deploy` puts a new commit live, and idle suspend and resume and `sbx rm` behave as the provider's declared capabilities say. Switching provider must never rebuild what is built for that architecture, and the build, cold start, resume and deploy times are recorded per provider to show the capability differences. The run needs real cloud accounts, logins and a deployed ingress, so it cannot run in `./bin/verify`, but its own logic must be tested there. Only the project knows how to tell a new commit is live and which credentials its devices present, and nothing in the CLI printed a provider's capabilities.

## Decision

[`cmd/sbx-acceptance`](../../cmd/sbx-acceptance/README.md) is a Go `main` package that takes the `sbx` binary, the project directory, an acceptance config and the providers, runs the cases on each provider in the order given, and prints one line of JSON.

- **It drives the CLI, not the packages.** Every step is an `sbx` command run in the project directory with no `--config`, so the run exercises exactly what people and CI run, from one spec and one config file, and the only thing that changes between providers is `--provider`.
- **`sbx capabilities` prints a provider's capabilities as JSON**, the one CLI addition: the run branches only on what the provider declares, as the CLI does, and the report carries the capabilities beside the times they explain.
- **A Go program, not a `go test` behind a build tag.** Its output is the report on stdout and its exit code says whether every case passed, which a tagged test would bury in `go test`'s own output and exit codes; its flags are flags rather than `-args`; and `./bin/verify` never runs it because nothing invokes the binary, while its unit tests run there against a fake `sbx`.
- **Cases in order, cleanup always.** `capabilities`, `publish`, `ready`, `https`, `devices`, `deploy`, `resume` and `rm`; a case that depends on a failed one does not run and is left out of the report, and `rm` runs whenever a sandbox was launched, on a context that an interrupt does not cancel, so a failed run leaves no sandbox behind.
- **Cache hits come from the image key.** The builder is content-addressed and skips an architecture whose image the registry holds ([ADR 0002](0002-image-builder.md)), so the run checks that every provider's `publish` prints the same key and reports `cache_hit` when earlier providers already published every architecture this one runs; a different key fails the case, because it means the project changed mid-run. The build time is recorded either way.
- **HTTPS uses Go's default trust.** `net/http` with the system roots and no client setup is the "browser with no setup" case; any HTTP status answers. Keep-alives are off, so no probe holds a connection that would keep the sandbox from going idle.
- **Device ports use the project's own credentials.** Each `tls` URL gets a TLS handshake with the client certificate, key and CA the acceptance config names for that port, then a half-second read: TLS 1.3 sends a refused client certificate as an alert after the client's handshake finishes, so a timeout or data means the guest accepted the device, and an alert or close means it did not.
- **A deploy commits a marker in a temporary worktree.** The guest agent does not tell the app its revision, and a tree cannot name its own commit, so the run checks `HEAD` out with `git worktree add --detach`, writes a fresh random marker to the file the acceptance config names, commits it there, and deploys with `--spec` pointing into the worktree; it passes once `deploy` reports that commit and the configured URL serves the marker. The project's checkout, branches and `HEAD` never move, and the worktree is removed afterwards.
- **Resume follows `auto_resume`.** Without it the case is `not_applicable`, naming the capability; with it, the run waits the spec's `policy.idle`, polls `sbx ls` until the sandbox is `suspended`, and times the first request until it answers.
- **Its own pin.** `publish` and `new` use `<spec name>/acceptance`, so a run never moves the pin a project's CI publishes.
- **The standard library and go-toml/v2.** `os/exec`, `net/http`, `crypto/tls` and `flag` cover everything, and the acceptance config decodes strictly with the TOML parser the spec and the CLI use. Waits are a fixed poll interval under one per-case timeout.

## Consequences

- The run needs everything a real deployment needs: each provider's login, the one config file with every provider's table, the spec's secrets in the environment, and `sbx ingress` serving the domain for all of them, because every sandbox's names go through it.
- The project must be a git repository whose `HEAD` holds `sbx.toml`, and its acceptance config names a file and a URL that serves it; a deploy commit stays in the object store, unreachable, until git collects it.
- A case that keeps failing takes the whole case timeout before it reports, ten minutes by default.
- Providers run one after another, so the times do not compete for the machine or the registry, and the run takes as long as all of them.
- `cache_hit` is inferred from the key and the architectures, not observed in the registry; the builder's own tests prove that a key already in the registry builds nothing.
- The resume time includes the ingress's routing and the provider's resume, as a user would see them.

## Alternatives

- **A `go test` behind a build tag.** It would reuse the test harness, but the report and exit code would mix with `go test`'s, flags would go through `-args`, and a forgotten tag in CI would run live cases.
- **A shell script with `jq` and `curl`.** It is the shape `actions/preview` uses, but timing, TLS handshakes with client certificates and a strict config are clumsy in shell, and `curl` brings its own trust store rather than the system's.
- **Calling the provider and builder packages directly.** It would skip process startup, but it tests a path nobody uses and needs a second copy of the CLI's config loading.
- **Reporting rebuilds from the CLI.** A `built` field in `publish`'s JSON would observe a cache hit directly, but it widens the builder's interface for this one caller; the key comparison gives the same answer.
- **Deploying the existing `HEAD`.** Nothing would show the sandbox runs the deployed tree rather than the image's, since the image was built from the same files.
- **Committing in the project's own checkout.** It would move the user's branch and fail on a dirty tree.
- **Retrying with `cenkalti/backoff`.** Every wait here is a fixed poll under a deadline, which a ten-line loop expresses without a new direct dependency.
