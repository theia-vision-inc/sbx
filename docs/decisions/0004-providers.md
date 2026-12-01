# 0004 — One provider interface with declared capabilities; lambda-microvm runs AWS Lambda MicroVMs through the SDK

## Context

sbx runs the same sandbox image on more than one host: AWS Lambda MicroVMs, hosted sandbox services and a local machine. The hosts differ in ways a user has to see up front: whether a sandbox is its own VM, whether it runs in the user's account, whether memory is snapshotted, whether a suspended sandbox wakes on traffic, how long a sandbox may live, whether raw TCP reaches the guest, which architectures run, and what bounds capacity. Theia's reference implementation drives Lambda MicroVMs from Python with boto3: one image per project, a 4096-byte run hook payload, idle suspension with auto-resume, one retry when AWS ends a MicroVM with `Internal service error.`, termination of any MicroVM that fails before ready, idempotent removal, and port-scoped ingress tokens.

## Decision

[`provider`](../../provider/README.md) is one Go interface, and [`lambdamicrovm`](../../provider/lambdamicrovm/README.md) is its first implementation.

- **The interface is the lifecycle plus the two guest calls.** `Publish(key, arch)`, `Launch`, `Get`, `List`, `Suspend`, `Resume`, `Terminate`, `Exec` and `Logs`, plus `Route(id, guestPort)` for the ingress. Exec and logs go through the guest agent's HTTP API on port 19080 on every provider, so only how a provider reaches that port differs.
- **Capabilities are data, and the CLI branches only on them.** A `Capabilities` value declares isolation, hosting, memory snapshot, auto-resume, maximum lifetime, raw TCP, architectures and the memory quota's name. Nothing outside a provider names a provider.
- **Sandbox state is an open vocabulary.** Six lowercase states are constants, and a provider may report another, which callers handle rather than reject.
- **Two errors cross the seam.** `provider.NotFoundError` is a sandbox or public name the provider has no sandbox for, and `provider.Error` is every other failure, carrying the host's own code and message (AWS's `ServiceQuotaExceededException` and its reason, for one) and the vendor error as its cause. Callers never import a vendor package.
- **Routing and recreate are host-neutral.** `provider.Resolver` maps a public name `<port>-<id>.<domain>` on its listener port (443 for `https`, the port's `public` for `tls`) to the spec's guest port and asks the provider for a route; a port name is matched longest first, because names and ids both hold hyphens. `provider.Recreate` relaunches a sandbox's image key and architecture and terminates the old one, the step the CLI takes when a sandbox reaches its provider's lifetime cap.
- **lambda-microvm calls AWS through `aws-sdk-go-v2/service/lambdamicrovms`.** The SDK models every operation sbx needs (`RunMicrovm`, `GetMicrovm`, `ListMicrovms`, `SuspendMicrovm`, `ResumeMicrovm`, `TerminateMicrovm`, `CreateMicrovmAuthToken`, `CreateMicrovmImage`, `UpdateMicrovmImage`, `ListMicrovmImageVersions`, `GetMicrovmImageVersion`); its Smithy model, `codegen/sdk-codegen/aws-models/lambda-microvms.json` in the SDK's repository, is the source for the limits below, and IAM actions use the `lambda:` prefix it declares.
- **One MicroVM image per project, one version per image key.** Publish stores the image key as the version's description and treats a `SUCCESSFUL`, `ACTIVE` version with that description as a cache hit, and otherwise waits up to 30 minutes for the new version to build, so switching to this provider never rebuilds what the builder already pushed. The version is built from a one-line Dockerfile, `FROM <repo>:<key>-arm64`, in a zip in S3, because AWS's image build takes its code artifact from S3; the tag is content-addressed by the key. Each image build request carries a fresh client token, so a failed build can be retried.
- **AWS's own ingress carries everything into the guest.** The hooks listener and the guest agent share port 19080. A launch passes the launch config as the run hook payload with an empty `id`, because AWS assigns the MicroVM's id only on `RunMicrovm`; the guest takes the id from the run hook's `microvmId`. The model caps the payload at 4096 bytes, and a larger launch config is refused before any AWS call. Exec, logs and routes use a 60-minute token from `CreateMicrovmAuthToken` scoped to port 19080; a route for a guest port is `wss://<endpoint>/tcp/<port>`, which the agent bridges to that port, so lambda-microvm declares no raw TCP of its own.
- **Lifecycle follows the spec's policy within AWS's caps.** Idle defaults to 900 seconds and suspended time to 13,500 seconds, as in Theia's reference; auto-resume is on. Maximum lifetime defaults to AWS's cap of 28,800 seconds, a spec asking for more is refused naming the cap, and a sandbox's expiry is its start plus its maximum duration.
- **A launch is ready when the agent says so.** It polls the agent's `/healthz` through the ingress for up to two minutes, reading the MicroVM's state between polls. A MicroVM that ends first fails the launch with AWS's state reason; when that reason is `Internal service error.`, it launches once more and retries nothing else. Any other failure or cancellation before ready terminates the MicroVM, with a context that survives the caller's cancellation.

## Consequences

- A new provider implements one interface and declares its capabilities; the CLI, the ingress and recreate work with it unchanged.
- `List` on lambda-microvm reports no expiry, because AWS's listing carries no maximum duration; `Get` does.
- The memory quota is reported by name (`L-CD1C0CC4`), not read, so sbx needs no Service Quotas permission; a launch past it fails with AWS's reason.
- The guest agent answers AWS's lifecycle hooks and bridges `/tcp/<port>`, so a lambda-microvm image without the agent never becomes ready.
- Anyone in the account who can call these APIs on the image can list, exec into and remove every sandbox; there is no per-user ownership.

## Alternatives

- **Calling the MicroVM REST API with the SDK's SigV4 signer.** The SDK client covers every operation with typed inputs and errors, so a hand-rolled client would only duplicate it.
- **One MicroVM image per image key.** A 64-hex key fits the 64-character name rule, but images would pile up per build and `ListMicrovms` could no longer be scoped to one project's image.
- **Tags or the client token for the key-to-version mapping.** `UpdateMicrovmImage` takes no tags, and a client token derived from the key would replay a failed build instead of retrying it; the description is set on both create and update and comes back in every version listing.
- **The `agent` package's client.** The provider needs three of the agent's calls; a small unexported client matching the agent's HTTP contract keeps the provider independent of the agent server's package, and it has the shared client's method signatures, so either can stand in for the other.
- **Service Quotas for the memory quota's value.** One more client and permission for a number that changes rarely and that AWS's refusal already explains.
- **A provider-name switch in the CLI.** It spreads provider differences across the codebase; declared capabilities keep them in the provider.
