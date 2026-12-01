# pin

The pin store. A pin is a name, such as `theia/main`, that points at a `build.ImageKey`: CI moves a pin after a build with `Store.Pin(ctx, name, key)`, and `sbx new` reads it with `Store.Resolve(ctx, name)`. `Open(ctx, location)` picks the backend from one location string. Why pins live in these three places, and how each stores one, is in [ADR 0003](../docs/decisions/0003-pin-store.md).

| File | What it does |
| :--- | :--- |
| `pin.go` | `Store`, `Open`, `Pin` and `Resolve`, the name and key rules, and the two errors: `NotFoundError` for a name the store holds no pin for, and `Error` for everything else, with the vendor's code and cause. |
| `file.go` | The directory backend: one file per pin, written to a temporary file and renamed into place. |
| `ssm.go` | The AWS SSM Parameter Store backend over the SDK's `PutParameter` and `GetParameter`, with credentials and region from the SDK's default chain. |
| `oci.go` | The OCI backend: a `pin-<name>` tag in the repository, pointing at an empty artifact whose manifest annotation holds the key. |
| `pin_test.go` | Round trip, overwrite, missing pin, invalid names, keys and locations, malformed stored values and backend failures, against a temporary directory and an in-process registry. |
| `ssm_test.go` | The SSM backend against a fake SDK client: the parameter it writes, a missing parameter, a malformed value, and AWS errors kept with their code and cause. |

## Locations

| Location | Backend | Where a pin named `theia/main` lives |
| :--- | :--- | :--- |
| `file:///var/lib/sbx/pins` | directory | the file `/var/lib/sbx/pins/theia_main` |
| `/var/lib/sbx/pins`, `pins`, `./pins` | directory; a relative path is relative to the working directory | the file `theia_main` in that directory |
| `ssm:/sbx/pins` | SSM Parameter Store | the `String` parameter `/sbx/pins/theia/main` |
| `oci://ghcr.io/acme/sandbox` | OCI repository | the tag `ghcr.io/acme/sandbox:pin-theia_main` |

A `file://` location names an absolute directory, created on the first pin. An `ssm:` prefix is a parameter path: `/`-separated segments of letters, digits, `_`, `.` and `-`. Any other `<scheme>:` is refused, so a relative directory whose first segment holds a colon is written `./<dir>`.

## Names

A pin name is `/`-separated segments, each a lowercase letter or digit followed by lowercase letters, digits, `.` and `-`, at most 124 characters in all. Every backend can store that set as it is, except that the directory and OCI backends spell `/` as `_`, which no name contains, so two names never share a file or tag; 124 keeps `pin-<name>` inside an OCI tag's 128 characters, and lowercase keeps names distinct on a case-insensitive disk.

## Errors

`Resolve` returns a `*NotFoundError` (`no pin named theia/main in ssm:/sbx/pins`) when the store holds no such pin: a missing file or directory, SSM's `ParameterNotFound`, or a registry 404. Every other failure is a `*pin.Error` naming the location and pin, with the vendor's code (an AWS error code such as `AccessDeniedException`, or the registry's first error code such as `DENIED`) and the cause: an invalid location, name or key, a stored value that isn't 64 lowercase hex characters, or a backend that failed.
