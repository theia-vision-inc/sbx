# build

The content-addressed image builder. `Builder.Build(ctx, dir, spec, archs)` hashes the spec's build inputs into an `ImageKey`, then, for each requested architecture, checks the registry for `<Repo>:<key>-<arch>` and builds and pushes only the ones it lacks. `dir` is the project directory, the one holding `sbx.toml`, and is the build context. Why it works this way is in [ADR 0002](../docs/decisions/0002-image-builder.md).

| File | What it does |
| :--- | :--- |
| `build.go` | `Builder`, `Build`, the registry check through go-containerregistry, and the `docker buildx build` or `devcontainer build` command line with its layer cache. |
| `key.go` | The image key: a sha256 over the key format version, the image section, the Dockerfile or devcontainer.json content, the sorted pinned images, and every build-context file left after `.dockerignore`. |
| `exec.go` | `Exec`, the adapter that runs a vendor CLI, and `CLIError`, which keeps its exit code, the last 4 KiB of its stderr and the cause. |
| `build_test.go` | Key stability and sensitivity, cache hits against an in-process registry, the exact command lines through a fake CLI, and both seams' errors. |

## What the key covers

| Input | In the key |
| :--- | :--- |
| `image.dockerfile` or `image.devcontainer` | The path and the file's content. |
| `image.pull` and every service `image` | Each pinned reference, sorted, so their order doesn't matter. |
| Build-context files | Every regular file and symlink under the project directory, by slash path, file type and permission bits, and content (a symlink by its target). |
| `.dockerignore` | Files it ignores are left out. `<Dockerfile>.dockerignore` wins over the root `.dockerignore`, as in BuildKit; `!` exceptions are honoured. |

Nothing else changes the key: not the architecture, the project's location on disk, files outside the project, or the spec's services, hooks, ports, secrets and policy.

## Layer cache

A miss builds with BuildKit's layer cache, so only the steps after a changed input rerun. By default the cache lives in the same repository at `<Repo>:cache-<arch>`; with `S3` set it lives in that bucket under the name `<spec name>-<arch>`. Both are written with `mode=max`, so intermediate stages are cached too.
