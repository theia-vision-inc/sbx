# 0011 — A composite action runs a tested script that publishes on push and keeps one sandbox and one comment per pull request

## Context

Plan B.5 has CI publish a project's image by moving a pin, which `sbx new` reads, and the plan's CI recipe adds a sandbox per pull request with a comment, removed when the pull request closes. The recipe has to work on every provider without a provider-specific step, take provider credentials as secrets the project maps, and be something a project consumes from this repository rather than copies. Its logic (which event does what, finding the comment again, replacing the previous sandbox, failing loudly) has to be tested by `./bin/verify` like the rest of the code, with no real GitHub or provider.

## Decision

[`actions/preview`](../../actions/preview/README.md) is a composite action whose steps set up Go, build `sbx` from the action's own commit, and run `preview.sh`.

- **A composite action, used as a step.** The project's own workflow keeps its triggers, `permissions`, `concurrency`, checkout, registry login and BuildKit setup, and maps its secrets into the step's `env`, which the action's steps inherit. Provider credentials and the spec's `secrets` therefore reach `sbx` under whatever names the provider and the spec use, without the action listing any of them, so no provider is named anywhere in the recipe.
- **`sbx` is built from the action's commit.** The runner downloads the whole repository at the ref the workflow pins, so `go build ./cmd/sbx` from `github.action_path` builds exactly the CLI the action was tested with, with Go from the repository's own `go.mod`. One pin, the action's commit, fixes both.
- **The logic is a bash script, `preview.sh`, not inline YAML**, so a Go test runs it directly. The test puts a fake `sbx` and a fake `gh` on `PATH` (wrappers that re-run the test binary with a role, so the fakes are Go code in the test), holds the comments in a file, and drives each event through the runner's own `GITHUB_EVENT_NAME` and `GITHUB_EVENT_PATH`. The test lives beside the action, under `actions/` rather than `.github/actions/`, because `go test ./...` skips directories whose names start with a dot.
- **Events.** Any event other than `pull_request` runs `sbx publish`, moving the project's default pin; the workflow's `on:` decides which branches. `closed` removes the sandbox. Every other action runs `sbx publish --pin pr-<n>` and `sbx new --pin pr-<n>`, then removes the previous sandbox, so the old URL keeps working until the new one is ready; the workflow's `types:` picks which actions run.
- **One comment per pull request, found by a marker that carries the sandbox id.** The comment starts with `<!-- sbx-preview id=<id> -->`; a run lists the pull request's comments through `gh api --paginate`, takes the first one by a bot whose body starts with the marker, and updates it in place or creates it. The id in the marker is the only record of which sandbox belongs to the pull request, so no state lives outside GitHub and the provider. Only bot comments count, so a person can't make the action remove another pull request's sandbox.
- **Failures fail the job.** A failed publish or launch rewrites the comment to name the command and link the run, and keeps the previous sandbox's id in the marker. The comment names a new sandbox before the previous one is removed, so a failed removal fails the job without losing track of the new one; the marker is cleared only after a removal on close succeeds, so a failed close keeps the id for a rerun.
- **`gh api` with the job's token** writes the comment, with `contents: read` and `pull-requests: write` as the job's only permissions; `jq` reads the event and `sbx`'s JSON. Both ship on GitHub's hosted runners.
- **No YAML or shell lint joins `bin/verify`.** shellcheck isn't installable through Go, and actionlint lints workflow files, not an action's metadata, so neither would check this action.

## Consequences

- The project's workflow carries the setup the action can't know: the registry login for `build.repo`, a BuildKit builder that exports its cache, QEMU when the runner's architecture differs from the provider's, and the provider's credentials.
- A comment written with a personal access token is not a bot's, so it is never found again and each run starts a new comment and a new sandbox; the action expects the job's token or a GitHub App's.
- Two runs for one pull request at once would race on its comment and launch two sandboxes; the example workflow serializes them with a `concurrency` group per pull request that never cancels a running job.
- `pr-<n>` pins stay in the pin store after their pull requests close, because the pin store has no delete.
- Forked pull requests get no secrets and a read-only token, so the example skips them.
- `setup-go` sets the job's Go version to this repository's for the rest of the job.

## Alternatives

- **A reusable workflow (`workflow_call`).** It could own the triggers and permissions, but secrets reach it only by name or with `secrets: inherit`, and it can't map an unknown set of secrets into environment variables, so it would have to name each provider's credentials; the caller would also lose its own checkout and setup steps.
- **A JavaScript action with `@actions/github`.** It would carry the comment logic in a typed language, but needs a bundled `node_modules` in the repository and a second toolchain beside Go for a few REST calls `gh` already makes.
- **`peter-evans/find-comment` and `create-or-update-comment`.** They find and write the comment, but the marker's id still needs parsing, and logic split across action steps can only be tested on GitHub.
- **`go install github.com/theia-vision-inc/sbx/cmd/sbx@<ref>` from an input.** It works without the action's checkout, but adds a second version to pin that can drift from the action's own.
- **A release binary downloaded per run.** Faster than a build, but the repository publishes no releases, and the version would again be a second pin.
- **Removing the previous sandbox before launching the next.** It frees provider quota sooner, but the pull request has no working URL while the new sandbox starts, and a failed launch would leave none.
