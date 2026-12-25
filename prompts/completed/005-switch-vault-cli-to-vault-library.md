---
status: completed
summary: Switched all vault domain imports from github.com/bborbe/vault-cli/pkg/domain to github.com/bborbe/vault/pkg/domain, bumped agent to v0.159.1 and vault to v0.7.0, and added an Unreleased changelog entry.
execution_id: agent-sentry-issue-analyzer-exec-005-switch-vault-cli-to-vault-library
dark-factory-version: v0.201.8
created: "2026-12-25T21:30:28Z"
queued: "2026-12-25T21:30:28Z"
started: "2026-12-25T21:36:17Z"
completed: "2026-12-25T21:41:14Z"
task: 3aea832d-dfc9-487f-809d-fff12e3d8ec7
---

# Switch vault-cli imports to github.com/bborbe/vault

<summary>
- The agent-sentry-issue-analyzer code takes its shared vault types from the standalone vault library instead of the vault command-line tool
- The dependency on the agent library is bumped to the release that uses the shared vault library
- No source file imports the vault command-line tool's packages any more
- The dependency list names the new library and drops the old one
- Runtime behavior is unchanged and the existing test suite still passes
- A changelog entry records the switch
</summary>

<objective>
Move agent-sentry-issue-analyzer's dependency on the vault domain types from the CLI module `github.com/bborbe/vault-cli` to the shared library `github.com/bborbe/vault`, and bump `github.com/bborbe/agent` to the release that uses the library, so it no longer depends on the CLI as a library.
</objective>

<context>
This repository has no root `CLAUDE.md`. Read `docs/dod.md` for the Definition of Done. Read the coding plugin docs at `/home/node/.claude/plugins/marketplaces/coding/docs/`: `changelog-guide.md` (Unreleased placement and the required conventional prefix) and `go-precommit.md`.
`github.com/bborbe/vault-cli/pkg/domain` (v0.208.0) and `github.com/bborbe/vault/pkg/domain` (v0.7.0) are NOT type aliases: each defines its own named types, and `TaskPhase` and `TaskStatus` are distinct types in the two modules. The files this repo uses (`task_phase.go`, `task_status.go`, `task.go`, `content.go`) are identical copies in both modules; other files in the package have diverged, which is irrelevant here because the repo uses only the task-related types and constants. The exported API now carries `vault/pkg/domain` types.
`github.com/bborbe/agent` is at v0.151.0, which still requires `vault-cli`; the target `v0.159.1` is the release that uses `github.com/bborbe/vault`. Bumping agent to v0.159.1 and switching this repo's import together keeps the domain types identical and lets `go mod tidy` drop `vault-cli` completely.
`go.mod` currently requires `github.com/bborbe/vault-cli v0.208.0` and `github.com/bborbe/agent v0.151.0`; the target releases are `github.com/bborbe/vault v0.7.0` and `github.com/bborbe/agent v0.159.1`.
</context>

<requirements>
1. In every Go file that imports `github.com/bborbe/vault-cli/pkg/domain`, replace the import path with `github.com/bborbe/vault/pkg/domain` (keep any existing import alias). The files are:
   - cmd/run-task/main.go
   - cmd/run-task/main_test.go
   - main.go
   - main_test.go
   - pkg/factory/factory.go
   - pkg/factory/fix_handoff_wiring_test.go
   - pkg/factory/fix_wiring_test.go
   - pkg/factory/jira_proposal_wiring_test.go
   - pkg/factory/reassign_wiring_test.go
   - pkg/steps/deep-planning.go
   - pkg/steps/planning.go
2. Run `go get github.com/bborbe/vault@v0.7.0 github.com/bborbe/agent@v0.159.1` and then `go mod tidy`, so `go.mod` requires `github.com/bborbe/vault v0.7.0` and `github.com/bborbe/agent v0.159.1` and no longer names `github.com/bborbe/vault-cli`. The agent bump also raises shared transitive dependencies (e.g. `bborbe/*`, `ginkgo`/`gomega`, `golang.org/x/*`, `getsentry/sentry-go`, `google/pprof`) in `go.mod`/`go.sum`; that is expected — do not pin them back.
3. Add a `## Unreleased` section directly below the `# Changelog` preamble and above the newest `## vX.Y.Z` header (currently `## v0.32.1`) in `CHANGELOG.md`, with one bullet:
   `- refactor: switch vault domain types from github.com/bborbe/vault-cli/pkg/domain to github.com/bborbe/vault/pkg/domain and bump github.com/bborbe/agent to v0.159.1`
4. Before finishing, re-run the <verification> commands and confirm they pass; walk each summary bullet against the change. No new test is required: this is an import-path and dependency swap with no new behavior, and the existing suite (run by `make precommit`'s `test` target) compiles and exercises the new `vault/pkg/domain` types; say so in your final message. The `docs/dod.md` scenario criterion also does not apply — no integration seam or behavior changed; say so explicitly in the completion report rather than reporting it as a blocker.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git
- Do NOT change runtime behavior and do NOT add, remove or rename any types or methods — the only code change is the `pkg/domain` import path (the exported API keeps its names and now carries `vault/pkg/domain` types; that is expected)
- Do NOT bump the version or create a tag
- Keep the pre-existing `exclude` block in `go.mod` (`cloud.google.com/go v0.26.0`) — it predates this change; do not remove it. The `docs/dod.md` criterion "No `exclude` or `replace` directives in go.mod" is already unmet on master by this block: note it in the completion report as a pre-existing accepted exception, NOT a blocker, and do not downgrade the report to `partial` for it once `make precommit` passes.
- Do NOT run `go mod vendor` (even though `docs/dod.md` mentions it). If `make precommit` fails in `vulncheck`/`osv-scanner` on a dependency raised by the agent bump, report it as a blocker — do not run `go mod vendor` and do not hand-edit `go.mod`/`go.sum`.
- Do NOT hand-edit `go.mod` or `go.sum`; let `go get` and `go mod tidy` write them
- Do NOT touch any file other than the Go imports, `go.mod`, `go.sum`, and `CHANGELOG.md`
- Existing tests must still pass
- In the worktree container `.git` is masked: run the project gate as `ROOTDIR=/workspace VERSION=dev make precommit`. Bare `make precommit` dies at parse time (`ROOTDIR` empty → `include /common.env`; `Makefile.docker` `VERSION` empty → `git describe` fails).
</constraints>

<verification>
- `ROOTDIR=/workspace VERSION=dev make precommit` — must pass. (`.git` is masked in the worktree container, so `ROOTDIR` and `Makefile.docker`'s `git describe` VERSION both come back empty; the env overrides let the Makefile parse.)
- `! grep -rq 'github.com/bborbe/vault-cli' --include='*.go' .` — must succeed (no Go import left).
- `! grep -q 'github.com/bborbe/vault-cli' go.mod` — must succeed (module no longer required).
- `! grep -q 'github.com/bborbe/vault-cli' go.sum` — must succeed (go.sum cleaned).
- `grep -q 'github.com/bborbe/vault v0.7.0' go.mod` — must succeed.
- `grep -q 'github.com/bborbe/agent v0.159.1' go.mod` — must succeed.
- `grep -q '^## Unreleased' CHANGELOG.md` — must succeed.
- `awk '/^## /{sec=$0} /vault\/pkg\/domain/{print "sits under: " sec}' CHANGELOG.md` — must print `sits under: ## Unreleased`.
</verification>
