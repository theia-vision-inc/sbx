# build

The content-addressed image builder. `Builder.Build(ctx, dir, spec, archs)` hashes the spec's build inputs into an `ImageKey`, then, for each requested architecture, checks the registry for `<Repo>:<key>-<arch>` and builds and pushes only the ones it lacks, then checks the push landed. `dir` is the project directory, the one holding `sbx.toml`, and is the build context; a symlinked `dir` is resolved first. What the key covers, where the layer cache lives and why are in [ADR 0002](../docs/decisions/0002-image-builder.md).

| File | What it does |
| :--- | :--- |
| `build.go` | `Builder`, `Build`, `Built` (whether the repository holds a key's image for one architecture, which `sbx new` checks before publishing), the registry check through go-containerregistry before and after each build, and the `docker buildx build` or `devcontainer build` command line with its layer cache. |
| `key.go` | The image key: a sha256 over the image section, the recipe file's content, the sorted pinned images, and every build-context file left after `.dockerignore`; `IgnoreFileError` names an ignore file that can't be read or holds an invalid pattern. |
| `exec.go` | `Exec`, the adapter that runs a vendor CLI, and `CLIError`, which names the command and keeps the cause. |
| `build_test.go` | Key stability and sensitivity, cache hits against an in-process registry, the exact command lines through a fake CLI, and the errors of each seam: the registry, the CLI and the ignore file. |
