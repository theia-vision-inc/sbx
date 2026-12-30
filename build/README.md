# build

The content-addressed image builder. `Builder.Build(ctx, file, spec, archs)` takes the spec as loaded from `file`, whose directory is the project and the build context (a symlinked directory is resolved first). It hashes the build inputs into an `ImageKey` and, for each requested architecture, checks the registry for the sandbox image `<Repo>:<key>-<arch>`, returning the key and the architectures it built, empty when every one was a cache hit. On a miss it builds and pushes the user's image to `<Repo>:<base key>-<arch>-base`, unless that tag is already there, then composes the sandbox image from it: the user's image plus, when the spec has `image.pull`, a layer holding each pulled ref for that architecture as an OCI layout archive under `/sbx/images` that `docker load` restores under the exact pinned ref, then one layer holding the guest agent at `/usr/local/bin/sbx-agent` and the spec file at `/sbx/sbx.toml`, with the entrypoint `["/usr/local/bin/sbx-agent", "/sbx/sbx.toml"]`, no command and the root user. What the keys cover, where the layer cache lives and why are in [ADR 0002](../docs/decisions/0002-image-builder.md).

`Builder.Built` checks a published image for `sbx new`. A 404 means the tag is missing. A 401 or 403 returns a `RegistryError` that wraps the registry client error directly. The message takes the registry name from `Ref` and advises the user to log in and check pull permissions for reads or push permissions for writes. Only the cache checks before a push treat those denials as misses, because the first push can create the repository.

`Builder.Agent` maps each architecture to the path of its `sbx-agent` binary, a static linux build of [`cmd/sbx-agent`](../cmd/sbx-agent/README.md). A build for an architecture with no binary is refused before anything is built. Build the binaries from a checkout of sbx:

```sh
for arch in arm64 amd64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o dist/sbx-agent-linux-$arch ./cmd/sbx-agent
done
```

| File | What it does |
| :--- | :--- |
| `build.go` | `Builder`, `Build` (the key and the architectures it built), `Built` (whether the repository holds a key's sandbox image for one architecture, which `sbx new` checks before publishing), the registry check through go-containerregistry before and after each build, and the `docker buildx build` or `devcontainer build` command line with its layer cache. |
| `compose.go` | `AgentPath`, `SpecPath` and `ImagesPath`, where the image holds the agent, the spec and the pulled images, and the sandbox image: the user's image for the architecture, resolved from an index when the front end pushed one, plus the pulled-images layer (one OCI layout archive per `image.pull` ref, its root named by the ref and only the architecture's image stored) and the guest layer with the agent and the spec, every entry of both written by one helper as root-owned with a fixed time so the layers are reproducible, its media type matching the manifest's, the guest entrypoint run as root, pushed with go-containerregistry. |
| `key.go` | The keys: the base key, a sha256 over the image section, the recipe file's content, the sorted pinned images, and every build-context file left after `.dockerignore`; the image key, a sha256 over the base key, the spec file's content and every configured agent binary's content; `IgnoreFileError` names an ignore file that can't be read or holds an invalid pattern. |
| `exec.go` | `Exec`, the adapter that runs a vendor CLI, and `CLIError`, which names the command and keeps the cause. |
| `build_test.go` | Key stability and sensitivity, cache hits against an in-process registry with the architectures each build reports, the exact command lines through a fake CLI, the composed image's layers, files, modes, media types, entrypoint and user, the pulled images stored for the built architecture only and absent without `image.pull`, recomposition without a rebuild, the refusal of an architecture with no agent, and the errors of each seam: the registry, the CLI and the ignore file. |
