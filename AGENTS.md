# AGENTS.md — sbx

sbx turns a project spec (`sbx.toml`) into a sandbox image and runs it on any supported host. It is open source under Apache-2.0 and must not depend on Theia's private repositories; Theia consumes it like any other user. `CLAUDE.md` and `GEMINI.md` are symlinks to this file, so Claude, Codex and Gemini read the same rules. Routing is in `INDEX.md`; design defaults are in `README.md`; decisions are in `docs/decisions/`.

## Commands
- `./bin/verify`: `gofmt`, `go vet`, staticcheck, `go mod tidy -diff`, `go test -race`. The same script CI's `check` job runs; run it before claiming done.
- One test: `go test ./spec -run TestLoadTheiaStack`.
- Docs: `node bin/check-docs.mjs`, the docs check CI runs. It and `bin/shared-rules.mjs` are copies of `ai/bin/`; change them in `ai`, whose sync workflow opens a pull request here with the new copy, and never edit them here.

## Layout
- `spec/`: the project spec and its loader.
- `build/`: the content-addressed image builder.
- `pin/`: the pin store, named image keys that CI moves and `sbx new` reads.
- `provider/`: the provider interface and capabilities; `provider/lambdamicrovm/` runs sandboxes as AWS Lambda MicroVMs, and its `guest/` holds the hooks the guest agent mounts; `provider/vercel/` runs them on Vercel Sandbox; `provider/modal/` runs them as Modal Sandboxes; `provider/local/` runs them as QEMU VMs on this machine.
- `ingress/`: the shared ingress, an HTTPS front with the wildcard certificate, SNI passthrough and TCP-over-WebSocket routes; its `bridge/` is the guest-side bridge the agent mounts.
- `agent/`: the guest agent server and the client providers reach it with.
- `cmd/sbx/`: the `sbx` CLI, its config file and the provider registry.
- `cmd/sbx-agent/`: the guest agent binary.
- `cmd/sbx-acceptance/`: the cross-provider acceptance run, which drives the `sbx` CLI through the Acceptance cases on each provider.
- `actions/preview/`: the GitHub Actions recipe, a composite action and the script it runs.
- `bin/verify`: the gate. `bin/check-docs.mjs`: the docs check, with `bin/shared-rules.mjs`.
- `docs/decisions/`: one ADR per topic.

## Code rules
- **Errors translate at a seam.** An adapter over a vendor SDK, CLI or parser returns its own error type, named for the seam, keeping the vendor's error as its cause (`spec.Error` over the TOML parser). Callers handle only that type; inside a package, never wrap.
- **Every input that changes a build is named and pinned.** Images by digest, files by relative path inside the project.
- **Provider differences live in the provider.** The spec and the CLI branch only on capabilities a provider declares, never on a provider's name.
- **Start from the nearest existing path.** Name the closest thing already in the codebase that does this job, such as another provider, and list every place the new design differs from it, each with a reason. A difference with no reason goes.
- **Planners don't write code.** A plan names tasks, interfaces, and the behaviour each test proves; implementers write the code and the tests.
- **YAGNI.** Every new symbol, parameter or interface has a caller in the same PR.
- **Prefer an established package** over hand-rolled parsing, transport or retry, and record the packages considered in the ADR.
- **Comments:** zero by default; a doc comment on an exported identifier is one line, a package comment at most four. Rationale goes in an ADR.
- **Tests gate merge.** New behaviour ships tests, every fix ships a regression test, and each test is written and seen failing before the code.

## Docs and process (shared Theia rules)
- **Docs move with code.** Every code change touches a `.md` (a README, `INDEX.md` or an ADR). Each package README lists its files in one or two sentences each.
- **ADRs are living records.** The headline always describes the current design; a change rewrites it and prepends a `## History` entry (`### <date> — <change> (THE-xxx)` with **Was** / **Why then** / **Why changed**). Never open a second ADR for the same topic, and never edit a past History entry.
- **Markdown is one line per paragraph.**
- **No stateful text.** Never write "for now", "currently", "will be", "deferred to …" or "TBD". Reference a follow-up by its ticket.
- **No secrets in source.** `go.sum` is committed and in sync.
- **Traceability.** Every PR body lists its Linear ticket(s) under `THE`. Never write a bare `TODO`; write `TODO(THE-123): …`.
- **PRs carry product changes only.** Never commit an agent's working files: specs, plans, probe reports, or `.superpowers/` evidence. File moves and renames go in their own PR.
- **Human consent gates `main`.** Never merge, push to `main`, force-push or change repo settings without an explicit same-turn "merge it" from a human.
- **Review** runs on the open PR: `/theia-review` in Codex, then `/theia-resolve` in Claude. Never tag a review bot yourself.
- **Worktrees** live only in `.worktrees/<slug>`, where the slug is the branch name after its last `/`.

## Definition of done
`./bin/verify` and the docs check green · CI green · new behaviour tested · README/INDEX/ADR current · no secrets · Linear ticket(s) in the PR.
