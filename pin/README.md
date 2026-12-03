# pin

The pin store. A pin is a name, such as `theia/main`, that points at a `build.ImageKey`: CI moves a pin after a build with `Store.Pin(ctx, name, key)`, and `sbx new` reads it with `Store.Resolve(ctx, name)`. `Open(ctx, location)` picks the backend from one location string. Why pins live in these three places, and how each stores one, is in [ADR 0003](../docs/decisions/0003-pin-store.md).

| File | What it does |
| :--- | :--- |
| `pin.go` | `Store`, `Open`, `Pin` and `Resolve`, the name and key rules, `ErrNotFound` for a name the store holds no pin for, and `Error` for every other failure, with the vendor's code and cause. |
| `file.go` | The directory backend: one file per pin, written to a temporary file and renamed into place. |
| `ssm.go` | The AWS SSM Parameter Store backend over the SDK's `PutParameter` and `GetParameter`, with credentials and region from the SDK's default chain. |
| `oci.go` | The OCI backend: a `pin-<name>` tag in the repository, pointing at an artifact whose one layer is the OCI empty descriptor and whose manifest annotation holds the key. |
| `pin_test.go` | Round trip, overwrite and missing pin on every backend, invalid names and locations, malformed stored values and vendor codes, against a temporary directory, an in-process registry and an in-process SSM endpoint that the real SDK client calls, with the AWS default chain cut off from the machine's config. |

## Locations

| Location | Backend | Where a pin named `theia/main` lives |
| :--- | :--- | :--- |
| `file:///var/lib/sbx/pins` | directory | the file `/var/lib/sbx/pins/theia_main` |
| `/var/lib/sbx/pins`, `pins`, `./pins` | directory; a relative path is relative to the working directory | the file `theia_main` in that directory |
| `ssm:/sbx/pins` | SSM Parameter Store | the `String` parameter `/sbx/pins/theia/main` |
| `oci://ghcr.io/acme/sandbox` | OCI repository | the tag `ghcr.io/acme/sandbox:pin-theia_main` |

A `file://` location names an absolute directory, created on the first pin. An `ssm:` prefix is a parameter path: `/`-separated segments of letters, digits, `_`, `.` and `-`. Any other `<scheme>:` is refused, so a relative directory whose first segment holds a colon is written `./<dir>`.

## Names and errors

A pin name is `/`-separated segments of lowercase letters, digits, `.` and `-`, each starting with a letter or digit, at most 124 characters. `Resolve` wraps `ErrNotFound` (`no pin named theia/main in ssm:/sbx/pins`) when the store holds no such pin; every other failure, including a stored value that isn't an image key, is a `*pin.Error`. Why the rule and how each backend reports a missing pin are in the ADR.
