# 0014 — A version tag pushed by hand on `main` has GoReleaser publish a GitHub release when Go's build info reports that version

## Context

People and agents need a named sbx version to install and to pin: Theia's core pins the preview action by ref, and Amphion installs the CLI at the ref core pins. Before releases, the only version was a commit SHA, and the only way to get a binary was to build it from a checkout. A release has to carry the CLI, the guest agent and the acceptance run, for the platforms they run on, and the binary has to report the version it was released as so that a pin and the binary in use can be compared.

## Decision

A maintainer chooses the version and pushes its `vX.Y.Z` tag by hand on a commit on `main` that carries no other version tag; nothing tags on merge, so a release is a deliberate act. [`.github/workflows/release.yml`](../../.github/workflows/release.yml) runs GoReleaser on the tag, configured by [`.goreleaser.yaml`](../../.goreleaser.yaml), and publishes a GitHub release named for the tag only when the version Go embeds in the built `sbx` equals the pushed tag. Core pins its preview action by tag and [downloads a release archive for the sandbox host](https://github.com/theia-vision-inc/core/blob/main/infra/sandbox/runtime.py). Amphion installs the pinned version with `go install`.

- **Only a `v0` or `v1` tag on `main` releases.** The workflow runs on tags matching `v[01].[0-9]+.[0-9]+`, because the module path has no `/vN` suffix, so Go stamps no `v2` or later version and `go install` refuses one. Before GoReleaser runs, the job fails unless the tagged commit is an ancestor of `main`, so a tag on a branch that never merged publishes nothing. The workflow runs from the tagged commit's own copy, so this check catches a mistaken tag, not a hostile one; limiting who may create a version tag is a tag ruleset (THE-1684).
- **GoReleaser builds and publishes.** Three builds, `sbx`, `sbx-agent` and `sbx-acceptance`, each from its `cmd/` directory with `CGO_ENABLED=0` and `-trimpath` and no `ldflags`: `sbx` and `sbx-acceptance` for darwin and linux on amd64 and arm64, `sbx-agent` for linux on amd64 and arm64, which are the guest architectures. Each build has its own `tar.gz` archive per platform, a single `checksums.txt` covers them all, and the release notes are generated from the commits since the previous tag.
- **The version comes from Go's build info.** `sbx version` prints the main module version, which Go stamps from version control when it builds from a checkout, so a build from a clean checkout exactly at `vX.Y.Z` prints `vX.Y.Z` (when the commit carries several version tags, the highest one valid for the module path, a prerelease included), whether the tag is annotated or lightweight, `go install github.com/theia-vision-inc/sbx/cmd/sbx@vX.Y.Z` prints the same, and a build from any other commit prints a pseudo-version, with `+dirty` when the tree is modified. GoReleaser therefore needs no version flag, and a release binary and an installed one agree. `/dist/` is git-ignored, so GoReleaser's output never makes the tree `+dirty`.
- **The job proves the stamp before the release is public.** GoReleaser publishes the release as a draft. The job then runs the linux amd64 `sbx version` from `dist/` and fails unless the version equals the tag, and only a passing check runs `gh release edit --draft=false`. A binary that reports another version therefore leaves an unpublished draft, which is deleted, and the next patch version is tagged; a pushed tag is never moved, because Go's module proxy and checksum database keep the first content they saw for a version, so a moved tag would install a different commit than the release archives hold. That is why a release tag goes on a commit with no other version tag: Go embeds the higher one, even a prerelease such as `v0.8.2-rc.1` beside `v0.8.1`, so the `v0.8.1` job fails the check and leaves its draft unpublished. The job passes the pushed tag to GoReleaser as `GORELEASER_CURRENT_TAG`, because GoReleaser otherwise releases the highest version tag at the commit, so a re-run of the job replaces the draft for its own tag rather than another tag's or adding a second.
- **Actions are pinned by commit SHA.** The job holds `contents: write`, so `actions/checkout`, `actions/setup-go` and `goreleaser/goreleaser-action` are pinned by SHA with the version in a comment, and the GoReleaser version is pinned in the workflow. The checkout fetches full history because the changelog is built from the tags and the `main` check needs `main`. The workflow uses no action from a private repository, so a fork builds releases the same way.
- **Packages considered.** GoReleaser covers cross-compilation, archives, checksums, the changelog and the GitHub release in one tool and is the established choice for Go releases; `goreleaser-action` installs it in the job. A hand-written `go build` matrix with `gh release create` needs the archive, checksum and notes steps written and maintained here.

## Consequences

- The release workflow cannot run before the tag exists, so a change to it is first exercised by the next tag.
- The preview action ([ADR 0011](0011-ci-recipe.md)) still builds `sbx` and the guest agents from its own commit; a release is for people and tools that install the CLI.

## Alternatives

- **A `go build` matrix with `gh release create`.** Fewer tools, but the cross-compiled archives, checksums and notes are scripts to write and keep correct, which GoReleaser already is.
- **`ldflags -X` to set the version.** It works without version control stamping, but it is a second place that names the version, and a `go install` binary would still print `(devel)` unless the flag were also set there; Go's build info gives the same version to every path with nothing to keep in step.
- **Tagging automatically on merge** (release-please, semantic-release, or a tag per merge to `main`). It removes the manual step, but the maintainers chose to pick when a release happens and what number it gets, and these tools need a commit convention enforced on every pull request.
- **A release binary per run instead of building in the preview action.** Rejected in [ADR 0011](0011-ci-recipe.md): it adds a version to pin beside the action's commit.

## History

### 2026-12-10 — only `v0` and `v1` tags on `main` release, each for its own tag (THE-1684)

**Was.** The workflow ran on any `v*` tag on any commit, and GoReleaser released the highest version tag at the tagged commit rather than the pushed one.

**Why then.** The first release design expected one `vX.Y.Z` tag per release, pushed on `main`, so neither the commit nor the tag GoReleaser chose needed checking.

**Why changed.** Go stamps no `v2` or later version on a module path without a `/vN` suffix, so a `v2` tag could only leave a failed draft; a tag on a branch that never merged would publish code `main` never had; and with two version tags on one commit, a run for either replaced the same draft. Passing the pushed tag fixes the draft, and since Go still embeds the highest version tag at the commit, a prerelease included, a release tag goes on a commit with no other version tag.
