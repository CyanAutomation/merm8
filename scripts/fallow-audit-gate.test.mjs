import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtempSync,
  mkdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import test from "node:test";
import { tmpdir } from "node:os";
import path from "node:path";
import {
  buildFallowArgs,
  createLegacyFallowConfig,
  main,
  validateAuditRefs,
  validateAuditReport,
  validateFallowVersion,
  validateLegacyAuditReport,
} from "./fallow-audit-gate.mjs";

const baseSha = "a".repeat(40);
const headSha = execFileSync("git", ["rev-parse", "HEAD"], { encoding: "utf8" }).trim();

function v4Attribution(overrides = {}) {
  return {
    gate: "new-only",
    dead_code_introduced: 0,
    dead_code_inherited: 0,
    complexity_introduced: 0,
    complexity_inherited: 0,
    duplication_introduced: 0,
    duplication_inherited: 0,
    invalid_suppression_marker_introduced: 0,
    invalid_suppression_marker_inherited: 0,
    invalid_threshold_override_introduced: 0,
    invalid_threshold_override_inherited: 0,
    styling_introduced: 0,
    styling_inherited: 0,
    duplication_demoted: 0,
    diff_risk_introduced: 0,
    ...overrides,
  };
}

function v3Attribution(overrides = {}) {
  return {
    gate: "new-only",
    dead_code_introduced: 0,
    dead_code_inherited: 0,
    complexity_introduced: 0,
    complexity_inherited: 0,
    duplication_introduced: 0,
    duplication_inherited: 0,
    styling_introduced: 0,
    styling_inherited: 0,
    duplication_demoted: 0,
    diff_risk_introduced: 0,
    ...overrides,
  };
}

function report(overrides = {}) {
  return {
    kind: "audit",
    protocol_version: 1,
    schema_version: 1,
    version: "4.0.1",
    command: "audit",
    verdict: "pass",
    changed_files_count: 1,
    base_ref: baseSha,
    head_sha: headSha.slice(0, 12),
    summary: {
      dead_code_findings: 0,
      dead_code_has_errors: false,
      complexity_findings: 0,
      duplication_clone_groups: 0,
      invalid_suppression_marker_findings: 0,
      invalid_threshold_override_findings: 0,
      total_findings: 0,
      by_rule: {},
    },
    attribution: v4Attribution(),
    gate_outcomes: {
      "audit-verdict": { status: "pass", enforced: true },
      "parse-error": { status: "pass", enforced: true },
    },
    dead_code: { schema_version: 1, summary: { by_rule: {} }, findings: [] },
    architecture: { schema_version: 1, summary: { by_rule: {} }, findings: [] },
    duplication: { schema_version: 1, summary: { by_rule: {} }, findings: [] },
    health: { schema_version: 1, summary: { by_rule: {} }, findings: [] },
    ...overrides,
  };
}

function legacyReport(overrides = {}) {
  return {
    kind: "audit",
    schema_version: 15,
    version: "3.59.1",
    command: "audit",
    verdict: "pass",
    changed_files_count: 1,
    base_ref: baseSha,
    head_sha: headSha.slice(0, 12),
    summary: {
      dead_code_issues: 0,
      dead_code_has_errors: false,
      complexity_findings: 0,
      duplication_clone_groups: 0,
    },
    attribution: v3Attribution(),
    gate_outcomes: {
      "audit-verdict": { status: "pass", enforced: true },
      "parse-error": { status: "pass", enforced: true },
    },
    dead_code: {},
    duplication: {},
    complexity: { findings: [] },
    ...overrides,
  };
}

test("accepts only the exact signed Fallow CLI version", () => {
  assert.equal(
    validateFallowVersion("fallow 4.0.1\nverified: yes; fallow 4.0.1 signed\n", "4.0.1"),
    "4.0.1",
  );
  assert.throws(() => validateFallowVersion("fallow 3.59.1\nverified: yes\n", "4.0.1"));
  assert.throws(() => validateFallowVersion("fallow 4.0.10\nverified: yes\n", "4.0.1"));
  assert.throws(() => validateFallowVersion("fallow 4.0.1\nverification unavailable\n", "4.0.1"));
});

test("validates exact full base and head commits and one full merge base", () => {
  assert.equal(
    validateAuditRefs({
      baseSha,
      headSha,
      resolvedBaseSha: baseSha,
      resolvedHeadSha: headSha,
      checkedOutHeadSha: headSha,
      mergeBases: `${baseSha}\n`,
    }),
    baseSha,
  );
  assert.throws(() => validateAuditRefs({
    baseSha: baseSha.slice(0, 12), headSha,
    resolvedBaseSha: baseSha, resolvedHeadSha: headSha, checkedOutHeadSha: headSha,
    mergeBases: `${baseSha}\n`,
  }));
  assert.throws(() => validateAuditRefs({
    baseSha, headSha,
    resolvedBaseSha: baseSha, resolvedHeadSha: headSha, checkedOutHeadSha: "c".repeat(40),
    mergeBases: `${baseSha}\n`,
  }));
  assert.throws(() => validateAuditRefs({
    baseSha, headSha,
    resolvedBaseSha: baseSha, resolvedHeadSha: headSha, checkedOutHeadSha: headSha,
    mergeBases: `${"c".repeat(40)}\n${"d".repeat(40)}\n`,
  }));
  assert.throws(() => validateAuditRefs({
    baseSha, headSha,
    resolvedBaseSha: baseSha, resolvedHeadSha: headSha, checkedOutHeadSha: headSha,
    mergeBases: `${"e".repeat(12)}\n`,
  }));
});

test("preserves explicit new-only scope and separates covered from hosted no-coverage audits", () => {
  assert.deepEqual(buildFallowArgs({ base: baseSha, coverageDir: "/tmp/v8" }), [
    "audit", "--format", "json", "--quiet", "--gate", "new-only",
    "--fail-on-parse-error", "--base", baseSha, "--coverage", "/tmp/v8",
  ]);
  assert.deepEqual(buildFallowArgs({ base: baseSha }), [
    "audit", "--format", "json", "--quiet", "--gate", "new-only",
    "--fail-on-parse-error", "--base", baseSha,
  ]);
});

test("accepts v4 pass and warn reports with matching successful process exits", () => {
  for (const verdict of ["pass", "warn"]) {
    const value = report({
      verdict,
      gate_outcomes: {
        "audit-verdict": { status: verdict, enforced: true },
        "parse-error": { status: "pass", enforced: true },
      },
    });
    assert.equal(
      validateAuditReport({
        stdout: JSON.stringify(value),
        exitCode: 0,
        expectedBase: baseSha,
        expectedHead: headSha,
      }).verdict,
      verdict,
    );
  }
});

test("requires the process exit code, JSON verdict, and gate outcome to agree", () => {
  const failed = report({
    verdict: "fail",
    gate_outcomes: {
      "audit-verdict": { status: "fail", enforced: true },
      "parse-error": { status: "pass", enforced: true },
    },
  });
  assert.equal(validateAuditReport({
    stdout: JSON.stringify(failed), exitCode: 1, expectedBase: baseSha, expectedHead: headSha,
  }).verdict, "fail");
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(failed), exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
  }));
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report()), exitCode: 1, expectedBase: baseSha, expectedHead: headSha,
  }));
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ gate_outcomes: { "audit-verdict": { status: "fail" } } })),
    exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
  }));
});

test("rejects malformed, missing, or mismatched report diagnostics", () => {
  const invalidReports = [
    "not json",
    "",
    JSON.stringify(report({ protocol_version: 2 })),
    JSON.stringify(report({ schema_version: 2 })),
    JSON.stringify(report({ version: "3.59.1" })),
    JSON.stringify(report({ base_ref: "c".repeat(40) })),
    JSON.stringify(report({ head_sha: "c".repeat(12) })),
    JSON.stringify(report({ gate_outcomes: undefined })),
    JSON.stringify(report({ workspace_diagnostics: "invalid" })),
    JSON.stringify(report({ workspace_diagnostics: [{
      kind: "source-parse-degraded", path: "src/degraded.ts", message: "degraded",
    }] })),
  ];
  for (const stdout of invalidReports) {
    assert.throws(() => validateAuditReport({
      stdout, exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
    }));
  }
});

test("rejects every degrading diagnostic regardless of severity, including legacy nesting diagnostics", () => {
  const v4Degraded = report({
    workspace_diagnostics: [{
      kind: "malformed-tsconfig",
      path: "tsconfig.json",
      message: "diagnostic with incomplete analysis",
      degrades_analysis: true,
      severity: "warning",
    }],
  });
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(v4Degraded),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /parse or workspace error diagnostic/);

  const v3Degraded = legacyReport({
    workspace_diagnostics: [{
      kind: "source-nesting-too-deep",
      path: "src/deep.ts",
      message: "source nesting exceeded its limit",
    }],
  });
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(v3Degraded),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /parse or workspace error diagnostic/);

  const malformedFlag = report({
    workspace_diagnostics: [{
      kind: "boundaries-not-configured",
      path: ".",
      message: "boundaries not configured",
      degrades_analysis: "true",
    }],
  });
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(malformedFlag),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /malformed workspace diagnostic/);
});

test("resolves abbreviated report heads uniquely to the exact expected commit", () => {
  const ambiguousSpawn = (command, args) => {
    if (command === "git" && args[0] === "rev-parse") {
      return { status: 128, stdout: "", stderr: "fatal: short object ID is ambiguous" };
    }
    throw new Error(`unexpected command ${command} ${args.join(" ")}`);
  };
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report()),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
    cwd: process.cwd(),
    spawn: ambiguousSpawn,
  }), /ambiguous|resolve/i);

  const mismatchedSpawn = (command, args) => {
    assert.equal(command, "git");
    assert.deepEqual(args.slice(0, 3), ["rev-parse", "--verify", "--end-of-options"]);
    return { status: 0, stdout: `${"c".repeat(40)}\n`, stderr: "" };
  };
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report()),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
    cwd: process.cwd(),
    spawn: mismatchedSpawn,
  }), /exact checked-out commit/);
});

test("requires locked-schema attribution counts and validates optional attribution fields", () => {
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ attribution: undefined })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /attribution/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ attribution: v4Attribution({ complexity_introduced: -1 }) })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /attribution.*count/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ attribution: v4Attribution({ complexity_worsened: "2" }) })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /optional attribution complexity worsened count/);
  for (const field of [
    "dead_code_introduced", "dead_code_inherited", "complexity_introduced", "complexity_inherited",
    "duplication_introduced", "duplication_inherited", "invalid_suppression_marker_introduced",
    "invalid_suppression_marker_inherited", "invalid_threshold_override_introduced",
    "invalid_threshold_override_inherited", "styling_introduced", "styling_inherited",
    "duplication_demoted", "diff_risk_introduced",
  ]) {
    const attribution = v4Attribution();
    delete attribution[field];
    assert.throws(() => validateAuditReport({
      stdout: JSON.stringify(report({ attribution })),
      exitCode: 0,
      expectedBase: baseSha,
      expectedHead: headSha,
    }), /attribution.*count/);
  }
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ summary: { ...report().summary, by_rule: { debt: "0" } } })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /rule debt count/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ summary: { ...report().summary, complexity_skipped: "false" } })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /optional complexity skipped/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ attribution: v4Attribution({ worsened: "warning" }) })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /optional attribution worsened field/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ attribution: v4Attribution({ worsened_diagnostic: 1 }) })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /optional attribution diagnostic field/);
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport({ attribution: v3Attribution({ dead_code_inherited: null }) })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /attribution.*count/);
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport({ summary: { ...legacyReport().summary, dead_code_issues: undefined } })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /legacy dead-code issues count/);
});

test("rejects partial analysis sections but accepts Fallow's documented empty-diff report", () => {
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(report({ health: undefined })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }));
  const empty = report({
    changed_files_count: 0,
    dead_code: undefined,
    architecture: undefined,
    duplication: undefined,
    health: undefined,
  });
  assert.equal(validateAuditReport({
    stdout: JSON.stringify(empty), exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
  }).changed_files_count, 0);
});

test("rejects reports above the configured artifact byte bound", () => {
  const value = report({ padding: "x".repeat(128) });
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(value),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
    maxBytes: 64,
  }));
});

test("creates a v3-compatible copy without changing the existing gate policy", () => {
  const config = {
    minimumVersion: "4.0.1",
    audit: { gate: "new-only", gateTestFiles: true },
    health: { ignore: ["cmd/server/testdata/fixtures/parser/**"] },
    rules: {
      "high-cognitive-complexity": "error",
      "high-crap-score": "error",
      "high-cyclomatic-complexity": "error",
      "policy-violation": "off",
    },
  };
  assert.deepEqual(createLegacyFallowConfig(config), {
    minimumVersion: "3.33.1",
    audit: { gate: "new-only" },
    health: { ignore: ["cmd/server/testdata/fixtures/parser/**"] },
    rules: { "policy-violation": "off" },
  });
});

test("validates the coexisting v3 health report and its gate exit", () => {
  assert.equal(validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport()),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }).version, "3.59.1");
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport({ complexity: undefined })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }));
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport({ verdict: "fail" })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }));
  assert.throws(() => validateLegacyAuditReport({
    stdout: JSON.stringify(legacyReport({ gate_outcomes: { "audit-verdict": { status: "pass", enforced: true } } })),
    exitCode: 0,
    expectedBase: baseSha,
    expectedHead: headSha,
  }), /parse-error diagnostic is missing/);
});

test("distinguishes missing parse diagnostics from failed or unenforced diagnostics", () => {
  const missing = report({ gate_outcomes: { "audit-verdict": { status: "pass", enforced: true } } });
  const failed = report({
    gate_outcomes: {
      "audit-verdict": { status: "pass", enforced: true },
      "parse-error": { status: "fail", enforced: false },
    },
  });
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(missing), exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
  }), /parse-error diagnostic is missing/);
  assert.throws(() => validateAuditReport({
    stdout: JSON.stringify(failed), exitCode: 0, expectedBase: baseSha, expectedHead: headSha,
  }), /parse-error diagnostic is not enforced or did not pass/);
});

test("keeps captured v3 and v4 health gates side by side until coverage parity exists", () => {
  const fixtureDir = path.join(process.cwd(), "scripts", "test-fixtures", "fallow-health-parity");
  const readFixture = (name) => JSON.parse(readFileSync(path.join(fixtureDir, name), "utf8"));
  const v3Covered = readFixture("fallow-v3-covered.json");
  const v3Estimated = readFixture("fallow-v3-no-coverage.json");
  const v4Covered = readFixture("fallow-v4-covered.json");
  const v4Estimated = readFixture("fallow-v4-no-coverage.json");

  assert.equal(v3Covered.kind, "health");
  assert.equal(v3Covered.version, "3.59.1");
  assert.equal(v3Estimated.version, "3.59.1");
  assert.equal(v4Covered.version, "4.0.1");
  assert.equal(v4Estimated.version, "4.0.1");
  assert.equal(v3Covered.summary.coverage_model, "istanbul");
  assert.equal(v4Covered.summary.coverage_model, "istanbul");
  assert.equal(v3Estimated.summary.coverage_model, "static_estimated");
  assert.equal(v4Estimated.summary.coverage_model, "static_estimated");

  assert.equal(v3Covered.summary.istanbul_matched, 827);
  assert.equal(v4Covered.summary.istanbul_matched, 827);
  assert.equal(v3Covered.summary.istanbul_total, 884);
  assert.equal(v4Covered.summary.istanbul_total, 884);
  assert.equal(v3Covered.summary.functions_above_threshold, 0);
  assert.equal(v4Covered.summary.functions_above_threshold, 4);
  assert.equal(v3Estimated.summary.functions_above_threshold, 13);
  assert.equal(v4Estimated.summary.functions_above_threshold, 20);
  assert.equal(v3Covered.gate_outcomes["health-findings"].status, "pass");
  assert.equal(v3Estimated.gate_outcomes["health-findings"].status, "fail");
  assert.equal(v4Covered.gate_outcomes["health-findings"].status, "pass");
  assert.equal(v4Estimated.gate_outcomes["health-findings"].status, "pass");
});

test("runs both audits and writes a bounded raw report bundle", () => {
  const currentHead = execFileSync("git", ["rev-parse", "HEAD"], { encoding: "utf8" }).trim();
  const tempRoot = mkdtempSync(path.join(tmpdir(), "merm8-fallow-gate-"));
  const coverageDir = path.join(tempRoot, "coverage");
  const reportDir = path.join(tempRoot, "reports");
  mkdirSync(coverageDir);
  writeFileSync(path.join(coverageDir, "coverage.json"), JSON.stringify({ result: [] }));

  const makeRawReport = (verdict, attribution) => JSON.stringify(report({
    verdict,
    base_ref: currentHead,
    head_sha: currentHead.slice(0, 12),
    attribution: v4Attribution(attribution),
    gate_outcomes: {
      "audit-verdict": { status: verdict, enforced: true },
      "parse-error": { status: "pass", enforced: true },
    },
  }));
  const auditOutputs = [
    { stdout: JSON.stringify(legacyReport({
      verdict: "fail",
      base_ref: currentHead,
      head_sha: currentHead.slice(0, 12),
      attribution: v3Attribution({ dead_code_introduced: 2, complexity_worsened: 3 }),
      gate_outcomes: {
        "audit-verdict": { status: "fail", enforced: true },
        "parse-error": { status: "pass", enforced: true },
      },
    })), stderr: "x".repeat(60 * 1024), status: 1 },
    { stdout: makeRawReport("fail", { complexity_introduced: 1, complexity_worsened: 4 }), stderr: "y".repeat(60 * 1024), status: 1 },
    { stdout: makeRawReport("pass", { dead_code_inherited: 6 }), stderr: "z".repeat(60 * 1024), status: 0 },
  ];
  const auditArgs = [];
  const auditEnvs = [];
  const logLines = [];
  const spawn = (command, args, options) => {
    if (command === "git") {
      const stdout = execFileSync("git", args, { cwd: options.cwd, encoding: "utf8" });
      return { status: 0, stdout, stderr: "" };
    }
    if (args[0] === "--version") {
      if (command.includes("fallow-v3-compat")) {
        return { status: 0, stdout: "fallow 3.59.1\nverified: yes; fallow 3.59.1 signed\n", stderr: "" };
      }
      return { status: 0, stdout: "fallow 4.0.1\nverified: yes; fallow 4.0.1 signed\n", stderr: "" };
    }
    auditArgs.push(args);
    auditEnvs.push(options.env);
    if (args.includes("--config")) {
      const configPath = args[args.indexOf("--config") + 1];
      const legacyConfig = JSON.parse(readFileSync(configPath, "utf8"));
      assert.equal(legacyConfig.minimumVersion, "3.33.1");
      assert.deepEqual(legacyConfig.health.ignore, ["cmd/server/testdata/fixtures/parser/**"]);
    }
    return auditOutputs[auditArgs.length - 1];
  };

  try {
    const exitCode = main({
      FALLOW_BASE_SHA: currentHead,
      FALLOW_HEAD_SHA: currentHead,
      FALLOW_REPORT_DIR: reportDir,
      COVERAGE_DIR: coverageDir,
      NODE_V8_COVERAGE: coverageDir,
    }, { cwd: process.cwd(), spawn, log: (line) => logLines.push(line) });
    assert.equal(exitCode, 1);
    assert.equal(auditArgs.length, 3);
    assert.ok(auditArgs[0].includes("--config"));
    assert.ok(auditArgs[0].includes("--coverage"));
    assert.ok(auditArgs[1].includes("--coverage"));
    assert.ok(!auditArgs[2].includes("--coverage"));
    assert.equal(auditEnvs[2].NODE_V8_COVERAGE, undefined);

    const manifest = JSON.parse(readFileSync(path.join(reportDir, "manifest.json"), "utf8"));
    assert.equal(manifest.kind, "merm8-fallow-audit-bundle");
    assert.equal(manifest.reports.length, 3);
    assert.equal(manifest.reports[0].tool_version, "3.59.1");
    assert.equal(manifest.reports[0].verdict, "fail");
    assert.equal(manifest.reports[0].stderr_file, "legacy-covered.stderr.txt");
    assert.equal(manifest.reports[0].stderr_bytes, 60 * 1024);
    assert.equal(manifest.reports[0].attribution.dead_code_introduced, 2);
    assert.equal(manifest.reports[0].attribution.complexity_worsened, 3);
    assert.equal(manifest.reports[1].attribution.complexity_introduced, 1);
    assert.equal(manifest.reports[1].attribution.complexity_worsened, 4);
    assert.equal(manifest.reports[2].attribution.dead_code_inherited, 6);
    assert.match(logLines[0], /"attribution":\{"gate":"new-only","dead_code_introduced":2/);
    assert.match(logLines[1], /"attribution":\{"gate":"new-only","dead_code_introduced":0/);
    assert.equal(
      readFileSync(path.join(reportDir, manifest.reports[0].stderr_file), "utf8"),
      "x".repeat(60 * 1024),
    );
    assert.equal(JSON.parse(readFileSync(path.join(reportDir, "legacy-covered.json"), "utf8")).version, "3.59.1");
    assert.equal(JSON.parse(readFileSync(path.join(reportDir, "covered.json"), "utf8")).verdict, "fail");
    assert.equal(JSON.parse(readFileSync(path.join(reportDir, "hosted-no-coverage.json"), "utf8")).verdict, "pass");
  } finally {
    rmSync(tempRoot, { recursive: true, force: true });
  }
});
