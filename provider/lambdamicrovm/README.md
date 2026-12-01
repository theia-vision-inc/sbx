# lambdamicrovm

The `lambda-microvm` provider: each sandbox is an AWS Lambda MicroVM in your own account, arm64 only, launched from a MicroVM image version that is a memory snapshot of the prepared guest. AWS suspends it when idle, resumes it on the next connection, and terminates it after at most eight hours. It calls AWS through `aws-sdk-go-v2`'s `lambdamicrovms` and `s3` clients with credentials from the SDK's default chain. Why it works this way is in [ADR 0004](../../docs/decisions/0004-providers.md).

| File | What it does |
| :--- | :--- |
| `lambdamicrovm.go` | `Config`, `New` and `Provider`: publishing an image key as a MicroVM image version, launch with its readiness wait, single retry and cleanup, get, list, suspend, resume, idempotent terminate, exec and logs through the guest agent, and routes through AWS's ingress; every AWS failure becomes a `provider.Error` with AWS's code and message. |
| `agent.go` | The guest agent's HTTP API as the provider calls it through AWS's ingress: `/healthz`, `/exec` and `/logs`, reading their NDJSON streams. |
| `lambdamicrovm_test.go` | Theia's cloud cases through the `provider.Provider` interface against a fake AWS and an `httptest` agent: capabilities, launch to terminate, policy defaults and the eight-hour cap, recreate-on-expiry, a quota refusal, the retry on `Internal service error.`, cleanup of a launch that never gets ready, the 4096-byte run hook limit, and publish's cache hit, create, update and failed build. |

## What it does with AWS

- **Publish** looks for a `SUCCESSFUL`, `ACTIVE` version of the configured MicroVM image whose description is the image key, and stops there if one exists. Otherwise it uploads `sbx/<key>.zip`, a zip holding one `Dockerfile` reading `FROM <Repo>:<key>-arm64`, to the artifact bucket, calls `CreateMicrovmImage` (the first time) or `UpdateMicrovmImage` with the base image, build role, `ARM_64`, the configured memory, all OS capabilities and the hooks below, and waits up to 30 minutes for the version to become `SUCCESSFUL` and `ACTIVE`, failing with AWS's state reason otherwise.
- **Launch** writes the launch config with an empty `id` as the run hook payload, refused above 4096 bytes before any AWS call, then calls `RunMicrovm` on the key's version with AWS's `HTTP_INGRESS` connector, the configured egress connectors, a fresh client token, the spec's idle and suspended durations (default 900 and 13,500 seconds) with auto-resume, and its maximum lifetime (default and cap 28,800 seconds). It waits up to two minutes for the guest agent's `/healthz` to report ready, reading the MicroVM's state between polls. A MicroVM that ends first fails the launch with AWS's state reason, and one that ends with `Internal service error.` is launched once more. Any other failure or cancellation before ready terminates the MicroVM.
- **Get, list, suspend, resume, terminate** map to `GetMicrovm`, `ListMicrovms` (paged, terminating and terminated left out), `SuspendMicrovm`, `ResumeMicrovm` and `TerminateMicrovm`. A MicroVM of another image is not found. Terminate leaves a gone or ending MicroVM alone. A sandbox's image key is its version's description, and its expiry is its start plus its maximum duration; the listing carries no expiry.
- **Exec, logs and routes** mint a 60-minute `CreateMicrovmAuthToken` scoped to the agent port 19080 and send it with `X-aws-proxy-port: 19080` to the MicroVM's endpoint. A route for guest port `P` is `wss://<endpoint>/tcp/P` with those headers.

## Resources you create

| Resource | Used by | Notes |
| :--- | :--- | :--- |
| An ECR repository | publish | The builder's `Repo`; the build role must be able to pull from it. |
| An S3 bucket | publish | `Bucket`, holding the code artifacts under `sbx/`. |
| An image build role | publish | `BuildRole`, assumed by AWS to build the image. |
| Egress network connectors | launch | `Egress`, optional ARNs; the guest reaches the network only through them. |
| A DNS zone | the ingress | `Domain`; `*.<domain>` points at the shared ingress. |

The MicroVM image itself is named by `Image` and created by the first publish. Launching needs `lambda:RunMicrovm`, `lambda:GetMicrovm`, `lambda:ListMicrovms`, `lambda:SuspendMicrovm`, `lambda:ResumeMicrovm`, `lambda:TerminateMicrovm`, `lambda:CreateMicrovmAuthToken`, `lambda:ListMicrovmImageVersions`, `lambda:GetMicrovmImageVersion` and `lambda:PassNetworkConnector` on the connectors; publishing also needs `lambda:CreateMicrovmImage`, `lambda:UpdateMicrovmImage`, `s3:PutObject` on the bucket and `iam:PassRole` on the build role. Running memory is bounded by the account's ARM MicroVM memory quota (`L-CD1C0CC4`), and a launch past it fails with AWS's `ServiceQuotaExceededException` and its reason.

## What the guest answers

The image's hooks listener is the guest agent's port 19080. AWS posts the run hook to `/aws/lambda-microvms/runtime/v1/run` with the payload and the MicroVM's `microvmId`, which the guest writes as the launch config with `id` set to that `microvmId`; image builds wait on `/aws/lambda-microvms/runtime/v1/ready` before the snapshot. The agent also bridges a WebSocket at `/tcp/<port>` to that guest port, which is how the ingress reaches `tls` ports and HTTPS services.
