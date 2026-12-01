# guest

The AWS Lambda MicroVM hooks inside the guest, with no AWS SDK import: `Handler(*agent.Agent)` is the `agent.Config.Hooks` that `sbx-agent --hooks lambda-microvm` mounts on the agent's port 19080, which the [provider](../README.md) names as the image's hooks port. Why it works this way is in [ADR 0012](../../../docs/decisions/0012-guest-lifecycle.md).

| Hook | Answer |
| :--- | :--- |
| `POST /aws/lambda-microvms/runtime/v1/ready` | 200 once the prepared agent has seeded and passed its ready check, so the image build snapshots a ready stack; 503 before. |
| `POST /aws/lambda-microvms/runtime/v1/run` with `{"microvmId", "runHookPayload"}` | Decodes the payload (at most 4096 bytes) as the launch config, sets its `id` to `microvmId`, delivers it to the agent and answers 200 once the agent is ready, or 503 if it is not within 59 s, inside Lambda's 60 s cap. A repeat for the same MicroVM waits again; another MicroVM's, or a second launch config, gets 409; a malformed body or secrets that differ from the spec's get 400. |

| File | What it does |
| :--- | :--- |
| `guest.go` | `Handler`: the ready and run hooks, delivery once per MicroVM, the ready wait, and a log line for every refusal. |
| `guest_test.go` | Against a real prepared agent: the ready hook before and after the ready check passes; the run hook delivering the payload with the MicroVM's id and answering once ready, a repeat and another MicroVM; and the bad requests it refuses. |
