import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  mkdtempSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import path from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";

export const EXPECTED_FALLOW_VERSION = "4.0.1";
export const EXPECTED_LEGACY_FALLOW_VERSION = "3.59.1";
export const MAX_REPORT_BYTES = 4 * 1024 * 1024;
export const MAX_REPORTS_BYTES = 12 * 1024 * 1024;
export const MAX_ARTIFACT_BYTES = 13 * 1024 * 1024;
const MAX_STDERR_BYTES = 64 * 1024;
const FULL_COMMIT_SHA = /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/;
const AUDIT_SECTIONS = ["dead_code", "architecture", "duplication", "health"];

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function requireFullSha(value, name) {
  if (typeof value !== "string" || !FULL_COMMIT_SHA.test(value)) {
    throw new Error(`${name} must be a full 40- or 64-character commit SHA`);
  }
}

export function validateFallowVersion(stdout, expectedVersion = EXPECTED_FALLOW_VERSION) {
  if (typeof stdout !== "string") throw new Error("Fallow version output is missing");
  const lines = stdout.trim().split(/\r?\n/);
  if (lines[0] !== `fallow ${expectedVersion}` || !/\bverified:\s*yes\b/i.test(stdout)) {
    throw new Error(`Expected signed Fallow ${expectedVersion}; received ${stdout.trim() || "no output"}`);
  }
  return expectedVersion;
}

export function validateAuditRefs({
  baseSha,
  headSha,
  resolvedBaseSha,
  resolvedHeadSha,
  checkedOutHeadSha,
  mergeBases,
}) {
  requireFullSha(baseSha, "PR base SHA");
  requireFullSha(headSha, "PR head SHA");
  if (resolvedBaseSha !== baseSha) throw new Error("PR base SHA did not resolve to the exact commit");
  if (resolvedHeadSha !== headSha) throw new Error("PR head SHA did not resolve to the exact commit");
  if (checkedOutHeadSha !== headSha) throw new Error("checkout is not at the exact PR head commit");

  const candidates = String(mergeBases ?? "").trim().split(/\s+/).filter(Boolean);
  if (candidates.length !== 1) throw new Error(`Expected one merge base, received ${candidates.length}`);
  const [mergeBase] = candidates;
  requireFullSha(mergeBase, "merge base");
  if (mergeBase.length !== baseSha.length) throw new Error("merge base uses a different Git object format");
  return mergeBase;
}

export function buildFallowArgs({ base, coverageDir }) {
  requireFullSha(base, "audit base");
  const args = [
    "audit",
    "--format",
    "json",
    "--quiet",
    "--gate",
    "new-only",
    "--fail-on-parse-error",
    "--base",
    base,
  ];
  if (coverageDir !== undefined) {
    if (typeof coverageDir !== "string" || coverageDir.length === 0) {
      throw new Error("coverage directory must be a non-empty path");
    }
    args.push("--coverage", coverageDir);
  }
  return args;
}

function parseAuditJson(stdout, maxBytes) {
  if (typeof stdout !== "string" || stdout.trim().length === 0) {
    throw new Error("Fallow did not return a JSON report");
  }
  if (Buffer.byteLength(stdout, "utf8") > maxBytes) {
    throw new Error(`Fallow report exceeds the ${maxBytes}-byte limit`);
  }

  let report;
  try {
    report = JSON.parse(stdout);
  } catch {
    throw new Error("Fallow returned malformed JSON");
  }
  if (!isRecord(report)) throw new Error("Fallow report must be a JSON object");
  return report;
}

function validateAuditIdentity(report, expectedBase, expectedHead, expectedVersion, cwd, spawn) {
  if (report.error === true) throw new Error(`Fallow reported an error: ${report.message ?? "unknown error"}`);
  if (report.kind !== "audit" || report.command !== "audit") {
    throw new Error("Fallow report does not describe an audit command");
  }
  if (report.protocol_version !== 1 || report.schema_version !== 1) {
    throw new Error("Fallow audit protocol or schema version is unsupported");
  }
  if (report.version !== expectedVersion) throw new Error("Fallow report version does not match the installed CLI");
  if (report.base_ref !== expectedBase) throw new Error("Fallow report base does not match the validated merge base");
  validateReportHead(report, expectedHead, "Fallow report", cwd, spawn);
}

function validateReportHead(report, expectedHead, label, cwd, spawn) {
  if (
    typeof report.head_sha !== "string" ||
    report.head_sha.length < 7 ||
    !/^[a-f0-9]+$/.test(report.head_sha) ||
    report.head_sha.length > expectedHead.length ||
    !expectedHead.startsWith(report.head_sha)
  ) {
    throw new Error(`${label} head does not match the exact checked-out commit`);
  }
  const resolvedHead = gitOutput(
    ["rev-parse", "--verify", "--end-of-options", `${report.head_sha}^{commit}`],
    cwd,
    spawn,
  );
  if (resolvedHead !== expectedHead) {
    throw new Error(`${label} head does not resolve uniquely to the exact checked-out commit`);
  }
}

function validateCount(value, name) {
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new Error(`Fallow report is missing a valid ${name} count`);
  }
}

function validateOptionalBoolean(record, field, name) {
  if (Object.hasOwn(record, field) && typeof record[field] !== "boolean") {
    throw new Error(`Fallow report has a malformed optional ${name} field`);
  }
}

function validateOptionalCount(record, field, name, { nullable = false } = {}) {
  if (!Object.hasOwn(record, field)) return;
  if (nullable && record[field] === null) return;
  validateCount(record[field], `optional ${name}`);
}

function validateByRuleCounts(byRule) {
  if (!isRecord(byRule)) throw new Error("Fallow report is missing its rule count summary");
  for (const [rule, count] of Object.entries(byRule)) validateCount(count, `rule ${rule}`);
}

function validateOptionalSummaryFields(summary) {
  validateOptionalBoolean(summary, "dead_code_skipped", "dead-code skipped");
  validateOptionalBoolean(summary, "complexity_skipped", "complexity skipped");
  validateOptionalBoolean(summary, "duplication_skipped", "duplication skipped");
  validateOptionalCount(summary, "max_cyclomatic", "maximum cyclomatic complexity", { nullable: true });
}

const COMMON_ATTRIBUTION_COUNT_FIELDS = [
  "dead_code_introduced",
  "dead_code_inherited",
  "complexity_introduced",
  "complexity_inherited",
  "duplication_introduced",
  "duplication_inherited",
  "styling_introduced",
  "styling_inherited",
  "duplication_demoted",
  "diff_risk_introduced",
];
const V4_ATTRIBUTION_COUNT_FIELDS = [
  "invalid_suppression_marker_introduced",
  "invalid_suppression_marker_inherited",
  "invalid_threshold_override_introduced",
  "invalid_threshold_override_inherited",
];
const SUPPORTED_ATTRIBUTION_GATES = new Set(["new-only", "all"]);
const SUPPORTED_WORSENED_MODES = new Set(["warn", "error", "off"]);

function validateAttributionGate(attribution) {
  if (!SUPPORTED_ATTRIBUTION_GATES.has(attribution.gate)) {
    throw new Error("Fallow report has an unsupported attribution gate");
  }
  if (attribution.gate !== "new-only") throw new Error("Fallow attribution does not match the new-only audit gate");
}

function validateAttributionCounts(attribution, legacy) {
  const requiredFields = legacy
    ? COMMON_ATTRIBUTION_COUNT_FIELDS
    : [...COMMON_ATTRIBUTION_COUNT_FIELDS, ...V4_ATTRIBUTION_COUNT_FIELDS];
  for (const field of requiredFields) validateCount(attribution[field], `attribution ${field}`);
}

function validateOptionalAttributionFields(attribution) {
  validateOptionalCount(attribution, "complexity_worsened", "attribution complexity worsened");
  if (Object.hasOwn(attribution, "worsened") && !SUPPORTED_WORSENED_MODES.has(attribution.worsened)) {
    throw new Error("Fallow report has a malformed optional attribution worsened field");
  }
  if (
    Object.hasOwn(attribution, "worsened_diagnostic") &&
    attribution.worsened_diagnostic !== null &&
    typeof attribution.worsened_diagnostic !== "string"
  ) {
    throw new Error("Fallow report has a malformed optional attribution diagnostic field");
  }
}

function validateAttribution(report, legacy = false) {
  const attribution = report.attribution;
  if (!isRecord(attribution)) throw new Error("Fallow report is missing its attribution summary");
  validateAttributionGate(attribution);
  validateAttributionCounts(attribution, legacy);
  validateOptionalAttributionFields(attribution);
  return attribution;
}

function validateAuditCounts(report) {
  if (!Number.isSafeInteger(report.changed_files_count) || report.changed_files_count < 0) {
    throw new Error("Fallow report is missing a valid changed file count");
  }
  if (!isRecord(report.summary)) {
    throw new Error("Fallow report is missing its rule count summary");
  }
  validateCount(report.summary.dead_code_findings, "dead-code findings");
  if (typeof report.summary.dead_code_has_errors !== "boolean") {
    throw new Error("Fallow report is missing its dead-code error summary");
  }
  validateCount(report.summary.complexity_findings, "complexity findings");
  validateCount(report.summary.duplication_clone_groups, "duplication clone groups");
  validateCount(report.summary.invalid_suppression_marker_findings, "invalid suppression marker findings");
  validateCount(report.summary.invalid_threshold_override_findings, "invalid threshold override findings");
  validateCount(report.summary.total_findings, "total findings");
  validateByRuleCounts(report.summary.by_rule);
  validateOptionalSummaryFields(report.summary);
  validateAttribution(report);
  if (!["pass", "warn", "fail"].includes(report.verdict)) {
    throw new Error("Fallow report is missing a supported verdict");
  }
}

function validateEnforcedOutcome(report, gateName, expectedStatus, missingMessage, mismatchMessage) {
  const outcome = report.gate_outcomes?.[gateName];
  if (!isRecord(report.gate_outcomes) || !isRecord(outcome)) throw new Error(missingMessage);
  if (outcome.status !== expectedStatus || outcome.enforced !== true) throw new Error(mismatchMessage);
}

function validateAuditOutcomes(report, exitCode) {
  validateEnforcedOutcome(
    report,
    "audit-verdict",
    report.verdict,
    "Fallow report is missing the enforced audit verdict diagnostic",
    "Fallow's structured audit gate does not agree with its verdict",
  );
  validateEnforcedOutcome(
    report,
    "parse-error",
    "pass",
    "Fallow's enforced parse-error diagnostic is missing",
    "Fallow's enforced parse-error diagnostic is not enforced or did not pass",
  );
  if (report.exit_code !== undefined && report.exit_code !== exitCode) {
    throw new Error("Fallow's reported exit code does not match the process exit code");
  }
  const expectedExit = report.verdict === "fail" ? 1 : 0;
  if (exitCode !== expectedExit) {
    throw new Error(`Fallow exit ${exitCode} disagrees with its ${report.verdict} verdict`);
  }
}

function isErrorDiagnostic(diagnostic) {
  if (!isRecord(diagnostic)) throw new Error("Fallow returned a malformed workspace diagnostic");
  validateWorkspaceDiagnosticShape(diagnostic);
  const code = diagnostic.code ?? diagnostic.kind ?? diagnostic.name;
  const severity = String(diagnostic.severity ?? diagnostic.level ?? "").toLowerCase();
  return hasDegradingMarker(diagnostic, code) || severity === "error";
}

function validateWorkspaceDiagnosticShape(diagnostic) {
  if (typeof diagnostic.kind !== "string" || typeof diagnostic.path !== "string" || typeof diagnostic.message !== "string") {
    throw new Error("Fallow returned a malformed workspace diagnostic");
  }
  if (Object.hasOwn(diagnostic, "degrades_analysis") && typeof diagnostic.degrades_analysis !== "boolean") {
    throw new Error("Fallow returned a malformed workspace diagnostic");
  }
}

function hasDegradingMarker(diagnostic, code) {
  return diagnostic.degrades_analysis === true ||
    code === "source-parse-degraded" ||
    code === "source-nesting-too-deep";
}

function validateWorkspaceDiagnostics(report) {
  const diagnostics = report.workspace_diagnostics;
  if (diagnostics === undefined) return;
  if (!Array.isArray(diagnostics)) throw new Error("Fallow workspace diagnostics are malformed");
  if (diagnostics.some(isErrorDiagnostic)) throw new Error("Fallow reported a parse or workspace error diagnostic");
}

function validateSkippedDiagnostics(report) {
  if (report.skipped !== undefined && !Array.isArray(report.skipped)) {
    throw new Error("Fallow skipped-analysis diagnostics are malformed");
  }
}

function validateAuditDiagnostics(report) {
  validateWorkspaceDiagnostics(report);
  validateSkippedDiagnostics(report);
}

function validateAnalysisSections(report) {
  if (report.changed_files_count > 0) {
    if (Array.isArray(report.skipped) && report.skipped.length > 0) {
      throw new Error(`Fallow returned a partial report; skipped ${report.skipped.join(", ")}`);
    }
    for (const sectionName of AUDIT_SECTIONS) {
      const section = report[sectionName];
      if (
        !isRecord(section) ||
        section.schema_version !== 1 ||
        !isRecord(section.summary) ||
        !Array.isArray(section.findings)
      ) {
        throw new Error(`Fallow audit report is missing a complete ${sectionName} section`);
      }
    }
  }
}

export function validateAuditReport({
  stdout,
  exitCode,
  expectedBase,
  expectedHead,
  expectedVersion = EXPECTED_FALLOW_VERSION,
  maxBytes = MAX_REPORT_BYTES,
  cwd = process.cwd(),
  spawn = spawnSync,
}) {
  requireFullSha(expectedBase, "expected audit base");
  requireFullSha(expectedHead, "expected audit head");
  const report = parseAuditJson(stdout, maxBytes);
  validateAuditIdentity(report, expectedBase, expectedHead, expectedVersion, cwd, spawn);
  validateAuditCounts(report);
  validateAuditOutcomes(report, exitCode);
  validateAuditDiagnostics(report);
  validateAnalysisSections(report);
  return report;
}

export function createLegacyFallowConfig(config) {
  if (!isRecord(config) || config.minimumVersion !== EXPECTED_FALLOW_VERSION) {
    throw new Error(`legacy Fallow config must originate from minimumVersion ${EXPECTED_FALLOW_VERSION}`);
  }
  const legacyConfig = JSON.parse(JSON.stringify(config));
  legacyConfig.minimumVersion = "3.33.1";
  delete legacyConfig.audit?.gateTestFiles;
  delete legacyConfig.rules?.["high-cognitive-complexity"];
  delete legacyConfig.rules?.["high-crap-score"];
  delete legacyConfig.rules?.["high-cyclomatic-complexity"];
  return legacyConfig;
}

function validateLegacyAuditIdentity(report, expectedBase, expectedHead, cwd, spawn) {
  if (report.kind !== "audit" || report.command !== "audit") {
    throw new Error("legacy Fallow report does not describe an audit command");
  }
  if (report.version !== EXPECTED_LEGACY_FALLOW_VERSION || !Number.isSafeInteger(report.schema_version)) {
    throw new Error("legacy Fallow report version or schema is unsupported");
  }
  if (report.base_ref !== expectedBase) throw new Error("legacy Fallow report base does not match the validated merge base");
  validateReportHead(report, expectedHead, "legacy Fallow report", cwd, spawn);
}

function validateLegacyAuditCounts(report) {
  if (!Number.isSafeInteger(report.changed_files_count) || report.changed_files_count < 0) {
    throw new Error("legacy Fallow report is missing its changed file count");
  }
  if (!isRecord(report.summary) || !["pass", "warn", "fail"].includes(report.verdict)) {
    throw new Error("legacy Fallow report is missing its summary or verdict");
  }
  validateCount(report.summary.dead_code_issues, "legacy dead-code issues");
  if (typeof report.summary.dead_code_has_errors !== "boolean") {
    throw new Error("legacy Fallow report is missing its dead-code error summary");
  }
  validateCount(report.summary.complexity_findings, "legacy complexity findings");
  validateCount(report.summary.duplication_clone_groups, "legacy duplication clone groups");
  validateOptionalSummaryFields(report.summary);
  validateAttribution(report, true);
}

function validateLegacyAuditExit(report, exitCode) {
  validateEnforcedOutcome(
    report,
    "audit-verdict",
    report.verdict,
    "legacy Fallow audit gate diagnostic is missing",
    "legacy Fallow audit gate diagnostic disagrees with its verdict",
  );
  validateEnforcedOutcome(
    report,
    "parse-error",
    "pass",
    "legacy Fallow's enforced parse-error diagnostic is missing",
    "legacy Fallow's enforced parse-error diagnostic is not enforced or did not pass",
  );
  const expectedExit = report.verdict === "fail" ? 1 : 0;
  if (exitCode !== expectedExit) throw new Error("legacy Fallow exit code disagrees with its verdict");
}

function validateLegacyAuditSections(report) {
  if (report.changed_files_count === 0) return;
  if (!isRecord(report.dead_code) || !isRecord(report.duplication)) {
    throw new Error("legacy Fallow returned a partial dead-code or duplication report");
  }
  if (!isRecord(report.complexity) || !Array.isArray(report.complexity.findings)) {
    throw new Error("legacy Fallow returned a partial health report");
  }
}

export function validateLegacyAuditReport({ stdout, exitCode, expectedBase, expectedHead, cwd = process.cwd(), spawn = spawnSync }) {
  requireFullSha(expectedBase, "expected legacy audit base");
  requireFullSha(expectedHead, "expected legacy audit head");
  const report = parseAuditJson(stdout, MAX_REPORT_BYTES);
  validateLegacyAuditIdentity(report, expectedBase, expectedHead, cwd, spawn);
  validateLegacyAuditCounts(report);
  validateLegacyAuditExit(report, exitCode);
  validateAuditDiagnostics(report);
  validateLegacyAuditSections(report);
  return report;
}

function gitOutput(args, cwd, spawn = spawnSync) {
  const result = spawn("git", args, { cwd, encoding: "utf8", maxBuffer: 1024 * 1024 });
  if (result.error) throw result.error;
  if (result.status !== 0) {
    throw new Error(`git ${args.join(" ")} failed: ${(result.stderr ?? "").trim()}`);
  }
  return result.stdout.trim();
}

function resolveRefs(cwd, baseSha, headSha, spawn = spawnSync) {
  return validateAuditRefs({
    baseSha,
    headSha,
    resolvedBaseSha: gitOutput(["rev-parse", "--verify", `${baseSha}^{commit}`], cwd, spawn),
    resolvedHeadSha: gitOutput(["rev-parse", "--verify", `${headSha}^{commit}`], cwd, spawn),
    checkedOutHeadSha: gitOutput(["rev-parse", "--verify", "HEAD^{commit}"], cwd, spawn),
    mergeBases: gitOutput(["merge-base", "--all", baseSha, headSha], cwd, spawn),
  });
}

function validateCoverageDir(directory) {
  if (typeof directory !== "string" || directory.length === 0) {
    throw new Error("COVERAGE_DIR is required for the existing covered Fallow gate");
  }
  const coverageFiles = readdirSync(directory, { withFileTypes: true })
    .filter((entry) => entry.isFile() && entry.name.endsWith(".json"));
  if (coverageFiles.length === 0) {
    throw new Error("covered Fallow audit requires non-empty raw V8 coverage JSON");
  }
  for (const entry of coverageFiles) {
    let coverage;
    try {
      coverage = JSON.parse(readFileSync(path.join(directory, entry.name), "utf8"));
    } catch {
      throw new Error(`raw V8 coverage file is malformed: ${entry.name}`);
    }
    if (!isRecord(coverage) || !Array.isArray(coverage.result)) {
      throw new Error(`raw V8 coverage file is incomplete: ${entry.name}`);
    }
  }
}

function runFallow(binary, args, cwd, env, spawn = spawnSync) {
  const result = spawn(binary, args, {
    cwd,
    env,
    encoding: "utf8",
    maxBuffer: MAX_REPORT_BYTES + MAX_STDERR_BYTES + 1,
  });
  if (result.error) throw result.error;
  if (result.status === null || result.status === undefined) {
    throw new Error("Fallow did not return an exit code");
  }
  return { stdout: result.stdout ?? "", stderr: result.stderr ?? "", exitCode: result.status };
}

function writeReportBundle(directory, reports, baseSha, headSha, mergeBase) {
  const reportBytes = reports.reduce((total, item) => total + Buffer.byteLength(item.stdout, "utf8"), 0);
  const stderrBytes = reports.reduce((total, item) => total + Buffer.byteLength(item.stderr, "utf8"), 0);
  if (reportBytes > MAX_REPORTS_BYTES) throw new Error("combined Fallow reports exceed the artifact size limit");
  if (reports.some((item) => Buffer.byteLength(item.stderr, "utf8") > MAX_STDERR_BYTES)) {
    throw new Error("Fallow stderr exceeds the diagnostic artifact size limit");
  }

  mkdirSync(directory, { recursive: true });
  if (readdirSync(directory).length !== 0) {
    throw new Error("Fallow report directory must be empty to prevent stale reports from being uploaded");
  }

  const manifest = {
    kind: "merm8-fallow-audit-bundle",
    protocol_version: 1,
    fallow_version: EXPECTED_FALLOW_VERSION,
    base_sha: baseSha,
    head_sha: headSha,
    merge_base_sha: mergeBase,
    reports: reports.map(({ mode, stdout, stderr, report, exitCode }) => ({
      mode,
      tool_version: report.version,
      file: `${mode}.json`,
      bytes: Buffer.byteLength(stdout, "utf8"),
      sha256: createHash("sha256").update(stdout).digest("hex"),
      stderr_file: `${mode}.stderr.txt`,
      stderr_bytes: Buffer.byteLength(stderr, "utf8"),
      stderr_sha256: createHash("sha256").update(stderr).digest("hex"),
      exit_code: exitCode,
      verdict: report.verdict,
      changed_files_count: report.changed_files_count,
      counts_by_rule: report.summary.by_rule ?? {
        dead_code_issues: report.summary.dead_code_issues,
        complexity_findings: report.summary.complexity_findings,
        duplication_clone_groups: report.summary.duplication_clone_groups,
      },
      attribution: report.attribution,
    })),
  };
  const manifestText = `${JSON.stringify(manifest, null, 2)}\n`;
  if (Buffer.byteLength(manifestText, "utf8") > 64 * 1024) {
    throw new Error("Fallow report manifest exceeds the artifact size limit");
  }
  if (reportBytes + stderrBytes + Buffer.byteLength(manifestText, "utf8") > MAX_ARTIFACT_BYTES) {
    throw new Error("combined Fallow reports, diagnostics, and manifest exceed the artifact size limit");
  }
  for (const item of reports) {
    writeFileSync(path.join(directory, `${item.mode}.json`), item.stdout, { flag: "wx" });
    writeFileSync(path.join(directory, `${item.mode}.stderr.txt`), item.stderr, { flag: "wx" });
  }
  writeFileSync(path.join(directory, "manifest.json"), manifestText, { flag: "wx" });
  return manifest;
}

function summarize(report) {
  return {
    verdict: report.verdict,
    changed_files_count: report.changed_files_count,
    counts_by_rule: report.summary.by_rule ?? {
      dead_code_issues: report.summary.dead_code_issues,
      complexity_findings: report.summary.complexity_findings,
      duplication_clone_groups: report.summary.duplication_clone_groups,
    },
    attribution: report.attribution,
  };
}

function getAuditBinaries(root) {
  return {
    current: path.join(root, "node_modules", ".bin", "fallow"),
    legacy: path.join(root, "fallow-v3-compat", "node_modules", ".bin", "fallow"),
  };
}

function validateInstalledBinaries(binaries, root, env, spawn) {
  const checks = [
    { binary: binaries.current, expected: EXPECTED_FALLOW_VERSION, label: "installed" },
    { binary: binaries.legacy, expected: EXPECTED_LEGACY_FALLOW_VERSION, label: "compatibility" },
  ];
  for (const { binary, expected, label } of checks) {
    const result = runFallow(binary, ["--version"], root, { ...env }, spawn);
    if (result.exitCode !== 0) throw new Error(`${label} Fallow version check failed`);
    validateFallowVersion(result.stdout, expected);
  }
}

function createLegacyConfigPath(root) {
  const configDir = mkdtempSync(path.join(tmpdir(), "merm8-fallow-v3-config-"));
  const configPath = path.join(configDir, "fallowrc.json");
  const currentConfig = JSON.parse(readFileSync(path.join(root, ".fallowrc.json"), "utf8"));
  writeFileSync(configPath, `${JSON.stringify(createLegacyFallowConfig(currentConfig), null, 2)}\n`, { flag: "wx" });
  return { configDir, configPath };
}

function makeAuditEnvironment(env) {
  const childEnv = { ...env };
  delete childEnv.FALLOW_COVERAGE;
  delete childEnv.FALLOW_COVERAGE_ROOT;
  delete childEnv.NODE_V8_COVERAGE;
  return childEnv;
}

function runAuditMode({ mode, root, env, spawn, binaries, mergeBase, headSha }) {
  const legacy = mode === "legacy-covered";
  const coverageDir = legacy || mode === "covered" ? env.COVERAGE_DIR : undefined;
  const { configDir, configPath } = legacy ? createLegacyConfigPath(root) : {};
  const args = buildFallowArgs({ base: mergeBase, coverageDir });
  if (configPath) args.push("--config", configPath);
  const binary = legacy ? binaries.legacy : binaries.current;

  let result;
  try {
    result = runFallow(binary, args, root, makeAuditEnvironment(env), spawn);
  } finally {
    if (configDir) rmSync(configDir, { recursive: true, force: true });
  }
  const report = legacy
    ? validateLegacyAuditReport({ stdout: result.stdout, exitCode: result.exitCode, expectedBase: mergeBase, expectedHead: headSha, cwd: root, spawn })
    : validateAuditReport({ stdout: result.stdout, exitCode: result.exitCode, expectedBase: mergeBase, expectedHead: headSha, cwd: root, spawn });
  return { mode, ...result, report };
}

export function main(env = process.env, { cwd = process.cwd(), spawn = spawnSync, log = console.log } = {}) {
  const root = cwd;
  const baseSha = env.FALLOW_BASE_SHA;
  const headSha = env.FALLOW_HEAD_SHA;
  const reportDir = env.FALLOW_REPORT_DIR;
  if (typeof reportDir !== "string" || reportDir.length === 0 || !path.isAbsolute(reportDir)) {
    throw new Error("FALLOW_REPORT_DIR must be an absolute artifact output path");
  }

  const mergeBase = resolveRefs(root, baseSha, headSha, spawn);
  const binaries = getAuditBinaries(root);
  validateInstalledBinaries(binaries, root, env, spawn);
  validateCoverageDir(env.COVERAGE_DIR);

  const modes = ["legacy-covered", "covered", "hosted-no-coverage"];
  const captured = modes.map((mode) => runAuditMode({ mode, root, env, spawn, binaries, mergeBase, headSha }));
  for (const { mode, report } of captured) {
    log(`${mode} Fallow ${report.version} audit: ${JSON.stringify(summarize(report))}`);
  }

  const manifest = writeReportBundle(reportDir, captured, baseSha, headSha, mergeBase);
  log(`Validated raw Fallow reports: ${reportDir} (${manifest.reports.length} reports)`);
  return manifest.reports.some((item) => item.verdict === "fail") ? 1 : 0;
}

const invokedPath = process.argv[1] ? path.resolve(process.argv[1]) : "";
if (invokedPath === fileURLToPath(import.meta.url)) {
  try {
    process.exitCode = main();
  } catch (error) {
    console.error(`Fallow audit gate failed closed: ${error instanceof Error ? error.message : String(error)}`);
    process.exitCode = 2;
  }
}
