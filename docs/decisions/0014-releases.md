# 0014 — A version tag pushed by hand has GoReleaser publish a GitHub release, and the version comes from Go's build info

## Context

People and agents need a named sbx version to install and to pin: Theia's core pins the preview action by ref, and Amphion installs the CLI at the ref core pins. Before releases, the only version was a commit SHA, and the only way to get a binary was to build it from a checkout. A release has to carry the CLI, the guest agent and the acceptance run, for the platforms they run on, and the binary has to report the version it was released as so that a pin and the binary in use can be compared.

## Decision

A maintainer pushes a `vX.Y.Z` tag by hand, and [`.github/workflows/release.yml`](../../.github/workflows/release.yml) runs GoReleaser on it, configured by [`.goreleaser.yaml`](../../.goreleaser.yaml), to publish a GitHub release named for the tag. Core pins the preview action at that tag and Amphion installs the pinned ref with `go install`; neither uses the release archives.

- **Tags are pushed by hand.** Nothing tags on merge, so a release is a deliberate act and the version number is chosen by a person.
- **GoReleaser builds and publishes.** Three builds, `sbx`, `sbx-agent` and `sbx-acceptance`, each from its `cmd/` directory with `CGO_ENABLED=0` and `-trimpath` and no `ldflags`: `sbx` and `sbx-acceptance` for darwin and linux on amd64 and arm64, `sbx-agent` for linux on amd64 and arm64, which are the guest architectures. Each build has its own `tar.gz` archive per platform, a single `checksums.txt` covers them all, and the release notes are generated from the commits since the previous tag.
- **The version comes from Go's build info.** `sbx version` prints the main module version, which Go stamps from version control when it builds from a checkout, so a build from a clean checkout exactly at `vX.Y.Z` prints `vX.Y.Z`, whether the tag is annotated or lightweight, and `go install github.com/theia-vision-inc/sbx/cmd/sbx@vX.Y.Z` prints the same. GoReleaser therefore needs no version flag, and a release binary and an installed one agree. `/dist/` is git-ignored, so GoReleaser's output never makes the tree `+dirty`.
- **The job proves the stamp before the release is public.** GoReleaser publishes the release as a draft. The job then runs the linux amd64 `sbx version` from `dist/` and fails unless the version equals the tag, and only a passing check runs `gh release edit --draft=false`. A binary that reports another version therefore leaves an unpublished draft, which is deleted, and the next patch version is tagged; a pushed tag is never moved, because Go's module proxy and checksum database keep the first content they saw for a version, so a moved tag would install a different commit than the release archives hold. A re-run of the job replaces the draft for its tag rather than adding a second.
- **Actions are pinned by commit SHA.** The job holds `contents: write`, so `actions/checkout`, `actions/setup-go` and `goreleaser/goreleaser-action` are pinned by SHA with the version in a comment, and the GoReleaser version is pinned in the workflow. The checkout fetches full history because the changelog is built from the tags. The workflow uses no action from a private repository, so a fork builds releases the same way.
- **Packages considered.** GoReleaser covers cross-compilation, archives, checksums, the changelog and the GitHub release in one tool and is the established choice for Go releases; `goreleaser-action` installs it in the job. A hand-written `go build` matrix with `gh release create` needs the archive, checksum and notes steps written and maintained here.

## Consequences

- A release exists only after a human pushes the tag, and publishing one needs the maintainer's go-ahead.
- `sbx version` on a build from an untagged checkout prints a pseudo-version, with `+dirty` when the tree is modified, so only a release or a `go install` at a tag reports a clean version.
- The release workflow cannot run before the tag exists, so a change to it is first exercised by the next tag.
- The preview action ([ADR 0011](0011-ci-recipe.md)) still builds `sbx` and the guest agents from its own commit; a release is for people and tools that install the CLI.

## Alternatives

- **A `go build` matrix with `gh release create`.** Fewer tools, but the cross-compiled archives, checksums and notes are scripts to write and keep correct, which GoReleaser already is.
- **`ldflags -X` to set the version.** It works without version control stamping, but it is a second place that names the version, and a `go install` binary would still print `(devel)` unless the flag were also set there; Go's build info gives the same version to every path with nothing to keep in step.
- **Tagging automatically on merge** (release-please, semantic-release, or a tag per merge to `main`). It removes the manual step, but the maintainers chose to pick when a release happens and what number it gets, and these tools need a commit convention enforced on every pull request.
- **A release binary per run instead of building in the preview action.** Rejected in [ADR 0011](0011-ci-recipe.md): it adds a version to pin beside the action's commit.
