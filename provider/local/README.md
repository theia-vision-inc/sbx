# local

The `local` provider: each sandbox is a QEMU virtual machine on this machine, accelerated by HVF on an Apple silicon Mac or by KVM on Linux amd64 or arm64, running the host's own architecture. A sandbox boots from a packaged golden built from the image key's OCI image, writes only to its own copy-on-write overlay, and is reached through one loopback forward to the guest agent. Why it works this way is in [ADR 0009](../../docs/decisions/0009-local-provider.md).

| File | What it does |
| :--- | :--- |
| `local.go` | `Config`, `New` and `Provider`: launch from a checked golden with a per-sandbox overlay, launch config disk, loopback forward and agent token, waiting for the agent to report ready and cleaning up a launch that fails, whose error carries the serial console's tail with the agent token and secrets redacted; get and list from the runtime directory, list logging and skipping a sandbox whose state can't be read; suspend and resume through QMP, setting the guest clock on resume; idempotent terminate; exec, logs and routes through the guest agent. Every failure is a `provider.Error`, a host tool's carrying its output and its error as the cause. |
| `golden.go` | `Publish`, which pulls `<Repo>:<key>-<arch>`, flattens it into a tarball, copies out its kernel and initrd, builds an ext4 root disk from the tarball with `mke2fs -d`, converts it to compressed qcow2 with `qemu-img` and writes a manifest of the files' sha256 digests; and the golden check every launch runs against that manifest. |
| `qemu.go` | The accelerator, QEMU binary, machine and console per host; the QEMU command line; and the line-delimited JSON client for the QMP monitor and the QEMU guest agent, with QEMU's error class kept. |
| `agent.go` | The guest agent's HTTP API as the provider calls it through the loopback forward with the agent token: `/healthz`, `/exec` and `/logs`, reading their NDJSON streams. |
| `local_test.go` | The interface against a fake host (QEMU, `qemu-img` and `mke2fs` in process, with a QMP monitor, a guest agent socket and an `httptest` sbx agent) and an in-memory OCI registry: publish and its cache hit, golden refusals, the QEMU command line, readiness and launch cleanup, the runtime directory, suspend and resume with the clock, terminate, the guest agent calls, and the real host tool seam. |

## What the host needs

| Tool | Used by | Notes |
| :--- | :--- | :--- |
| `qemu-system-aarch64` or `qemu-system-x86_64` | launch | The host's architecture; on a Mac, Homebrew's `qemu`. Linux needs read and write access to `/dev/kvm`. |
| `qemu-img` | publish, launch | Ships with QEMU. |
| `mke2fs` from e2fsprogs 1.47.1 or later, built with libarchive | publish | Reads the image's tarball with `-d`, so files keep their owners, modes and device nodes without root. On a Mac, Homebrew's `e2fsprogs` is keg-only: put its `sbin` on `PATH`. |
| Registry credentials | publish | From Docker's credential helpers, as the builder uses them. |

## Directory layout

State lives under `Config.Dir`, `~/.sbx/local` by default, and is private to the user (mode 0700).

| Path | Holds |
| :--- | :--- |
| `images/<key>-<arch>/` | A golden: `root.qcow2`, `kernel`, `initrd` and `manifest.json` with the key, the architecture and each file's `sha256:` digest. Launch refuses a golden whose files don't match. Publish leaves an existing golden as it is, because running overlays read from it. |
| `<id>/` | One sandbox, a 12-character hex id: `sandbox.json` (image key, architecture, loopback forward port, agent token), the overlay `root.qcow2`, `launch/launch.json`, the QMP socket `qmp.sock`, the guest agent socket `qga.sock`, `serial.log` and `qemu.log`. |

Because the provider keeps no state in memory and QEMU runs as a daemon, a sandbox outlives the process that launched it, and the next `Get` or `List` finds it again from this directory. A sandbox whose QEMU has exited, after the machine restarts for one, reports the state `stopped` until it is terminated.

## What the image needs

The image's root filesystem boots as `/dev/vda` (ext4, no partition table) with the image's own `/boot/vmlinuz-*` and `/boot/initrd.img-*`, exactly one of each, and an init that brings up:

- networking by DHCP on the virtio NIC, which gives the guest QEMU's default address `10.0.2.15`;
- the sbx agent on port 19080, started with `--launch` pointing at `launch.json` on the read-only FAT disk `/dev/vdb1`;
- `qemu-guest-agent` on the `org.qemu.guest_agent.0` virtio port, which sets the clock on resume, and `/sbin/hwclock`, which it runs after setting the clock and without which every resume fails; on Debian bookworm and later and Ubuntu 22.10 and later it ships in `util-linux-extra`, which `qemu-guest-agent` doesn't pull in.

## Networking

Each sandbox has QEMU's user-mode network with IPv6 off: one free `127.0.0.1` port forwards to the agent, nothing off the machine reaches the guest, and egress is open. Open egress includes this machine's loopback: the guest reaches every service listening on the host's `127.0.0.1` through `10.0.2.2`, such as a local database or a container's published port, so a local sandbox should run only trusted code. QEMU's `restrict=on` with an egress proxy would close that path.

## Lifecycle

Launch, suspend and resume are the provider's; nothing pauses an idle sandbox, resumes one on traffic or ends one at an age, so the spec's `policy` is not applied. Suspend pauses the processors and keeps the memory in this machine's RAM; resume continues them and sets the guest clock to the host's, because a paused guest's clock stands still. A resume whose clock can't be set fails with the guest agent's error class and description.
