# One iteration

Read the root AGENTS.md, SPEC.md, BACKLOG.md, PROGRESS.md, DECISIONS.md and the applicable README.md criteria here. The controller selects one task. If this README is your only instruction, run ./docs/research/blood-sqlite/ralph.sh --status and follow its launch instructions. Never start another loop inside a task.

1. Inspect the current code, git diff and untracked files. Resume unfinished work for the assigned ID. Follow the dependency decisions and any previous review findings.
2. Demonstrate the missing behavior with a failing test or reproduce the baseline for measurement tasks. Implement the task and add its check from SPEC.md. Put recurring verification in the task's checked-in shell gate. Use named tests and disposable fixtures for file-backed checks. Run the gate and relevant regressions, diagnose failures, and report the commands and observed results. Record material design decisions in DECISIONS.md.
3. Review the diff including untracked files. Leave changes unstaged. The controller owns git staging, commits, progress, and retries. Keep this directory unchanged except DECISIONS.md. Keep generated files and private logs in .scratch. No secrets, production data, remote changes or deployment.
4. Return the requested JSON only. A ready report lists every changed file relative to the repo, including the check, a concrete summary, commands with observed results, and remaining risks. If genuinely blocked, report the precise blocker, attempted recovery and safe next step. Preserve incomplete work.

For a review, inspect only. Check every changed file including new ones, tests, gate contents and failure paths. Reject missing criteria, vacuous checks, unsafe commands, weakened assertions and unrelated changes. For END inspect the cumulative implementation and release evidence. Return actionable findings with file paths.
