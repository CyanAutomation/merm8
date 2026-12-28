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

Keep the existing blocking new-only TypeScript audit and all Go, Node, security and workflow checks. Use the lockfile-installed Fallow executable at exactly `4.0.1` after `npm ci`, `npm --prefix parser-node ci`, and `npm --prefix fallow-v3-compat ci`; do not substitute an unpinned global tool. Keep `.fallowrc.json`'s health thresholds, exclusions, boundaries, severities, and audit gate unchanged when updating the CLI. Keep the pinned v3.59.1 health compatibility gate until captured v3/v4 health fixtures show parity.

Before committing, stage the intended JavaScript or TypeScript changes, then run:

```sh
./node_modules/.bin/fallow audit --gate new-only --fail-on-parse-error --staged --format json
```

Before pushing or declaring the pull request ready, also audit the complete branch delta (not just the last staged edit). Refresh the target branch and regenerate the V8 test coverage used by CI; do not reuse stale coverage. Run both the existing covered health gate and the no-coverage audit that matches the hosted baseline.

Set `TARGET_BRANCH` to the confirmed PR target branch name (for example, `export TARGET_BRANCH=main` only for a PR targeting `main`). Ensure `origin` is the target repository; the fetch uses `FETCH_HEAD` from the explicitly fetched branch, not a possibly stale tracking ref. No target defaults are assumed.

```sh
(
  set -e
  : "${TARGET_BRANCH:?Set TARGET_BRANCH to the PR's actual target branch}"
  git check-ref-format "refs/heads/$TARGET_BRANCH"
  git fetch --no-tags origin "refs/heads/$TARGET_BRANCH"
  base_sha="$(git rev-parse --verify 'FETCH_HEAD^{commit}')"
  head_sha="$(git rev-parse --verify 'HEAD^{commit}')"
  merge_bases="$(git merge-base --all "$base_sha" "$head_sha")"
  test "$(printf '%s\n' "$merge_bases" | wc -l | tr -d ' ')" = 1
  coverage_dir="$(mktemp -d)"
  NODE_V8_COVERAGE="$coverage_dir" npm test
  FALLOW_BASE_SHA="$base_sha" FALLOW_HEAD_SHA="$head_sha" \
    FALLOW_REPORT_DIR="$(mktemp -d)" COVERAGE_DIR="$coverage_dir" \
    node scripts/fallow-audit-gate.mjs
)
```

The wrapper checks the exact installed CLI version, the v4 JSON protocol and schema, the unique full merge base, report identity, diagnostics, complete analysis sections, verdict/exit agreement, and a bounded validated artifact. GitHub Actions retains both raw reports and their manifest for seven days.

Run the full-branch audit after committing all intended changes. Stop if the target ref or merge base cannot be resolved, install or test fails, or the audit cannot complete.

Inspect the structured verdict: exit 0 can include warnings; exit 1 indicates an error-level finding or failed gate; exit 2 or malformed/missing output means the audit did not complete. Fix genuine introduced findings, explain warnings or inherited findings, and report both audit scope and verdict. Never suppress a failed audit, broaden ignores or weaken thresholds to make a PR green. Trace callers and dynamic consumers before removing code; avoid unrelated debt cleanup. Fallow supplements rather than replaces the existing tests.
