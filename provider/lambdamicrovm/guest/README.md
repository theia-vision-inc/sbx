# guest

The AWS Lambda MicroVM hooks inside the guest, with no AWS SDK import: `Handler(*agent.Agent)` is the `agent.Config.Hooks` that `sbx-agent --hooks lambda-microvm` mounts on the agent's port 19080, which the [provider](../README.md) names as the image's hooks port. Why it works this way is in [ADR 0012](../../../docs/decisions/0012-guest-lifecycle.md).

| Hook | Answer |
| :--- | :--- |
| `POST /aws/lambda-microvms/runtime/v1/ready` | 200 once the prepared agent has seeded and passed its ready check, so the image build snapshots a ready stack; 503 before. |
| `POST /aws/lambda-microvms/runtime/v1/run` with `{"microvmId", "runHookPayload"}` | Decodes the payload as the launch config, sets its `id` to `microvmId`, delivers it to the agent and answers 200; the provider then waits on `/healthz`. A repeat, which is AWS retrying, answers 200 and changes nothing; a malformed body or secrets that differ from the spec's get 400. |

| File | What it does |
| :--- | :--- |
| `guest.go` | `Handler`: the ready and run hooks, and a log line for every delivery, repeat and refusal. |
| `guest_test.go` | Against a real prepared agent: the ready hook before and after the ready check passes; the run hook delivering the payload with the MicroVM's id, and a repeat; and the bad requests it refuses. |
