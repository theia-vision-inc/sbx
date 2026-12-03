## Summary

<!-- What and why, in 1–3 sentences. -->

Linear: THE-___  <!-- every ticket this PR closes or advances -->

## Testing

<!-- How you verified: ./bin/verify, a sandbox launched on a named provider, etc. -->

## Backlog / Follow-ups

<!-- Deferred work, each linking a Linear ticket. Default: None. -->

None

## Checklist

- [ ] `./bin/verify` green locally and the docs check (`node ../ai/bin/check-docs.mjs`)
- [ ] Tests written first and seen failing; a regression test for any fix
- [ ] Docs updated (README / INDEX / ADR) or `docs-exempt`
- [ ] No secrets; `go.sum` in sync

## Review (adversarial: Codex finds → Claude checks → human adjudicates)

- [ ] `/theia-review` run in Codex — fleet findings posted as inline comments
- [ ] `/theia-resolve` run in Claude — every finding resolved (✅) or escalated (🔴)
- [ ] All 🔴 escalations adjudicated before merge
