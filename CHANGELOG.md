# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed
- `no-disconnected-nodes` now detects bare standalone flowchart node definitions such as `orphan`.

### Added

- JEV semantic review now selects a bounded A2UI reading order and density, and
  the Worker returns a Google A2UI v1.0 surface built from validated results.
- Added coverage for JEV presentation choices, A2UI component ordering, and
  bounded issue summaries.

- Pull requests now check introduced dependencies for known vulnerabilities, and weekly Go vulnerability scans check reachable dependencies.
- Bounded, process-local analysis result caching for the Go API and Worker; short-lived semantic decision reuse with concurrent request coalescing; conditional caching for stable metadata endpoints.
- Estimated byte budgets and Prometheus occupancy reporting for Go parser caches.
- Prometheus hit, miss, and eviction counters for Go analysis result caching.
- Worker analysis now returns structural metrics and SARIF 2.1.0 reports.
- Worker lint support now includes sequence, class, ER, and state diagrams, with the supported rule list published through discovery endpoints.

### Changed

- Pinned the Node parser to Mermaid 13.0.0 and adapted its `prepare()` AST to the existing ParserAST contract; retained the v12 semantic baseline and added source locations for all supported diagram families.
- The Swagger diagram tester now has labeled inputs, keyboard tabs, responsive layouts, single live result announcements, and text-only rendering for API responses.
- OpenRouter semantic-review retries now honor bounded `Retry-After` hints and forward longer provider delays to callers.
- Kaseki documentation and DRY workflows now submit to Soyuz with the scoped submission token and report admission without polling for execution completion.
- Go/API/CLI releases can be published from `main` with Linux amd64 and arm64 bundles, SHA-256 checksums, and a prior source-tag rollback reference.
- Raised the minimum Node.js version for parser and project tooling to 26.
- Worker deterministic analysis endpoints now share a 120-request-per-source-IP-per-minute limit.
- Per-request Go parser memory profiles now use one-shot subprocesses; only the configured profile uses retained workers.
- Go HTTP connections now have bounded header, request, response, and idle timeouts.
- Updated Wrangler, Undici, and sharp to patched dependency versions.
- Benchmark case JSON now omits empty optional description, diagram path, category, diagram type, and tags fields.
- Worker semantic review no longer requires a caller API key and is limited to five requests per source IP per minute in each Cloudflare location; MCP authentication remains unchanged.
- The served OpenAPI document no longer advertises unversioned routes that the server does not register; active versioned spelling aliases remain documented as deprecated.
- Parser cache expiration tracking now uses a min-heap independent of LRU recency, avoiding full-cache scans on cache access.
- Parser result caching is now configurable with independent success and syntax capacities, TTLs, and estimated byte budgets; setting any limit to zero disables that cache.
- The default Go lint engine now reports flowchart, sequence, class, ER, and state diagrams as lint-supported and runs each family's registered rules.

### Fixed

- The Mermaid 13 adapter now rejects excessively nested ASTs and state transitions with missing endpoints instead of traversing without a bound or emitting malformed edges.
- Guarded one-shot parser error inspection against results without error details.
- Parser AST class and participant locations now include leading indentation in their source columns.
- Parser cache entries now require successfully resolved parser and Mermaid version metadata; concurrent first parses share version discovery, while failed discovery bypasses caching and remains retryable.
- Parser cache eviction telemetry now counts both expired and capacity-evicted entries, including expirations discovered during cache misses and writes.
- Escaped newline characters in Prometheus metric label values.
- Worker analysis now reports `lint-supported=false` for recognized diagram types
  without Worker rules, and rejects malformed rule configuration instead of silently
  falling back to defaults.
- Production deployments now run only when Worker bundle inputs change on `main`;
  manual deployments remain limited to a confirmed `main` commit with successful CI.
- Removed spoofable request-hostname checks from MCP authorization; MCP access now relies on the configured API key.
- Corrected Worker compatibility-date configuration, repeated-node source columns, and malformed JSON error logging.
- Worker flowchart validation now rejects relations without a destination node, matching Mermaid preview behavior.

### Documentation

- Documented the Mermaid 13 parser adapter, v12 semantic baseline, and source-location behavior.
- Distinguished the deployed Cloudflare Worker API contract from the larger local Go server API, including a dedicated Worker reference.
- Reworked the README quick-starts, clarified Worker route authentication and public analysis behavior, and added automated checks for README local links.
- Clarified README shell and CLI output expectations, replaced unprovided container-image setup guidance with source/API instructions, and added README anchor and scheduled external-link checks.

### Benchmark Suite Enhancements (Phase 1)

- **False Positive Rate Tracking**: Benchmark suite now calculates and reports `false_positive_rate` (actual issues reported / total actual issues) per rule. Exposed in JSON, HTML, and CSV reports.
- **CSV Output Format**: Added `--output csv` flag (default: `json,html`). Benchmark results can now be exported as comma-separated values for spreadsheet analysis and programmatic integration.
- **Improved Version Detection**: Benchmark runner now detects version from:
  1. `MERM8_VERSION` environment variable (CI/build)
  2. `git describe --tags` (local development)
  3. Linker flag `-ldflags` (at build time)
  Makefile updated to propagate version via linker flags and environment variables.
- **Test Case Deduplication Warning**: Benchmark discovery now detects and warns about duplicate fixture content (same `.mmd` file included multiple times with different names). Helps identify wasted benchmark runtime.
- **Enhanced HTML Report**: False positive counts and rates added to rule metrics table for transparency into rule over-reporting behavior.

### Benchmark Suite Enhancements (Phase 2)

- **Performance Regression Detection**: Benchmark comparison (`--compare-baseline`) now detects and alerts on:
  - Detection rate drops (existing behavior, same threshold)
  - Parse time increases >10% per rule
  - Lint time increases >10% per rule
  Alerts printed with rule, baseline→current values, percentage increase, and threshold. Separate alerts for each regression type.
- **Test Coverage Analysis**: New "Coverage Analysis" section in HTML report shows:
  - ✅ Full coverage status when all rules have ≥5 test cases  
  - ⚠️ Limited coverage with list of low-coverage rules (<5 cases) and uncovered diagram types
  Helps identify gaps in test suite systematically.
- **Sample Size Indicators**: Detection rate now displays with sample size (e.g., "100.00% (2/2)") showing actual case count. Rules with <5 test cases display ⚠️ low-confidence badge in rule name column. Improves distinction between high-confidence metrics (many cases) and low-confidence ones (few cases).

### Benchmark Suite Enhancements (Phase 3)

- **Parser Instance Caching**: Benchmark runner now initializes a single parser instance at startup and reuses it across all benchmark cases, eliminating subprocess creation overhead per case. Parser is created once during `Run()` and passed to each `executeCase()` call. Reduces benchmark execution overhead while maintaining identical result accuracy.

### Benchmark Suite Enhancements (Phase 4)

- **Test Suite Expansion for New Diagram Types**: Added comprehensive test fixtures for sequence, class, ER, and state diagrams:
  - **Sequence diagrams**: 17 fixtures (valid interactions, duplicate actors, high message count, deep nesting, parallel messages)
  - **Class diagrams**: 12 fixtures (inheritance, composition, interfaces, circular dependencies, deep hierarchies)
  - **ER diagrams**: 10 fixtures (entity relationships, many-to-many, circular references, single entity edge cases)
  - **State diagrams**: 10 fixtures (state machines, transitions, unreachable states, nested states)
  - Total new fixtures: 49 across 4 diagram types; combined with 18 existing flowchart fixtures = 67 test cases
- **Updated Contributing Guide**: Extended `CONTRIBUTING.md` with diagram-type-specific examples, fixture templates, and best practices for sequence, class, ER, and state diagrams. Helps future contributors author test cases for new diagram types as rules are implemented.

Fixtures are discoverable and ready for rule implementation. As new rules are added for each diagram type, the existing fixtures will automatically be evaluated by the benchmark suite.

### Benchmark Suite Enhancements (Phase 5)

- **Enhanced Metadata Syntax**: Test fixtures now support optional expected issue counts in rule annotations:
  - `%% @rule: no-cycles:1` specifies expected count (currently for documentation)
  - Multiple rules with counts: `%% @rule: max-fanout:3, max-depth:1`
  - Enables future strict validation where exact counts must match
- **Trend Tracking Infrastructure**: Added data structures (`TrendMetric`, `TrendHistory`) for tracking benchmark metrics over time:
  - Timestamp-based metric recording per rule and benchmark run
  - Tracks detection rate, false positive rate, parse/lint times
  - Foundation for longitudinal analysis and regression detection across multiple benchmark runs
  - Current implementation stores structures (JSON serializable); collection for future runs not yet implemented
- **Interactive HTML Report** (Phase 5 Enhancement):
  - **Simple filtering**: Search box to filter rules by name (real-time highlighting)
  - **Click-to-sort table headers**: Sort by any column (rule name, pass count, detection rate, timing)
  - **Clean indicators**: ↑/↓/↕ symbols show current sort state (no animations, simple visual feedback)
  - Vanilla JavaScript with zero dependencies—works offline
  - Follows "normal UI" aesthetic: functional, no decorative elements, minimal transitions

### Benchmark Suite Enhancements (Phase 6)

- **Rule-Specific Debug Context in Failed Cases**: When a test case fails, the HTML report now displays contextual debugging guidance tied to the rule being tested. Template function `ruleContext()` maps rule IDs to actionable hints:
  - `no-cycles`: "Verify no circular edges exist. Check for A→B→...→A patterns."
  - `max-fanout`: "Check node has ≤6 outgoing edges. Count direct connections."
  - `max-depth`: "Verify depth ≤4 from root to deepest leaf. Count node levels."
  - `no-disconnected-nodes`: "All nodes except source must have incoming edges."
  - `no-duplicate-node-ids`: "Node IDs must be unique. Check id duplicates."
  Helps developers quickly understand expected rule behavior when fixing failing test fixtures.

- **Markdown Output Format for CI/CD**: Added `--output markdown` flag (can be combined with `json`, `html`, `csv`). Benchmark results are now exported as GitHub-flavored markdown, suitable for posting in CI/CD workflow comments or CI dashboards:
  - Summary section with timestamp, version, execution time
  - Rule metrics table (pipe-delimited for GitHub markdown)
  - Failed cases section with expected vs. actual values
  - Output to `benchmarks/reports/latest-results.md`
  Enables seamless integration with GitHub Actions, GitLab CI, and other workflow automation.

### Added

- Added an authenticated Worker `/v1/semantic-review` endpoint that batches six
  typed JEV semantic judgements while keeping its probabilistic response separate
  from deterministic analysis issues.
- Added bounded semantic state with Mermaid node and edge labels, configurable
  Decisions API model selection, timeout/retry handling, and metadata-only JEV
  observability.
- Configurable parser timeout via `PARSER_TIMEOUT_SECONDS` environment variable (1–60 seconds, default 5s). Exposed in `GET /info` response as `parser_timeout_seconds` field.
- `POST /analyze/sarif` returns SARIF 2.1.0 format for all error responses (previously returned JSON with 200 OK). **Breaking change**: Clients must expect proper HTTP status codes (400, 413, 504, 503, 500) with SARIF error format.
- Comprehensive test coverage for timeout configurability, SARIF error response format, and concurrent error handling.

### Changed

- Flowchart AST node IDs from the Node parser bridge now preserve Mermaid case-sensitive identity (for example, `A` and `a` remain distinct IDs) while trimming incidental whitespace.
- Parser default execution mode is now `pool` (instead of `subprocess`); startup logging and parser tuning guidance now emphasize sizing `PARSER_WORKER_POOL_SIZE` to host CPU/memory capacity.
- **API now gracefully handles unknown rule IDs** — Unknown or cross-diagram-type rules are silently skipped during analysis instead of returning `400 invalid_config`. Clients can now send universal rule configurations without diagram-type-specific filtering. Deprecation warnings are included in the response to help clients identify and update outdated configs.
- Parser source enhancement is now gated to flowchart-family diagrams and can be toggled with `PARSER_SOURCE_ENHANCEMENT` (`true` by default) for controlled rollout.
- Source-level node analysis was optimized to avoid repeated full-source passes and reduce regex-heavy scanning overhead on large diagrams.

- Parser bridge now caches successful parse results and syntax-error results using a short-lived LRU keyed by request code, parser limits, and parser version, with cache hit/miss/eviction telemetry exposed in Prometheus metrics.
- Parser bridge now supports a long-lived Node worker pool mode (`PARSER_MODE=pool`) with newline-delimited JSON request/response envelopes and per-request timeout recovery that recycles only the stuck worker process.
- Syntax-error remediation now recognizes unsupported first-line Mermaid types (`gantt`, `pie`) before generic fallback, returning dedicated `hints` and matching `help-suggestion` guidance with line-1 targeting.
- Syntax-error remediation now normalizes malformed first-line diagram type headers (e.g. `sequence`, `class`, `stateDiagramv2`, and casing/punctuation variants) into canonical Mermaid keywords, emits `diagram_type_header_typo` hints, and prioritizes line-specific fix guidance in `help-suggestion`.
- Syntax-error remediation now detects prose/Markdown preambles before the first recognized Mermaid header, emits `non_mermaid_preamble_detected`, and provides guidance/examples to start with a diagram type on line 1.
- Syntax-error remediation hint targeting now prefers detector-derived source locations (line/column) for tabs, smart punctuation, unterminated edge labels, and unterminated quoted labels, falling back to parser positions when detector locations are unavailable.
- Generic syntax-error fallback messaging now includes bounded line/column context and compact source excerpts when available, while safely handling zero or out-of-range parser positions without changing response schema.
- Documented extensibility contract for rule IDs, `/v1/rules` compatibility guarantees, and deterministic plugin/rule loading strategy in API and namespace docs.
- Config normalization now accepts namespaced built-in rule IDs (`core/<id>`) as aliases, normalizes them to canonical built-in IDs, and deterministically merges mixed alias entries.
- Legacy nested config payloads (`{"rules":{...}}`) now follow the same canonical normalization path as versioned/flat payloads, so unknown rules are leniently ignored and emitted rule IDs remain canonical.
- Versioned config payloads with `{"schema-version":"v1"}` and omitted `rules` are now accepted and normalized to `rules:{}` while preserving unknown top-level key validation.
- `config.allow-unknown-rules` is now treated as a control key (not a rule ID) across versioned and legacy/flat config payloads, so it no longer triggers `unknown_option`/shape errors and still controls unknown-rule leniency (`true`) vs strict rejection (`false`).

- `GET /rules` and `GET /rules/schema` now advertise only rules implemented by the active runtime registry; configs that reference non-implemented/planned rules return `400 unknown_rule` without implying enforceability.
- Rule severity overrides are now normalized with case-insensitive, trimmed parsing, and only canonical values `error`, `warning`, and `info` are accepted; the legacy `warn` alias is now rejected.
- `POST /analyze/sarif` error responses now return proper HTTP status codes instead of 200 OK with embedded errors.
  - Invalid JSON: `400 Bad Request`
  - Request too large: `413 Payload Too Large`
  - Parser timeout: `504 Gateway Timeout`
  - Server busy: `503 Service Unavailable`
  - Internal errors: `500 Internal Server Error`
- CORS allowlist origin matching now supports constrained wildcard entries (single `*` with explicit prefix/suffix, e.g. `https://merm8-splash-*.vercel.app`) while preserving exact-match behavior as the default fast path.
- Analyze endpoints now apply conditional gzip compression for `application/json` and `application/sarif+json` responses when clients send `Accept-Encoding: gzip` and payloads exceed the response-size threshold, with correct `Content-Encoding` and `Vary: Accept-Encoding` headers.
- Trusted-proxy client attribution for analyze middleware now parses full `X-Forwarded-For` chains right-to-left, drops trusted proxy hops, prefers the first untrusted public hop, and falls back to `RemoteAddr` when no trustworthy forwarded client can be resolved.
- Analyze responses now include structured non-syntax `hints` for parsed-but-lint-unsupported diagram types and config-validation failures, with stable hint codes and remediation snippets while preserving existing `error` and `issues` fields.

## [0.1.0] - 2026-03-03

### Added

- Deterministic Mermaid lint API with `POST /analyze` and structured syntax/lint responses.
- Rule metadata discovery endpoint (`GET /rules`) for live rule/config documentation.
- Config JSON Schema endpoint (`GET /rules/schema`) and versioned schema artifact at `schemas/config.v1.json`.
- Per-rule suppression directives via `suppression-selectors` in canonical config.
- Health/readiness/metrics endpoints (`GET /healthz`, `GET /health`, `GET /ready`, `GET /metrics`).

### Changed

- Parser bridge now supports a long-lived Node worker pool mode (`PARSER_MODE=pool`) with newline-delimited JSON request/response envelopes and per-request timeout recovery that recycles only the stuck worker process.
- Canonical request/response/config JSON naming to kebab-case.
- Config handling to support versioned schema format (`{"schema-version":"v1","rules":{...}}`) with deprecation signaling for legacy key styles/shapes.
