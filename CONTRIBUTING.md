# Contributing

QFA advises manual offers. Never automate play. Read [AGENTS.md](AGENTS.md)
and the [domain index](README.md).

## Verify

Review risky transitions early. Reproduce failures, recheck each fix,
then run the affected [CI jobs](.github/workflows/pr-ci.yml) before integration.
For [Sidebar edits](runelite-plugin/AGENTS.md#commands), follow focused tests
with the plugin build, Hub and dependency checks. Rerun after integration
changes. Include [Caddy-enabled e2e](e2e/README.md#running) for transport,
contract or harness changes and Go race tests for Go changes.

From the repository root, build with `deploy/build-flip.sh .`. Prepare the
test library with `tools/blood-sqlite/setup.sh`, then run
`tools/blood-sqlite/go.sh test -race -timeout 15m ./internal/... ./cmd/...`.

For market scoring changes, run `deploy/build-scorer.sh bin/flip-score`
to test the Blood worker and compare complete generations against Go.
Use [the production scoring path](docs/deployment.md#scheduler-cycle) for
the compiled-server tests. The benchmark below compares all default tiers
on identical synthetic histories and includes startup and data transfer.

```sh
FLIP_BLOOD_SCORER="$PWD/bin/flip-score" tools/blood-sqlite/go.sh test ./cmd/flip -run '^$' -bench '^BenchmarkMarketScoring$' -cpu=1 -benchtime=1x -count=3
```

Draft PRs skip tests and fail the aggregate check. Ready PRs run affected
jobs on each push. Main runs all jobs before deploying.

## Change Guidelines

- **CLI output, API shapes, and filter semantics** need matching e2e coverage.
- **Frozen numeric fixtures are contracts.** Regenerate one only when you have
  deliberately validated the new behavior, and say so in the PR.
- **Web API changes** need updated Swagger annotations and a regenerated spec
  (`go generate ./cmd/flip`).
- **Strategy changes** — scoring, filtering, allocation, replay — stay
  explainable through `evaluate.Evaluate` and `flip explain`.
