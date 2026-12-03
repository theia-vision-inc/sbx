# preview

The GitHub Actions recipe: a composite action a project's workflow uses to publish its sandbox image on every push to the default branch, and to give each pull request its own sandbox with one comment holding its URLs, replaced on every push to the pull request and removed when it closes. It calls only the `sbx` CLI, so the same workflow works on every provider. Why it works this way is in [ADR 0011](../../docs/decisions/0011-ci-recipe.md).

| File | What it does |
| :--- | :--- |
| `action.yml` | The composite action: sets up Go from this repository's `go.mod` with `actions/setup-go` pinned by commit and its cache off, builds `sbx` onto `PATH` and the linux `sbx-agent` for arm64 and amd64 into `$RUNNER_TEMP/sbx-agent` from the action's own commit, and runs `preview.sh` with the inputs as environment variables. |
| `preview.sh` | Writes the config file with those agents as `build.agent` and picks the work by event: `sbx publish` on any event but `pull_request`; on a pull request, reads the spec's `name`, publishes and launches under the pin `<name>/pr-<n>` and creates or updates the spec's comment, or removes its sandbox on close. |
| `preview_test.go` | Runs `preview.sh` against a fake `sbx` and a fake `gh` (the test binary itself, holding the comments in a file): a pull request opened, pushed to and closed; push; a failed publish, launch, removal of the previous sandbox and removal on close; two specs on one pull request; and a marker in a person's comment. |

## What each event does

| Event | What runs | The comment |
| :--- | :--- | :--- |
| `push` (or any event other than `pull_request`) | `sbx publish`, moving the project's pin (the spec's `name`). | none |
| `pull_request` `closed` | `sbx rm` of the sandbox the comment names. | Updated to say the sandbox was removed. |
| any other `pull_request` action (the example's `opened`, `synchronize`, `reopened`) | `sbx publish --pin <name>/pr-<n>`, `sbx new --pin <name>/pr-<n>`, then `sbx rm` of the pull request's previous sandbox. | Created, or updated in place, with a table of the port URLs, the sandbox id and when it expires. |

`<name>` is the spec's `name`, read with Python's `tomllib`, so pull request pins are as distinct as the projects' own pins: two repositories sharing a pin store, or two specs in one repository, each with its own job, never share a pin or a comment. The comment starts with a hidden marker, `<!-- sbx-preview <name> id=<sandbox id> -->`, and a run finds it again among the pull request's comments by that marker, counting only comments written by a bot, so a person's comment can't name a sandbox for the action to remove. A failed `sbx publish` or `sbx new` fails the job and rewrites the comment to say which command failed, linking the run; the previous sandbox stays running and stays in the marker, so the next push or the close removes it. The comment names the new sandbox before the previous one is removed, so a failed `sbx rm` of it fails the job without losing track of the new one. The `<name>/pr-<n>` pins stay in the pin store after the pull request closes, because the pin store has no delete. A sandbox stops at its provider's lifetime limit, whose time the comment states where `sbx new` reports `expires`, and the pull request has no working URL from then until its next push launches another.

## Inputs

| Input | Required | What it is |
| :--- | :--- | :--- |
| `config` | yes | The sbx config file's contents ([cmd/sbx/README.md](../../cmd/sbx/README.md#setup)) without `build.agent`, written to `$RUNNER_TEMP` with a `[build.agent]` table naming the agents the action built, and named by `SBX_CONFIG`. A config that sets `build.agent` itself is refused as a duplicate key. |
| `spec` | no | The project spec's path, passed as `--spec`; default `./sbx.toml`. |
| `provider` | no | The provider, passed as `--provider`; default the config file's `provider`. |
| `github-token` | no | The token `gh` writes the comment with; default the job's `GITHUB_TOKEN`. A personal access token's comments are not a bot's, so they are never found again; use the job's token or a GitHub App's. |

## Secrets and permissions

The action reads everything else from the job's environment, which the workflow maps from secrets: the provider's credentials, under the names the provider's README gives, and each of the spec's `secrets`, which `sbx new` reads from the variable of the same name. The job also needs to push to the config's `build.repo` through Docker's credential config, a BuildKit builder that can export its layer cache (the `docker-container` driver that `docker/setup-buildx-action` creates), and QEMU (`docker/setup-qemu-action`), so it builds every architecture the provider runs whatever the runner's own. The runner needs `jq`, `gh` and Python 3.11 or later, which GitHub's `ubuntu-latest` ships.

The job needs `contents: read` to check out the project and `pull-requests: write` to write the comment, and nothing else from GitHub. Pull requests from forks, and runs Dependabot starts, get no Actions secrets and a read-only token, so the example's job skips both; never run the action on `pull_request_target`, which would hand a fork's code the secrets.

Anyone who can push a branch to the repository runs the workflow from that branch, with whatever credentials a pull request run gets: they can print them, remove other pull requests' sandboxes, or run `sbx publish` without `--pin` to move the default pin that every `sbx new` reads, without the review that guards the default branch. So the example gives the two paths different credentials under the same secret names, through two GitHub environments: `sandbox-publish`, whose deployment branches allow only the default branch, holds credentials that can write the default pin, and `sandbox-preview` holds credentials whose pin-store writes stop at `<name>/pr-*` (with an `ssm:` store, an IAM policy on that parameter path). Both paths still push to `build.repo` and its layer cache, so a project that doesn't trust everyone who can push a branch also gives `sandbox-preview` its own `SBX_CONFIG` with its own `build.repo`.

## Example

```yaml
name: sandbox

on:
  push:
    branches: [main]
  pull_request:
    types: [opened, synchronize, reopened, closed]

concurrency:
  group: sandbox-${{ github.event.pull_request.number || github.ref }}
  cancel-in-progress: false

permissions:
  contents: read
  pull-requests: write

jobs:
  sandbox:
    if: ${{ !github.event.pull_request.head.repo.fork && github.actor != 'dependabot[bot]' }}
    runs-on: ubuntu-latest
    environment: ${{ github.event_name == 'push' && 'sandbox-publish' || 'sandbox-preview' }}
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
      - uses: docker/setup-qemu-action@99012661954931238ded8c8b007157a8430204e1 # v4.4.0
      - uses: docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069 # v4.4.1
      - uses: docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550 # v4.8.0
        with:
          registry: ${{ vars.SBX_REGISTRY }}
          username: ${{ secrets.SBX_REGISTRY_USERNAME }}
          password: ${{ secrets.SBX_REGISTRY_PASSWORD }}
      - uses: theia-vision-inc/sbx/actions/preview@<commit sha>
        with:
          config: ${{ vars.SBX_CONFIG }}
        env:
          <PROVIDER_VARIABLE>: ${{ secrets.<PROVIDER_VARIABLE> }}
          API_KEY: ${{ secrets.API_KEY }}
```

Pin the action to a commit: `sbx` and its guest agents are built from that same commit, so the action, the CLI and the agents never drift apart, and the one step the action runs from elsewhere, `actions/setup-go`, is itself pinned by commit, so a moved tag never runs with the job's credentials. Pin every other action the job runs by commit too, as the example does. The `concurrency` group runs one job per pull request at a time without cancelling a running one, so two quick pushes never launch two sandboxes against one comment and a cancelled run never leaves a sandbox the comment doesn't name. `SBX_CONFIG` is a repository or environment variable holding the config file; `<PROVIDER_VARIABLE>` stands for each credential variable the provider's README names, and `API_KEY` for each of the spec's `secrets`.
