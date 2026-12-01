# build

The content-addressed image builder. `Builder.Build(ctx, dir, spec, archs)` hashes the spec's build inputs into an `ImageKey`, then, for each requested architecture, checks the registry for `<Repo>:<key>-<arch>` and builds and pushes only the ones it lacks. `dir` is the project directory, the one holding `sbx.toml`, and is the build context. What the key covers, where the layer cache lives and why are in [ADR 0002](../docs/decisions/0002-image-builder.md).

| File | What it does |
| :--- | :--- |
| `build.go` | `Builder`, `Build`, the registry check through go-containerregistry, and the `docker buildx build` or `devcontainer build` command line with its layer cache. |
| `key.go` | The image key: a sha256 over the image section, the recipe file's content, the sorted pinned images, and every build-context file left after `.dockerignore`. |
| `exec.go` | `Exec`, the adapter that runs a vendor CLI, and `CLIError`, which names the command and keeps the cause. |
| `build_test.go` | Key stability and sensitivity, cache hits against an in-process registry, the exact command lines through a fake CLI, and both seams' errors. |
