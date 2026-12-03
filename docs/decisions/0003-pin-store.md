# 0003 — A pin is a named image key in a directory, SSM or an OCI tag

## Context

Built images publish themselves: CI builds a sandbox image and moves a pin, and `sbx new` reads the pin to launch the latest published image. A pin names an image key, not an image, because the key is the same on every architecture and each provider finds its own architecture's image under it ([ADR 0002](0002-image-builder.md)). Theia pins its golden image in one SSM parameter and refuses a malformed or floating pin; other users need the same without AWS. The pin store has to live somewhere CI can write and every laptop can read, with credentials they already hold.

## Decision

[`pin`](../../pin/README.md) is one `Store` with `Pin(name, key)` and `Resolve(name)`, over three backends picked by one location string, the one setting a config file holds.

- **Locations.** `file:///abs/dir` or a bare path is a directory, `ssm:/<prefix>` is a parameter path in AWS SSM Parameter Store, and `oci://<registry>/<repository>` is an OCI repository, usually the one the builder pushes to. An unknown scheme is refused rather than read as a path, so a typo never writes pins into a local directory.
- **Names are one charset every backend stores.** `/`-separated segments of lowercase letters, digits, `.` and `-`, each starting with a letter or digit, at most 124 characters. SSM takes the name as it is under the prefix (`/sbx/pins/theia/main`); the directory and the registry spell `/` as `_` (`theia_main`, tag `pin-theia_main`), which no name contains, so the mapping is one-to-one, and a segment never begins with `.`, so no name is a hidden or parent path. 124 keeps `pin-<name>` inside an OCI tag's 128 characters.
- **The value is the bare key**, 64 lowercase hex characters. `Resolve` refuses any other stored value, so a hand-edited or foreign value fails at the read that would launch it instead of launching the wrong thing.
- **Directory:** one file per pin holding the key and a newline, written to a temporary file in the same directory and renamed over the old one, so a reader sees the old pin or the new, never half of one.
- **SSM:** a `String` parameter written with `PutParameter` and `Overwrite`, read with `GetParameter`, through `aws-sdk-go-v2` with credentials and region from its default chain. `ParameterNotFound` is the not-found outcome; any other SDK error keeps its AWS error code.
- **OCI:** the tag `pin-<name>` points at an OCI image manifest whose annotation `com.github.theia-vision-inc.sbx.image-key` holds the key and whose one layer is the empty descriptor (`application/vnd.oci.empty.v1+json`, the two bytes `{}`), because image-spec 1.1 says a manifest SHOULD carry at least one layer and a registry may refuse one with none. It is written and read through `go-containerregistry` with the Docker credential keychain, as the builder reaches the registry. Moving a pin is one manifest PUT; a 404 is the not-found outcome, and any other registry failure keeps the registry's error code.
- **Errors.** The backends are the seam: a missing pin wraps the sentinel `ErrNotFound` and reads `no pin named <name> in <location>`, the outcome `sbx new` reports, and every other failure is a `pin.Error` naming the location and pin with the vendor's code and cause.

## Consequences

- The store holds what a pin points at, not its history; the backend's own history serves as one (SSM parameter versions, the registry's tag log where it keeps one, the file system's backups).
- Concurrent writers of one pin race, and the last write wins; CI moves each pin from one job.
- An OCI repository with immutable tags, such as an ECR repository set to `IMMUTABLE`, can create a pin but never move it.
- A registry that answers 401 or 403 for a repository the first push has yet to create, as Docker Hub does, reports that as a `pin.Error` with the registry's code rather than as a missing pin, because the same answer also means bad credentials.
- An `ssm:` store uses the region of the default chain (`AWS_REGION` or the profile); a pin in another region needs that region set for the command.

## Alternatives

- **An S3 object per pin.** It needs a bucket even for users whose images are in a registry, and S3 has no not-found distinct from denied without `ListBucket`; SSM covers the AWS case with a smaller permission (`ssm:GetParameter` on one path).
- **A git tag or a file committed to the project's repository.** Moving it needs push rights and makes a commit or tag per build, and `sbx new` would need the repository cloned.
- **The pin tag pointing at the built image itself.** A tag names one manifest, but a key has one image per architecture, so the pin would need an index assembled from them, and the key could no longer be read back from it; an annotation on a small artifact holds the key itself.
- **A config blob instead of an annotation.** Both work; an annotation is visible in the manifest a registry UI or `crane manifest` shows, with no second blob to fetch.
- **oras-go for the artifact.** It targets OCI artifacts directly, but `go-containerregistry` is already the builder's registry client, and its in-process registry runs the tests.
- **SSM `SecureString`.** A key is not a secret, and a `String` needs no KMS permission to read.
