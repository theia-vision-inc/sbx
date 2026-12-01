# agent

The guest agent, which runs inside every sandbox, and the client providers and the CLI reach it with. `Serve(ctx, listener, Config)` checks that the launch config's secrets are exactly the spec's, starts each service, retrying a container until docker runs it, runs the spec's ready command until it exits 0, and serves the API below on port 19080 from the start until `ctx` ends. Why it works this way is in [ADR 0006](../docs/decisions/0006-guest-agent.md); the binary that runs it is [`cmd/sbx-agent`](../cmd/sbx-agent/README.md).

| File | What it does |
| :--- | :--- |
| `agent.go` | `Launch`, `Config` and `Serve`: environment injection, the ready check and its generation, the token check, and the `/healthz`, `/exec` and `/logs` handlers over an NDJSON stream, with exec chunks that never split a UTF-8 character. |
| `service.go` | The process supervisor (restart after exit or on deploy, process-group stop), the bounded per-service log buffer and its followers, and container services started (retried until docker runs them) and read through the docker CLI. |
| `deploy.go` | The `/deploy` handler: extract the gzip tar under the project directory with its modification times, refusing unsafe entries, run the deploy command, restart the process services and wait for ready. |
| `docker.go` | Runs the docker CLI, failing with an error that keeps the command and its last stderr line. |
| `client.go` | `NewClient` for an agent at a URL, `NewClientWith` for one whose calls go through the caller's `*http.Client` (such as one trusting a provider's certificate), their `Exec`, `Logs`, `Ready` and `Deploy`, and `Error`, the one error every call returns. Every provider reaches its agent with it. |
| `agent_test.go` | Boot, ready, the token, a client whose calls go through the caller's HTTP client, exec (split characters, children killed when the client leaves), logs, process restarts and container services, retried and never blocking the API, against a fake `docker` on `PATH`. |
| `deploy_test.go` | Deploys that swap code in seconds, follow one another at once, keep modification times, kill a restarted service's children, fail, collide or carry unsafe entries; the ready generation and a ready check that outlives a departed client; and the proof that secrets reach every command but never disk or the agent's log. |

## API

Every request carries `X-Sbx-Agent-Token` when the launch config sets `agent_token`, or gets 403; with no token set there is no check, because the provider's own authenticated ingress guards the port. A refusal is JSON `{"error": "<sentence>"}`.

| Request | Answer |
| :--- | :--- |
| `GET /healthz` | `{"ready": true\|false}`: whether the ready command has exited 0 since boot or the last deploy. |
| `POST /exec` `{"command": [...], "env": {...}}` | NDJSON `{"stdout": …}` and `{"stderr": …}` chunks, each holding whole UTF-8 characters, then `{"exit": <int>}` (128 + the signal for a killed process) or `{"error": …}` when it cannot start. 400 for a body without a command. |
| `GET /logs?service=<name>&follow=true\|false` | NDJSON `{"service", "stream", "line"}`. A process service serves its last 1000 lines, then new ones while following; a container service streams `docker logs --tail 1000`, whose own errors arrive as `stderr` lines. 404 for a service the spec lacks. |
| `POST /deploy` with `X-Sbx-Revision` and a gzip tar body | NDJSON `{"progress": …}` lines, then `{"revision": …}` or `{"error": …}`. 409 while another deploy runs, 400 without a revision. |


The environment each command gets and the rules a deploy archive must meet are in [ADR 0006](../docs/decisions/0006-guest-agent.md).
