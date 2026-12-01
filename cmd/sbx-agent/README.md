# sbx-agent

The guest agent binary, the process the sandbox image starts at boot: `sbx-agent [--launch /run/sbx/launch.json] [--listen :19080] [--ready-timeout 60s] <path to sbx.toml>`. It loads the spec, reads the launch config the provider wrote, takes the spec's directory as the project directory, and runs [`agent.Serve`](../../agent/README.md) with the real docker CLI and JSON logs on stderr until SIGINT or SIGTERM.

| File | What it does |
| :--- | :--- |
| `main.go` | The flags, the spec and launch config reads, and the signal handling around `agent.Serve`. |
| `main_test.go` | Serves a spec end to end through the agent client, and refuses a missing spec, an invalid spec, a missing or malformed launch config and secrets that differ from the spec's. |
