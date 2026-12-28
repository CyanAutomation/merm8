# AGENTS.md

## Repo overview

This repository is a **Go API + CLI project** with a **Node-based Mermaid parser**.

Key areas:
- API server: `cmd/server`, `internal/api`
- CLI: `cmd/merm8-cli`
- Parser bridge: `internal/parser` and `parser-node/parse.ts`
- Rules engine: `internal/engine`, `internal/rules`
- Docs: `docs/`, `API_GUIDE.md`, `IMPLEMENTATION_GUIDE.md`

## Programmatic capability parity

- For each meaningful user-visible data read or domain action, provide a documented, typed, tested programmatic equivalent where appropriate. Share domain logic, validation, and authorization across callers. Do not weaken authorization, expose privileged operations outside existing authorization/trust boundaries, or add endpoints for presentation-only behavior. New features should demonstrate parity or document a concise rationale.
- This repository provides HTTP/Worker REST, CLI, and MCP; keep their contracts and tests aligned with shared analysis and rule behavior.

## Build/test commands

Use the canonical project commands from the `Makefile` and README:
- `make vet`
- `make lint`
- `make test-contract`
- `go test ./...`
- `go test -tags=integration ./cmd/server`
- `make benchmark`

Parser-related and integration tests depend on the Node runtime and the `parser-node` bridge; ensure that environment is available when validating parser behavior.

## Change hygiene

- For user-visible behavior changes, update `CHANGELOG.md` under `## [Unreleased]` (per `CONTRIBUTING.md`).
- Update docs in `docs/` and/or `API_GUIDE.md` whenever API contracts, configuration, or examples change.
- Keep canonical API/config naming in **kebab-case** (per README and API docs).

## Code conventions

- Standard Go flow: run `gofmt`, `go vet`, and `go mod tidy` as appropriate.
- Keep tests deterministic where possible; runtime-dependent parser behavior should be covered in integration-tagged coverage (see `cmd/server/README.md` guidance).
- Preserve versioned endpoint preference (`/v1/...`) and legacy alias/deprecation behavior when touching HTTP routes.

## Safety guidance

- Avoid broad refactors unrelated to the task.
- Prefer minimal diffs.
- Keep API response fields and backward compatibility consistent unless the contract change is explicit.

## Fallow changed-code review

Keep the existing blocking new-only TypeScript audit and all Go, Node, security and workflow checks. Use the lockfile-installed Fallow executable after `npm ci` and `npm --prefix parser-node ci`; do not substitute an unpinned global tool.

Before committing, stage the intended JavaScript or TypeScript changes, then run:

```sh
./node_modules/.bin/fallow audit --gate new-only --staged --format json
```

Before pushing or declaring the pull request ready, also audit the complete branch delta (not just the last staged edit). Refresh the target branch and regenerate the V8 test coverage used by CI; do not reuse stale coverage.

Set `TARGET_BRANCH` to the confirmed PR target branch name (for example, `export TARGET_BRANCH=main` only for a PR targeting `main`). Ensure `origin` is the target repository; the fetch uses `FETCH_HEAD` from the explicitly fetched branch, not a possibly stale tracking ref. No target defaults are assumed.

```sh
(
  set -e
  : "${TARGET_BRANCH:?Set TARGET_BRANCH to the PR's actual target branch}"
  git check-ref-format "refs/heads/$TARGET_BRANCH"
  git fetch --no-tags origin "refs/heads/$TARGET_BRANCH"
  base="$(git merge-base HEAD FETCH_HEAD)"
  test -n "$base"
  coverage_dir="$(mktemp -d)"
  NODE_V8_COVERAGE="$coverage_dir" npm test
  ./node_modules/.bin/fallow audit --gate new-only --base "$base" --coverage "$coverage_dir" --format json
)
```

Run the full-branch audit after committing all intended changes. Stop if the target ref or merge base cannot be resolved, install or test fails, or the audit cannot complete.

Inspect the structured verdict: exit 0 can include warnings; exit 1 indicates an error-level finding or failed gate; exit 2 or malformed/missing output means the audit did not complete. Fix genuine introduced findings, explain warnings or inherited findings, and report both audit scope and verdict. Never suppress a failed audit, broaden ignores or weaken thresholds to make a PR green. Trace callers and dynamic consumers before removing code; avoid unrelated debt cleanup. Fallow supplements rather than replaces the existing tests.
