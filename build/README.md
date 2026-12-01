# build

The content-addressed image builder. `Builder.Build(ctx, file, spec, archs)` takes the spec as loaded from `file`, whose directory is the project and the build context (a symlinked directory is resolved first). It hashes the build inputs into an `ImageKey` and, for each requested architecture, checks the registry for the sandbox image `<Repo>:<key>-<arch>`. On a miss it builds and pushes the user's image to `<Repo>:<base key>-<arch>-base`, unless that tag is already there, then composes the sandbox image from it: the user's image plus one layer holding the guest agent at `/usr/local/bin/sbx-agent` and the spec file at `/sbx/sbx.toml`, with the entrypoint `["/usr/local/bin/sbx-agent", "/sbx/sbx.toml"]` and no command. What the keys cover, where the layer cache lives and why are in [ADR 0002](../docs/decisions/0002-image-builder.md).

`Builder.Agent` maps each architecture to the path of its `sbx-agent` binary, a static linux build of [`cmd/sbx-agent`](../cmd/sbx-agent/README.md). A build for an architecture with no binary is refused before anything is built. Build the binaries from a checkout of sbx:

```sh
for arch in arm64 amd64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o dist/sbx-agent-linux-$arch ./cmd/sbx-agent
done
```

`-trimpath` and `CGO_ENABLED=0` make the binary independent of the machine that built it and of the image's C library, so every machine building the same sbx commit with the same Go version gets the same bytes, and the same image key.

| File | What it does |
| :--- | :--- |
| `build.go` | `Builder`, `Build`, `Built` (whether the repository holds a key's sandbox image for one architecture, which `sbx new` checks before publishing), the registry check through go-containerregistry before and after each build, and the `docker buildx build` or `devcontainer build` command line with its layer cache. |
| `compose.go` | The sandbox image: the user's image for the architecture, resolved from an index when the front end pushed one, plus the reproducible guest layer with the agent and the spec, its media type matching the manifest's, the guest entrypoint, pushed with go-containerregistry. |
| `key.go` | The keys: the base key, a sha256 over the image section, the recipe file's content, the sorted pinned images, and every build-context file left after `.dockerignore`; the image key, a sha256 over the base key, the spec file's content and every configured agent binary's content; `IgnoreFileError` names an ignore file that can't be read or holds an invalid pattern. |
| `exec.go` | `Exec`, the adapter that runs a vendor CLI, and `CLIError`, which names the command and keeps the cause. |
| `build_test.go` | Key stability and sensitivity, cache hits against an in-process registry, the exact command lines through a fake CLI, the composed image's layers, files, modes, media types and entrypoint, recomposition without a rebuild, the refusal of an architecture with no agent, and the errors of each seam: the registry, the CLI and the ignore file. |
