# 0002 — Images are keyed by their inputs and built per architecture with buildx

## Context

A sandbox image has to build fast and be shared across laptops and CI. The same build inputs must never be built twice, a change to app code must not rebuild the base, and a build makes only the architectures its providers run. The inputs are the spec's image section, the Dockerfile or devcontainer.json, the files in the build context, and the pinned images the sandbox pre-pulls or runs.

## Decision

[`build`](../../build/README.md) computes an image key from the inputs, checks a registry for the image under that key, and builds only what is missing.

- **The key is a sha256 of the canonical inputs.** It covers the image section's paths, the Dockerfile or devcontainer.json content, the sorted pinned refs (`image.pull` and service images), and every regular file and symlink in the build context by path, file type, permission bits and content. Map and list order never reaches it.
- **The build context is the project directory**, the directory of `sbx.toml`, passed to `Build` as a parameter and resolved through symlinks before it is walked, as the build itself follows them; the spec stays a description of the file. Files outside it, and files `.dockerignore` excludes, don't change the key. The ignore file is matched with `moby/patternmatcher`, and `<Dockerfile>.dockerignore` wins over the root one, so the key ignores exactly what the build ignores. An ignore file that can't be read or holds an invalid pattern is an `IgnoreFileError` naming the file.
- **The key is the same on every architecture; the artifact is per architecture.** The image lives at `<repo>:<key>-<arch>`. `Build` takes the architectures explicitly and never builds one it wasn't asked for, so a provider on a new architecture builds it once and later switches hit.
- **A cache hit is one registry HEAD.** If `<repo>:<key>-<arch>` exists, that architecture is skipped entirely. A 404 is a miss, and so are a 401 and a 403, because registries such as Docker Hub answer a repository that the first push has yet to create with one of those; any other registry failure is a `RegistryError`. Registry access goes through `go-containerregistry` with the Docker credential keychain, the same credentials the build pushes with.
- **A miss shells out to the established front end.** A Dockerfile spec runs `docker buildx build --platform linux/<arch> --push`; a devcontainer spec runs `devcontainer build --platform linux/<arch> --push`. Both read and write BuildKit's layer cache, in the registry at `<repo>:cache-<name>-<arch>` by default or in S3 under `<name>-<arch>` when configured, so projects sharing a repository or bucket keep separate caches, with `mode=max`, so a code-only change reruns only the steps after the changed `COPY`.
- **The CLI is a seam.** `Build` runs commands through a `CLI` function; `Exec` is the real one, and it turns any failure into a `CLIError` that names the command and keeps the cause. After a command exits 0, `Build` HEADs the tag again and returns a `CLIError` if it is still missing, because a front end can succeed without pushing: `devcontainer build --push` on an image-only devcontainer.json with no features neither builds nor pushes. The build's own output streams to stderr, leaving stdout for the caller's JSON.

## Consequences

- A credentials problem on the HEAD reads as a miss, so it surfaces as the push's `CLIError` after the build rather than before it; BuildKit's layer cache keeps the retry cheap.
- A devcontainer spec needs features or a Dockerfile in its devcontainer.json; an image-only one fails every build, since there is nothing to build.
- The buildx builder must be able to export cache: the `docker-container` driver, or the `docker` driver with the containerd image store. The S3 cache needs a non-`docker` driver with AWS credentials in its environment.
- The key over-approximates what the image depends on. A context file no `COPY` reads, an unignored `.git`, or a permission difference from another machine's umask is a miss; BuildKit's layer cache keeps such a miss cheap, because only steps whose inputs changed rerun.
- References inside the Dockerfile or devcontainer.json count only as text. A floating `FROM` tag or devcontainer feature can change the image without changing the key, so specs pin those by digest too.
- Building an architecture other than the host's needs BuildKit to reach a native node or emulation (QEMU binfmt), which the buildx builder provides.

## Alternatives

- **The BuildKit Go client (`moby/buildkit/client`).** It drives BuildKit without a CLI, but needs a reachable `buildkitd`, brings a large dependency tree, and reimplements what buildx already does: builder selection, drivers, registry auth and cross-platform nodes. It also can't build a devcontainer.
- **kaniko.** It builds without a daemon, but upstream is archived, it builds only the architecture it runs on, and it has no devcontainer support.
- **BuildKit's layer cache alone, with no key.** Every run would still upload the context and resolve each step, and there would be no name to pin; a key turns an unchanged spec into one HEAD request.
- **A git tree hash as the key.** It misses untracked files the build sends and includes files `.dockerignore` drops, so it disagrees with what the build reads.
- **oras-go for registry access.** It targets generic OCI artifacts; `go-containerregistry` has a direct manifest HEAD, reads the Docker credential keychain, and ships an in-process registry (`pkg/registry`) the tests run against.
- **A hand-written `.dockerignore` matcher.** Docker's semantics (parent-directory matches, `!` exceptions, cleaned paths) are subtle; `moby/patternmatcher` and its `ignorefile` reader are what the Docker CLI and BuildKit use.
