# agent

The guest agent, which runs inside every sandbox, and the client providers and the CLI reach it with. `Serve(ctx, listener, Config)` checks that the launch config's secrets are exactly the spec's, starts each service, runs the spec's ready command until it exits 0 within the ready timeout, and serves the API below on port 19080 until `ctx` ends. Why it works this way is in [ADR 0006](../docs/decisions/0006-guest-agent.md); the binary that runs it is [`cmd/sbx-agent`](../cmd/sbx-agent/README.md).

| File | What it does |
| :--- | :--- |
| `agent.go` | `Launch`, `Config` and `Serve`: environment injection, the ready check and its generation, the token check, and the `/healthz`, `/exec` and `/logs` handlers over an NDJSON stream. |
| `service.go` | The process supervisor (restart with backoff, restart on deploy, process-group stop), the bounded per-service log buffer and its followers, and container services started and read through the docker CLI. |
| `deploy.go` | The `/deploy` handler: spool the gzip tar, check every entry, extract it under the project directory, run the deploy command, restart the process services and wait for ready. |
| `docker.go` | `Docker`, the seam over the docker CLI, `DockerExec`, the real one, and `DockerError`, which keeps the command, its exit status and its last stderr line. |
| `client.go` | `NewClient` and its `Exec`, `Logs`, `Ready` and `Deploy`, and `Error`, the one error every call returns. |
| `agent_test.go` | Boot, ready, the token, exec, logs, process restarts and container services against a fake docker CLI, plus `DockerExec` itself. |
| `deploy_test.go` | Deploys that swap code in seconds, fail, collide or carry unsafe entries, and the proof that secrets reach every command but never disk or the agent's log. |

## API

Every request carries `X-Sbx-Agent-Token` when the launch config sets `agent_token`, or gets 403; with no token set there is no check, because the provider's own authenticated ingress guards the port. A refusal is JSON `{"error": "<sentence>"}`.

| Request | Answer |
| :--- | :--- |
| `GET /healthz` | `{"ready": true\|false}`: whether the ready command has exited 0 since boot or the last deploy. |
| `POST /exec` `{"command": [...], "env": {...}}` | NDJSON `{"stdout": …}` and `{"stderr": …}` chunks, then `{"exit": <int>}` (128 + the signal for a killed process) or `{"error": …}` when it cannot start. 400 for a body without a command. |
| `GET /logs?service=<name>&follow=true\|false` | NDJSON `{"service", "stream", "line"}`. A process service serves its last 1000 lines, then new ones while following; a container service streams `docker logs`. 404 for a service the spec lacks, 502 when `docker logs` fails before its first line. |
| `POST /deploy` with `X-Sbx-Revision` and a gzip tar body | NDJSON `{"progress": …}` lines, then `{"revision": …}` or `{"error": …}`. 409 while another deploy runs, 400 without a revision. |

## Environment

Every service, the ready command, the deploy command and each exec get the agent's own environment plus, later entries winning: `SBX_ID` and `SBX_DOMAIN` from the launch config, the service's `env`, the launch `env`, the launch `secrets`, and an exec's own `env`. A container service gets the same list without the agent's own environment, passed as `--env NAME` so values stay out of the docker command line. The agent never logs a value and writes none to disk.

## Deploy rules

The body is spooled to a temporary file and every entry is checked before any is written, so a refused archive changes nothing. Entries are refused when they are absolute or leave the project directory, when a symlink or hard link points outside it, or when they are anything but a file, directory or link. Extraction goes through `os.Root`, so no write follows an existing symlink out of the project, and a file's mode keeps only `0755` bits plus owner read and write. Entries overwrite what is there; files the archive lacks stay.
