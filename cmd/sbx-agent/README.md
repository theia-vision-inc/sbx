# sbx-agent

The guest agent binary, the process the sandbox image starts at boot: `sbx-agent [--launch /run/sbx/launch.json] [--listen :19080] [--state /var/lib/sbx] [--images /sbx/images] [--hooks lambda-microvm] <path to sbx.toml>`. It loads the spec, takes the spec's directory as the project directory, sets its JSON log on stderr as the default logger, and runs [`agent.Serve`](../../agent/README.md) until SIGTERM, SIGINT or SIGHUP, stopping its services on each. Without `--hooks` it reads the launch config the provider wrote. `--hooks lambda-microvm` mounts the [Lambda MicroVM guest hooks](../../provider/lambdamicrovm/guest/README.md) on the agent's listener and, unless `--launch` is given, starts prepared, waiting for the run hook to deliver the launch config. `--state` is where the agent records that the seed ran, and `--images` the directory of pulled-image archives it loads before the seed, `build.ImagesPath` by default. Why it works this way is in [ADR 0012](../../docs/decisions/0012-guest-lifecycle.md).

As PID 1, as in an image whose ENTRYPOINT it is with no init, it starts itself again as the agent, forwards SIGTERM, SIGINT and SIGHUP to it, reaps every orphan the guest's processes leave, and exits as the agent does.

| File | What it does |
| :--- | :--- |
| `main.go` | The flags, the spec and launch config reads, the choice between a launch config and prepare, the hooks by provider name, and the signal handling around `agent.Serve`. |
| `init.go` | The PID 1 supervisor: start the agent, forward termination signals, reap every child, exit with the agent's status. |
| `main_test.go` | Serves a spec end to end through the agent client; starts prepared with `--hooks lambda-microvm`, seeds under `--state`, answers the ready hook and takes the run hook's launch config; and refuses a missing spec, an invalid spec, a missing or malformed launch config, secrets that differ from the spec's and unknown hooks. |
| `init_test.go` | On Linux, runs the supervisor as a child subreaper, the closest a test gets to PID 1, and proves it reaps an orphan, exits with the agent's status and forwards SIGTERM; and runs the binary's `main` to prove each forwarded signal stops the agent and its services. |
