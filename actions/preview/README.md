# preview

The GitHub Actions recipe: a composite action a project's workflow uses to publish its sandbox image on every push to the default branch, and to give each pull request its own sandbox with one comment holding its URLs, replaced on every push to the pull request and removed when it closes. It calls only the `sbx` CLI, so the same workflow works on every provider. Why it works this way is in [ADR 0011](../../docs/decisions/0011-ci-recipe.md).

| File | What it does |
| :--- | :--- |
| `action.yml` | The composite action: sets up Go from this repository's `go.mod`, builds `sbx` from the action's own commit onto `PATH`, and runs `preview.sh` with the inputs as environment variables. |
| `preview.sh` | Writes the config file and picks the work by event: `sbx publish` on any event but `pull_request`; on a pull request, publish and launch under its own pin and create or update its comment, or remove its sandbox on close. |
| `preview_test.go` | Runs `preview.sh` for each event against a fake `sbx` and a fake `gh` (the test binary itself, holding the comments in a file): a pull request opened, pushed to, reopened and closed; a failed publish, launch or removal; push; other actions; a missing config; and a marker in a person's comment or with a malformed id. |

## What each event does

| Event | What runs | The comment |
| :--- | :--- | :--- |
| `push` (or any event other than `pull_request`) | `sbx publish`, moving the project's pin (the spec's `name`). | none |
| `pull_request` `opened`, `synchronize`, `reopened` | `sbx publish --pin pr-<n>`, `sbx new --pin pr-<n>`, then `sbx rm` of the pull request's previous sandbox. | Created, or updated in place, with a table of the port URLs, the head commit, the sandbox id and its expiry. |
| `pull_request` `closed` | `sbx rm` of the sandbox the comment names. | Updated to say the sandbox was removed. |
| any other `pull_request` action | nothing | unchanged |

The comment starts with a hidden marker, `<!-- sbx-preview id=<sandbox id> -->`, and a run finds it again among the pull request's comments by that marker, counting only comments written by a bot, so a person's comment can't name a sandbox for the action to remove. A failed `sbx publish` or `sbx new` fails the job and rewrites the comment to say which command failed, linking the run; the previous sandbox stays running and stays in the marker, so the next push or the close removes it. A failed `sbx rm` of the previous sandbox fails the job after the comment shows the new sandbox and how to remove the old one by hand. The `pr-<n>` pins stay in the pin store after the pull request closes, because the pin store has no delete.

## Inputs

| Input | Required | What it is |
| :--- | :--- | :--- |
| `config` | yes | The sbx config file's contents ([cmd/sbx/README.md](../../cmd/sbx/README.md#setup)), written to `$RUNNER_TEMP` and named by `SBX_CONFIG`. |
| `spec` | no | The project spec's path, passed as `--spec`; default `./sbx.toml`. |
| `provider` | no | The provider, passed as `--provider`; default the config file's `provider`. |
| `github-token` | no | The token `gh` writes the comment with; default the job's `GITHUB_TOKEN`. A personal access token's comments are not a bot's, so they are never found again; use the job's token or a GitHub App's. |

## Secrets and permissions

The action reads everything else from the job's environment, which the workflow maps from secrets: the provider's credentials, under the names the provider's README gives, and each of the spec's `secrets`, which `sbx new` reads from the variable of the same name. The job also needs to push to the config's `build.repo` through Docker's credential config, and a BuildKit builder that can export its layer cache (the `docker-container` driver that `docker/setup-buildx-action` creates), with QEMU when the runner's architecture differs from the provider's.

The job needs `contents: read` to check out the project and `pull-requests: write` to write the comment, and nothing else from GitHub. Pull requests from forks get no secrets and a read-only token, so the example's job skips them; never run the action on `pull_request_target`, which would hand a fork's code the secrets.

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
    if: ${{ !github.event.pull_request.head.repo.fork }}
    runs-on: ubuntu-latest
    environment: sandbox
    steps:
      - uses: actions/checkout@v4
      - uses: docker/setup-qemu-action@v3
      - uses: docker/setup-buildx-action@v3
      - uses: docker/login-action@v3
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

Pin the action to a commit: `sbx` is built from that same commit, so the action and the CLI never drift apart. The `concurrency` group runs one job per pull request at a time without cancelling a running one, so two quick pushes never launch two sandboxes against one comment and a cancelled run never leaves a sandbox the comment doesn't name. `SBX_CONFIG` is a repository or environment variable holding the config file; `<PROVIDER_VARIABLE>` stands for each credential variable the provider's README names, and `API_KEY` for each of the spec's `secrets`.
