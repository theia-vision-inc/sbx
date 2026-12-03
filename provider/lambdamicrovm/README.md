# lambdamicrovm

The `lambda-microvm` provider: each sandbox is an AWS Lambda MicroVM in your own account, arm64 only, launched from a MicroVM image version that is a memory snapshot of the prepared guest. AWS suspends it when idle, resumes it on the next connection, and terminates it after at most eight hours. It calls AWS through `aws-sdk-go-v2`'s `lambdamicrovms`, `s3` and `sts` clients with credentials from the SDK's default chain. Why it works this way is in [ADR 0004](../../docs/decisions/0004-providers.md).

| File | What it does |
| :--- | :--- |
| `lambdamicrovm.go` | `Config`, whose `toml` tags make it the CLI config's `[providers.lambda-microvm]` table, `New` and `Provider`: the image's ARN built from the region, the account STS's `GetCallerIdentity` names on first use, and `Image`, publishing an image key as a MicroVM image version whose Dockerfile starts the agent with `--hooks lambda-microvm`, launch with its readiness wait (the MicroVM `RUNNING` and the agent ready, an ingress token AWS refuses while `PENDING` retried until the deadline), single retry and cleanup, each retry and cleanup logged through `log/slog` with the MicroVM's id, get, list, suspend, resume and idempotent terminate of MicroVMs of the configured image only, exec, logs and deploy through the guest agent with `agent.NewClient` and AWS's ingress headers, and routes through AWS's ingress; every AWS failure becomes a `provider.Error` with AWS's code and message. |
| `lambdamicrovm_test.go` | Theia's cloud cases through the `provider.Provider` interface against a fake AWS and an `httptest` agent: capabilities, launch to terminate with exec, logs and deploy, a launch that waits out `PENDING` (a restored agent already ready, ingress tokens refused) and one stuck there, a spec's own policy, policy defaults and the eight-hour cap, recreate-on-expiry, a quota refusal, the retry on `Internal service error.` and its log, cleanup of a launch that never gets ready and its log, the 4096-byte run hook limit, publish's cache hit, wait on a version still building, create with its Dockerfile, update and failed build, and an account lookup failure as the operation's error; the fake refuses an image name where AWS takes an ARN, as AWS does. |

## Resources you create

| Resource | Used by | Notes |
| :--- | :--- | :--- |
| An ECR repository | publish | The builder's `Repo`; the build role must be able to pull from it. |
| An S3 bucket | publish | `Bucket`, holding the code artifacts under `sbx/`. |
| An image build role | publish | `BuildRole`, assumed by AWS to build the image. |
| Egress network connectors | launch | `Egress`, optional ARNs; the guest reaches the network only through them; a guest behind egress connectors alone can be given its proxy through the CLI's per-provider `env` ([cmd/sbx/README.md](../../cmd/sbx/README.md)). |
| A DNS zone | the ingress | `Domain`; `*.<domain>` points at the shared ingress. |

The MicroVM image itself is named by `Image` and created by the first publish; every other call names it by its ARN, `arn:aws:lambda:<region>:<account>:microvm-image:<Image>`, because AWS refuses a bare name there. Launching needs `lambda:RunMicrovm`, `lambda:GetMicrovm`, `lambda:ListMicrovms`, `lambda:SuspendMicrovm`, `lambda:ResumeMicrovm`, `lambda:TerminateMicrovm`, `lambda:CreateMicrovmAuthToken`, `lambda:ListMicrovmImageVersions`, `lambda:GetMicrovmImageVersion` and `lambda:PassNetworkConnector` on the connectors; publishing also needs `lambda:CreateMicrovmImage`, `lambda:UpdateMicrovmImage`, `s3:PutObject` on the bucket and `iam:PassRole` on the build role. Running memory is bounded by the account's ARM MicroVM memory quota (`L-CD1C0CC4`), and a launch past it fails with AWS's `ServiceQuotaExceededException` and its reason. A large stack, with a long seed of image loads, deploys and migrations, needs `memory_mib = 8192` so the snapshot has room, and the image's ready hook gets AWS's maximum of 3600 seconds to finish it, inside publish's 70-minute wait for the build.

## What the guest answers

The image's hooks listener is the guest agent's port 19080. AWS posts the run hook to `/aws/lambda-microvms/runtime/v1/run` with the payload and the MicroVM's `microvmId`, which the guest's [`guest`](guest/README.md) handler delivers to the agent as its launch config with `id` set to that `microvmId`; image builds wait on `/aws/lambda-microvms/runtime/v1/ready` before the snapshot. The agent also bridges a WebSocket at `/tcp/<port>` to that guest port, which is how the ingress reaches `tls` ports and HTTPS services.
