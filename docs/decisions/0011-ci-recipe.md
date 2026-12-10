# 0011 — A composite action runs a tested script that publishes on push and keeps one sandbox and one comment per pull request

## Context

Plan B.5 has CI publish a project's image by moving a pin, which `sbx new` reads, and the plan's CI recipe adds a sandbox per pull request with a comment, removed when the pull request closes. The recipe has to work on every provider without a provider-specific step, take provider credentials as secrets the project maps, and be something a project consumes from this repository rather than copies. Its logic (which event does what, finding the comment again, replacing the previous sandbox, failing loudly) has to be tested by `./bin/verify` like the rest of the code, with no real GitHub or provider.

## Decision

[`actions/preview`](../../actions/preview/README.md) is a composite action whose steps set up Go, build `sbx` and the guest agents from the action's own commit, and run `preview.sh`.

- **A composite action, used as a step.** The project's own workflow keeps its triggers, `permissions`, `concurrency`, checkout, registry login and BuildKit setup, and maps its secrets into the step's `env`, which the action's steps inherit. Provider credentials and the spec's `secrets` therefore reach `sbx` under whatever names the provider and the spec use, without the action listing any of them, so no provider is named anywhere in the recipe.
- **`sbx` and its guest agents are built from the action's commit.** The runner downloads the whole repository at the ref the workflow pins, so `go build ./cmd/sbx` from `github.action_path` builds exactly the CLI the action was tested with, with Go from the repository's own `go.mod`, and the same commit's `cmd/sbx-agent` is built for linux arm64 and amd64, which `preview.sh` appends to the config as `build.agent`, so the agents in the images always match the CLI. The one action the recipe runs from elsewhere, `actions/setup-go`, is pinned by commit SHA, because it runs with every credential the workflow maps into the step; one pin, the action's commit, therefore fixes everything the action runs. setup-go's module cache is off: it hashes only files inside `GITHUB_WORKSPACE`, and `go.sum` lives under the action's path, so it could never restore and would warn on every run.
- **The logic is a bash script, `preview.sh`, not inline YAML**, so a Go test runs it directly. The test puts a fake `sbx` and a fake `gh` on `PATH` (wrappers that re-run the test binary with a role, so the fakes are Go code in the test), holds the comments in a file, and drives each event through the runner's own `GITHUB_EVENT_NAME` and `GITHUB_EVENT_PATH`. The test lives beside the action, under `actions/` rather than `.github/actions/`, because `go test ./...` skips directories whose names start with a dot.
- **Events.** Any event other than `pull_request` runs `sbx publish`, moving the project's default pin; the workflow's `on:` decides which branches. `closed` removes the sandbox. Every other action runs `sbx publish --pin <name>/pr-<n>` and `sbx new --pin <name>/pr-<n>`, then removes the previous sandbox, so the old URL keeps working until the new one is ready; the workflow's `types:` picks which actions run.
- **Pull request pins and comments are keyed by the spec's `name`.** Pins are global in a store, and a project's own pin is its spec's `name`, so `<name>/pr-<n>` is as distinct as that pin: two repositories sharing a store, or two specs in one repository, never launch each other's image or take over each other's comment. `preview.sh` reads `name` with Python's `tomllib`, the established TOML parser on the runner, rather than matching the file's text.
- **One comment per pull request, found by a marker that carries the sandbox id.** The comment starts with `<!-- sbx-preview <name> id=<id> -->`; a run lists the pull request's comments through `gh api --paginate`, takes the first one by a bot whose body starts with the marker, and updates it in place or creates it. The id in the marker is the only record of which sandbox belongs to the pull request, so no state lives outside GitHub and the provider. Only bot comments count, so a person can't make the action remove another pull request's sandbox.
- **Failures fail the job.** A failed publish or launch rewrites the comment to name the command and link the run, and keeps the previous sandbox's id in the marker. The comment names a new sandbox before the previous one is removed, so a failed removal fails the job without losing track of the new one; the marker is cleared only after a removal on close succeeds, so a failed close keeps the id for a rerun.
- **The comment states when the sandbox expires**, from `sbx new`'s `expires`, the end of its first session: a sandbox stops then, or later where its provider extends a sandbox in use, such as Vercel with the spec's `idle` ([ADR 0007](0007-vercel-provider.md)), and the pull request has no working URL from then until its next push; relaunching on expiry would need a scheduled run.
- **`gh api` with the job's token** writes the comment, with `contents: read` and `pull-requests: write` as the job's only permissions; `jq` reads the event and `sbx`'s JSON. `gh`, `jq` and Python 3.11 or later ship on GitHub's `ubuntu-latest` runners.
- **No YAML or shell lint joins `bin/verify`.** shellcheck isn't installable through Go, and actionlint lints workflow files, not an action's metadata, so neither would check this action.

## Consequences

- The project's workflow carries the setup the action can't know: the registry login for `build.repo`, a BuildKit builder that exports its cache, QEMU so it builds any architecture the provider runs, and the provider's credentials. The example runs QEMU unconditionally, so no step depends on the provider.
- Anyone who can push a branch runs the workflow from it with the pull request credentials, so those credentials bound what a branch can do. The example keeps the credentials that can move the default pin in a GitHub environment that only the default branch can use, and gives pull request runs credentials whose pin writes stop at `<name>/pr-*`.
- A comment written with a personal access token is not a bot's, so it is never found again and each run starts a new comment and a new sandbox; the action expects the job's token or a GitHub App's.
- Two runs for one pull request at once would race on its comment and launch two sandboxes; the example workflow serializes them with a `concurrency` group per pull request that never cancels a running job.
- `<name>/pr-<n>` pins stay in the pin store after their pull requests close, because the pin store has no delete.
- Forked pull requests and runs Dependabot starts get no Actions secrets and a read-only token, so the example skips them.
- `setup-go` sets the job's Go version to this repository's for the rest of the job.

## Alternatives

- **A reusable workflow (`workflow_call`).** It could own the triggers and permissions, but secrets reach it only by name or with `secrets: inherit`, and it can't map an unknown set of secrets into environment variables, so it would have to name each provider's credentials; the caller would also lose its own checkout and setup steps.
- **A JavaScript action with `@actions/github`.** It would carry the comment logic in a typed language, but needs a bundled `node_modules` in the repository and a second toolchain beside Go for a few REST calls `gh` already makes.
- **`peter-evans/find-comment` and `create-or-update-comment`.** They find and write the comment, but the marker's id still needs parsing, and logic split across action steps can only be tested on GitHub.
- **`go install github.com/theia-vision-inc/sbx/cmd/sbx@<ref>` from an input.** It works without the action's checkout, but adds a second version to pin that can drift from the action's own.
- **A release binary downloaded per run.** Faster than a build, but it adds a version to pin and fetch beside the action's own commit, which already fixes everything the action runs; the action builds from its own checkout though releases exist ([ADR 0014](0014-releases.md)).
- **Removing the previous sandbox before launching the next.** It frees provider quota sooner, but the pull request has no working URL while the new sandbox starts, and a failed launch would leave none.

## History

### 2026-12-10 — The release-binary alternative no longer rests on there being no releases (THE-1684)

**Was.** The "release binary downloaded per run" alternative was rejected because the repository published no releases.

**Why then.** No workflow built release artifacts, so there was nothing to download.

**Why changed.** A `v*` tag now publishes a release ([ADR 0014](0014-releases.md)), so that reason no longer held; the action still builds `sbx` and the guest agents from its own commit, so the alternative is rejected because the action's commit already pins the CLI and the agents together, and a release would be a second pin.
