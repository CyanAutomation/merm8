import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { parse as parseYaml } from "yaml";

const repositoryRoot = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "..",
);

function readRepositoryFile(filePath: string): string {
  return readFileSync(path.join(repositoryRoot, filePath), "utf8");
}

type Workflow = {
  on?: {
    pull_request?: { branches?: string[]; paths?: string[] };
    push?: { branches?: string[]; tags?: string[] };
    workflow_dispatch?: {
      inputs?: Record<
        string,
        { description?: string; required?: boolean; type?: string; default?: string }
      >;
    };
    schedule?: Array<{ cron?: string }>;
    workflow_call?: { secrets?: Record<string, unknown> };
  };
  permissions?: Record<string, string>;
  concurrency?: {
    group?: string;
    "cancel-in-progress"?: boolean | string;
  };
  jobs?: Record<
    string,
    {
      if?: string;
      needs?: string | string[];
      permissions?: Record<string, string>;
      outputs?: Record<string, string>;
      environment?: string | { name?: string; url?: string };
      secrets?: Record<string, string>;
      steps?: Array<{
        id?: string;
        name?: string;
        run?: string;
        if?: string;
        env?: Record<string, string>;
        uses?: string;
        with?: Record<string, unknown>;
      }>;
    }
  >;
};

type DependabotConfig = {
  version?: number;
  updates?: Array<{
    "package-ecosystem"?: string;
    directory?: string;
    schedule?: { interval?: string };
  }>;
};

type PackageManifest = {
  engines?: Record<string, string>;
  devDependencies?: Record<string, string>;
};

type NpmLock = {
  packages?: Record<
    string,
    {
      version?: string;
      resolved?: string;
      integrity?: string;
      engines?: { node?: string };
      devDependencies?: Record<string, string>;
      optionalDependencies?: Record<string, string>;
    }
  >;
};

type ZizmorConfig = {
  rules?: Record<string, { ignore?: string[] }>;
};

function readWorkflow(filePath: string): Workflow {
  return parseYaml(readRepositoryFile(filePath)) as Workflow;
}

function assertLockedPlatformBinary(lockfile: NpmLock, name: string, version: string): void {
  const entry = lockfile.packages?.[`node_modules/${name}`];
  assert.equal(entry?.version, version, `${name} lock entry must be exact`);
  assert.match(entry?.resolved ?? "", new RegExp(`/${name.split("/")[1]}/-/.*-${version}\\.tgz$`));
  assert.match(entry?.integrity ?? "", /^sha512-/);
}

function assertWorkflowUsesNodeVersion(filePath: string, version: string): void {
  const setupSteps = Object.values(readWorkflow(filePath).jobs ?? {})
    .flatMap((job) => job.steps ?? [])
    .filter((step) => step.uses?.startsWith("actions/setup-node@"));

  assert.ok(setupSteps.length > 0, `${filePath} must set up Node.js`);
  assert.deepEqual(
    setupSteps.map((step) => String(step.with?.["node-version"])),
    setupSteps.map(() => version),
    `${filePath} must specify Node.js ${version}`,
  );
}

function isVersionAtLeast(version: string, minimum: readonly number[]): boolean {
  const actual = version.split(".").map(Number);
  for (let index = 0; index < minimum.length; index += 1) {
    if (actual[index] !== minimum[index]) return actual[index] > minimum[index];
  }
  return true;
}

test("integration workflow runs Go integration-tagged suites", () => {
  const workflow = readWorkflow(
    ".github/workflows/integration-contract-tests.yml",
  );
  const step = workflow.jobs?.["contract-integration"]?.steps?.find(
    (candidate) => candidate.name === "Integration-tagged Go suites",
  );
  assert.ok(step?.run, "workflow must run the integration-tagged suites");

  const args = step.run.trim().split(/\s+/);
  assert.equal(args[0], "go");
  assert.equal(args[1], "test");
  assert.ok(args.includes("-tags=integration"));
  assert.ok(args.includes("./cmd/server"));
  assert.ok(args.includes("./internal/api"));
  assert.ok(args.includes("-count=1"));
});

test("race tests run on pull requests that change Go or parser code", () => {
  const workflow = readWorkflow(".github/workflows/race-tests.yml");
  const paths = workflow.on?.pull_request?.paths;
  assert.ok(Array.isArray(paths), "race workflow must declare pull request paths");

  for (const requiredPath of [
    "**/*.go",
    "go.mod",
    "go.sum",
    "parser-node/**",
  ]) {
    assert.ok(
      paths.includes(requiredPath),
      `race workflow must run for changes matching ${requiredPath}`,
    );
  }
});

test("Dependabot updates Go and both npm dependency roots weekly", () => {
  const config = parseYaml(
    readRepositoryFile(".github/dependabot.yml"),
  ) as DependabotConfig;
  const relevantUpdates = config.updates?.filter(
    (update) =>
      update["package-ecosystem"] === "gomod" ||
      update["package-ecosystem"] === "npm",
  );
  assert.equal(config.version, 2);
  assert.deepEqual(
    relevantUpdates
      ?.map((update) => [update["package-ecosystem"], update.directory])
      .sort((left, right) =>
        `${left[0]}:${left[1]}`.localeCompare(`${right[0]}:${right[1]}`),
      ),
    [
      ["gomod", "/"],
      ["npm", "/"],
      ["npm", "/parser-node"],
    ],
  );
  for (const update of relevantUpdates ?? []) {
    assert.equal(update.schedule?.interval, "weekly");
  }
});

test("CI fetches full history for TypeScript audits", () => {
  const workflow = readWorkflow(".github/workflows/ci.yml");
  const checkout = workflow.jobs?.test?.steps?.find((step) => step.uses?.startsWith("actions/checkout@"));
  assert.equal(checkout?.with?.["fetch-depth"], 0);
  assert.equal(
    checkout?.with?.ref,
    "${{ github.event.pull_request.head.sha || github.sha }}",
  );
});

test("Fallow guidance audits the explicitly fetched PR target ref", () => {
  const guidance = readRepositoryFile("AGENTS.md");
  assert.match(guidance, /git fetch --no-tags origin "refs\/heads\/\$TARGET_BRANCH"/);
  assert.match(guidance, /git merge-base --all "\$base_sha" "\$head_sha"/);
  assert.doesNotMatch(guidance, /git merge-base HEAD origin\/main/);
});

test("CI captures V8 coverage while running Worker tests", () => {
  const steps = readWorkflow(".github/workflows/ci.yml").jobs?.test?.steps ?? [];
  const testStep = steps.find((step) => step.name === "Type-check and test Worker");
  assert.equal(testStep?.env?.NODE_V8_COVERAGE, "${{ runner.temp }}/merm8-v8coverage");
});

test("CI installs both locked Fallow versions before its audit step", () => {
  const steps = readWorkflow(".github/workflows/ci.yml").jobs?.test?.steps ?? [];
  const installStep = steps.find((step) => step.name === "Install Node dependencies");
  const auditStep = steps.find((step) => step.name === "Run strict Fallow audits");

  assert.ok(installStep, "workflow must install locked Node dependencies");
  assert.ok(auditStep, "workflow must run the strict Fallow audit wrapper");
  assert.match(installStep?.run ?? "", /npm ci/);
  assert.match(installStep?.run ?? "", /npm --prefix fallow-v3-compat ci/);
  assert.ok(
    steps.indexOf(installStep) < steps.indexOf(auditStep),
    "Fallow must run after the locked Node dependencies are installed",
  );
});

test("the npm cache key includes the isolated Fallow v3 lockfile", () => {
  const steps = readWorkflow(".github/workflows/ci.yml").jobs?.test?.steps ?? [];
  const nodeSetup = steps.find((step) => step.uses?.startsWith("actions/setup-node@"));
  assert.ok(nodeSetup, "workflow must configure npm caching");
  assert.match(
    String(nodeSetup.with?.["cache-dependency-path"]),
    /fallow-v3-compat\/package-lock\.json/,
  );
});

test("CI audits the exact PR refs with the test coverage capture", () => {
  const steps = readWorkflow(".github/workflows/ci.yml").jobs?.test?.steps ?? [];
  const auditStep = steps.find((step) => step.name === "Run strict Fallow audits");
  assert.ok(auditStep, "workflow must run the strict Fallow audit wrapper");
  const auditEnv = auditStep.env ?? {};
  assert.equal(auditStep.if, "github.event_name == 'pull_request'");
  assert.equal(auditStep.run, "node scripts/fallow-audit-gate.mjs");
  assert.equal(auditEnv.COVERAGE_DIR, "${{ runner.temp }}/merm8-v8coverage");
  assert.equal(auditEnv.FALLOW_BASE_SHA, "${{ github.event.pull_request.base.sha }}");
  assert.equal(auditEnv.FALLOW_HEAD_SHA, "${{ github.event.pull_request.head.sha }}");
  assert.equal(auditEnv.FALLOW_REPORT_DIR, "${{ runner.temp }}/fallow-reports");
});

test("CI retains raw Fallow reports for seven days and fails if they are absent", () => {
  const steps = readWorkflow(".github/workflows/ci.yml").jobs?.test?.steps ?? [];
  const auditIndex = steps.findIndex((step) => step.name === "Run strict Fallow audits");
  const artifactIndex = steps.findIndex((step) => step.name === "Upload validated Fallow reports");
  assert.ok(auditIndex >= 0, "workflow must run the strict Fallow audit wrapper");
  assert.ok(artifactIndex >= 0, "workflow must retain validated raw audit reports");
  const artifactStep = steps[artifactIndex]!;
  const artifactInputs = artifactStep.with ?? {};
  assert.equal(artifactStep.if, "always() && github.event_name == 'pull_request'");
  assert.equal(artifactInputs.path, "${{ runner.temp }}/fallow-reports");
  assert.equal(artifactInputs["retention-days"], 7);
  assert.equal(artifactInputs["if-no-files-found"], "error");
  assert.ok(auditIndex < artifactIndex, "validated reports upload after the audits");
});

test("Fallow 4.0.1 is an exact root dependency with an integrity hash", () => {
  const manifest = JSON.parse(readRepositoryFile("package.json")) as PackageManifest;
  const lockfile = JSON.parse(readRepositoryFile("package-lock.json")) as NpmLock;
  const fallowVersion = manifest.devDependencies?.fallow;
  assert.equal(fallowVersion, "4.0.1");
  assert.equal(lockfile.packages?.["node_modules/fallow"]?.version, fallowVersion);
  assert.match(lockfile.packages?.["node_modules/fallow"]?.integrity ?? "", /^sha512-/);
});

test("every Fallow 4.0.1 platform binary has an exact lock and integrity hash", () => {
  const lockfile = JSON.parse(readRepositoryFile("package-lock.json")) as NpmLock;
  const fallowVersion = "4.0.1";
  const optionalPackages = lockfile.packages?.["node_modules/fallow"]?.optionalDependencies ?? {};
  const expectedPackages = [
    "@fallow-cli/darwin-arm64",
    "@fallow-cli/darwin-x64",
    "@fallow-cli/linux-arm64-gnu",
    "@fallow-cli/linux-arm64-musl",
    "@fallow-cli/linux-x64-gnu",
    "@fallow-cli/linux-x64-musl",
    "@fallow-cli/win32-arm64-msvc",
    "@fallow-cli/win32-x64-msvc",
  ];
  assert.deepEqual(Object.keys(optionalPackages).sort(), expectedPackages);
  for (const name of expectedPackages) assertLockedPlatformBinary(lockfile, name, fallowVersion);
});

test("the existing Fallow v3.59.1 health gate stays an isolated exact dependency", () => {
  const manifest = JSON.parse(readRepositoryFile("fallow-v3-compat/package.json")) as PackageManifest;
  const lockfile = JSON.parse(readRepositoryFile("fallow-v3-compat/package-lock.json")) as NpmLock;
  assert.equal(manifest.devDependencies?.fallow, "3.59.1");
  assert.equal(lockfile.packages?.["node_modules/fallow"]?.version, "3.59.1");
  assert.match(lockfile.packages?.["node_modules/fallow"]?.integrity ?? "", /^sha512-/);
});

test("all Fallow v3.59.1 platform binaries remain exactly locked", () => {
  const lockfile = JSON.parse(readRepositoryFile("fallow-v3-compat/package-lock.json")) as NpmLock;
  const platformPackages = lockfile.packages?.["node_modules/fallow"]?.optionalDependencies ?? {};
  assert.equal(Object.keys(platformPackages).length, 8);
  for (const name of Object.keys(platformPackages)) assertLockedPlatformBinary(lockfile, name, "3.59.1");
});

test("Fallow v4 config keeps new-only severity and health exclusions unchanged", () => {
  const fallowVersion = (JSON.parse(readRepositoryFile("package.json")) as PackageManifest)
    .devDependencies?.fallow;
  const config = JSON.parse(readRepositoryFile(".fallowrc.json")) as {
    minimumVersion?: string;
    audit?: { gate?: string; gateTestFiles?: boolean };
    health?: { ignore?: string[] };
    rules?: Record<string, string>;
  };
  assert.equal(config.minimumVersion, fallowVersion);
  assert.equal(config.audit?.gate, "new-only");
  assert.equal(config.audit?.gateTestFiles, true);
  assert.deepEqual(config.health?.ignore, ["cmd/server/testdata/fixtures/parser/**"]);
  assert.equal(config.rules?.["high-cognitive-complexity"], "error");
  assert.equal(config.rules?.["high-crap-score"], "error");
  assert.equal(config.rules?.["high-cyclomatic-complexity"], "error");
  assert.equal(config.rules?.["policy-violation"], "off");
});

test("README external link workflow installs dependencies before checking links", () => {
  const workflow = readWorkflow(".github/workflows/readme-links.yml");
  const steps = workflow.jobs?.["external-links"]?.steps ?? [];
  const installStep = steps.find((step) => /\bnpm ci\b/.test(step.run ?? ""));
  const checkStep = steps.find((step) =>
    (step.run ?? "").includes("npm run check:readme-links:external"),
  );

  assert.ok(installStep, "workflow must install the locked npm dependencies");
  assert.ok(checkStep, "workflow must run the external README link checker");
  assert.ok(
    steps.indexOf(installStep) < steps.indexOf(checkStep),
    "link checking must run after npm dependencies are installed",
  );
});

test("Zizmor suppression tracks the reusable workflow reference line", () => {
  const ciLines = readRepositoryFile(".github/workflows/ci.yml").split("\n");
  const reusableWorkflowLine = ciLines.findIndex((line) =>
    line.includes("uses: ./.github/workflows/deploy-cloudflare.yml"),
  ) + 1;
  const config = parseYaml(
    readRepositoryFile(".github/zizmor.yml"),
  ) as ZizmorConfig;

  assert.ok(reusableWorkflowLine > 0, "CI must call the deploy workflow");
  assert.ok(
    config.rules?.["self-repository"]?.ignore?.includes(
      `ci.yml:${reusableWorkflowLine}`,
    ),
    "the self-repository suppression must stay on the reusable workflow reference",
  );
});

test("CI detects Worker bundle changes on main pushes", () => {
  const workflow = readWorkflow(".github/workflows/ci.yml");
  const detector = workflow.jobs?.["worker-changes"];
  const detectorStep = detector?.steps?.find((step) => step.id === "detect");

  assert.ok(detector, "CI must detect changes that affect the Worker bundle");
  assert.equal(
    detector?.if,
    "github.event_name == 'push' && github.ref == 'refs/heads/main'",
  );
  assert.equal(
    detector?.outputs?.changed,
    "${{ steps.detect.outputs.changed }}",
  );
  assert.ok(detectorStep?.run, "Worker change detection must run a diff check");
  assert.match(detectorStep?.run ?? "", /git cat-file -e/);
  assert.match(detectorStep?.run ?? "", /git diff --quiet "\$BEFORE_SHA" "\$GITHUB_SHA"/);
  assert.match(detectorStep?.run ?? "", /echo "changed=true"/);
  for (const path of [
    "worker/",
    "src/",
    "package.json",
    "package-lock.json",
    ".npmrc",
    "wrangler.toml",
    "tsconfig.json",
  ]) {
    assert.ok(
      detectorStep.run.includes(path),
      `Worker change detection must include ${path}`,
    );
  }
});

test("production deployment requires detected Worker bundle changes", () => {
  const deploy = readWorkflow(".github/workflows/ci.yml").jobs?.["deploy-production"];
  assert.ok(deploy, "CI must define production deployment");
  assert.ok(
    Array.isArray(deploy?.needs) && deploy.needs.includes("worker-changes"),
    "deployment must depend on Worker change detection",
  );
  assert.match(
    deploy?.if ?? "",
    /needs\.worker-changes\.outputs\.changed == 'true'/,
    "deployment must be skipped when Worker inputs are unchanged",
  );
});

test("main push CI runs are not coalesced before deployment", () => {
  const workflow = readWorkflow(".github/workflows/ci.yml");

  assert.match(
    workflow.concurrency?.group ?? "",
    /github\.event\.pull_request\.number \|\| github\.sha/,
    "main pushes must have per-commit concurrency groups",
  );
  assert.equal(
    workflow.concurrency?.["cancel-in-progress"],
    "${{ github.event_name == 'pull_request' }}",
    "only stale pull request runs should be cancelled",
  );
});

test("Node.js workflows use the declared runtime version", () => {
  for (const filePath of [
    ".github/workflows/ci.yml",
    ".github/workflows/deploy-cloudflare.yml",
    ".github/workflows/integration-contract-tests.yml",
    ".github/workflows/kaseki-docs.yaml",
    ".github/workflows/kaseki-dry.yaml",
    ".github/workflows/race-tests.yml",
    ".github/workflows/readme-links.yml",
  ]) assertWorkflowUsesNodeVersion(filePath, "26");
});

test("Node.js manifests, lockfiles, and .nvmrc agree on version 26", () => {
  const rootManifest = JSON.parse(readRepositoryFile("package.json")) as PackageManifest;
  const parserManifest = JSON.parse(
    readRepositoryFile("parser-node/package.json"),
  ) as PackageManifest;
  const rootLock = JSON.parse(
    readRepositoryFile("package-lock.json"),
  ) as NpmLock;
  const parserLock = JSON.parse(
    readRepositoryFile("parser-node/package-lock.json"),
  ) as NpmLock;

  assert.equal(rootManifest.engines?.node, ">=26.0.0");
  assert.equal(parserManifest.engines?.node, ">=26.0.0");
  assert.match(rootManifest.devDependencies?.["@types/node"] ?? "", /^\^26\./);
  assert.equal(
    rootLock.packages?.[""]?.engines?.node,
    rootManifest.engines?.node,
  );
  assert.equal(
    rootLock.packages?.[""]?.devDependencies?.["@types/node"],
    rootManifest.devDependencies?.["@types/node"],
  );
  assert.equal(
    parserLock.packages?.[""]?.engines?.node,
    parserManifest.engines?.node,
  );
  assert.equal(readRepositoryFile(".nvmrc").trim(), "26");
});

test("Cloudflare deployment reads credentials from the cloudflare environment", () => {
  const workflow = readWorkflow(".github/workflows/deploy-cloudflare.yml");
  const deploy = workflow.jobs?.deploy;
  const deploymentStep = deploy?.steps?.find((step) =>
    (step.run ?? "").includes("wrangler deploy"),
  );
  const environment = deploy?.environment;
  const ciWorkflow = readWorkflow(".github/workflows/ci.yml");

  assert.equal(
    typeof environment === "string" ? environment : environment?.name,
    "cloudflare",
  );
  assert.equal(
    deploymentStep?.env?.CLOUDFLARE_API_TOKEN,
    "${{ secrets.CLOUDFLARE_API_TOKEN }}",
  );
  assert.equal(
    deploymentStep?.env?.CLOUDFLARE_ACCOUNT_ID,
    "${{ vars.CLOUDFLARE_ACCOUNT_ID }}",
  );
  assert.deepEqual(workflow.on?.workflow_call?.secrets, {
    CLOUDFLARE_API_TOKEN: { required: true },
  });
  assert.deepEqual(ciWorkflow.jobs?.["deploy-production"]?.secrets, {
    CLOUDFLARE_API_TOKEN: "${{ secrets.CLOUDFLARE_API_TOKEN }}",
  });
});

test("dependency review runs on pull requests with a pinned action", () => {
  const workflow = readWorkflow(".github/workflows/dependency-review.yml");
  const steps = workflow.jobs?.["dependency-review"]?.steps ?? [];
  const review = steps.find((step) =>
    step.uses?.startsWith("actions/dependency-review-action@"),
  );

  assert.ok(workflow.on?.pull_request, "dependency review must run on pull requests");
  assert.match(review?.uses ?? "", /@[0-9a-f]{40}$/);
  assert.equal(review?.with?.["fail-on-severity"], "moderate");
  assert.equal(review?.with?.["comment-summary-in-pr"], "never");
  assert.equal(workflow.jobs?.["dependency-review"]?.permissions?.contents, "read");
  assert.equal(workflow.jobs?.["dependency-review"]?.permissions?.["pull-requests"], "read");
});

test("Go vulnerability scanning runs on PRs and a schedule with a pinned tool", () => {
  const workflow = readWorkflow(".github/workflows/govulncheck.yml");
  const steps = workflow.jobs?.govulncheck?.steps ?? [];
  const setupGo = steps.find((step) => step.uses?.startsWith("actions/setup-go@"));
  const scan = steps.find((step) =>
    (step.run ?? "").includes("golang.org/x/vuln/cmd/govulncheck@"),
  );
  assert.ok(workflow.on?.pull_request);
  assert.ok(workflow.on?.push?.branches?.includes("main"));
  assert.ok((workflow.on?.schedule?.length ?? 0) > 0);
  assert.equal(
    steps.filter((step) => step.uses?.startsWith("actions/setup-go@")).length,
    1,
  );
  assert.match(setupGo?.uses ?? "", /@[0-9a-f]{40}$/);
  assert.equal(setupGo?.with?.["go-version-file"], "go.mod");
  assert.equal(setupGo?.with?.["go-version"], undefined);
  assert.equal(setupGo?.with?.cache, false);
  assert.match(
    scan?.run ?? "",
    /go run golang\.org\/x\/vuln\/cmd\/govulncheck@v1\.9\.0 \.\/\.\.\./,
  );
});

test("Go release is manually dispatched from main with explicit release references", () => {
  const workflow = readWorkflow(".github/workflows/release-go.yml");
  const release = workflow.jobs!["build-and-release"]!;
  const dispatch = workflow.on?.workflow_dispatch;
  const inputs = dispatch?.inputs ?? {};

  assert.ok(dispatch, "release must be manually dispatched");
  assert.deepEqual(Object.keys(workflow.on ?? {}), ["workflow_dispatch"]);
  assert.deepEqual(
    [inputs.version?.required, inputs.rollback_tag?.required, inputs.rollback_tag?.default],
    [true, true, "v1.6"],
  );
  assert.equal(release.if, "github.ref == 'refs/heads/main'");
});

test("Go release workflow keeps permissions scoped to its release job", () => {
  const workflow = readWorkflow(".github/workflows/release-go.yml");
  const release = workflow.jobs!["build-and-release"]!;

  assert.deepEqual(workflow.permissions, { contents: "read" });
  assert.deepEqual(release.permissions, { contents: "write" });
  assert.deepEqual(
    Object.keys(workflow.jobs ?? {}),
    ["build-and-release"],
    "release workflow must not define a Worker deployment job",
  );
});

test("Go release workflow tests, packages, checksums, and publishes API and CLI assets", () => {
  const steps = readWorkflow(".github/workflows/release-go.yml").jobs![
    "build-and-release"
  ]!.steps!;
  const commands = steps.map((step) => step.run ?? "").join("\n");
  const testStep = steps.find((step) => step.name === "Run Go unit and integration tests");
  const releaseNotes =
    steps.find((step) => step.name === "Create release notes")?.run ?? "";

  assert.match(
    commands,
    /npm --prefix parser-node ci[\s\S]*go test \.\/\.\.\.[\s\S]*GOOS=linux[\s\S]*GOARCH[\s\S]*merm8-server[\s\S]*merm8-cli[\s\S]*sha256sum[\s\S]*ROLLBACK_TAG[\s\S]*gh release create[\s\S]*--target "\$GITHUB_SHA"/,
  );
  assert.equal(testStep?.env?.PARSER_SCRIPT, "./parser-node/parse.ts");
  assert.equal(
    testStep?.run?.split("\n")[1],
    "go test -tags=integration ./cmd/server ./internal/api -count=1 -timeout=10m",
  );
  assert.match(commands, /GET \/v1\/version/);
  assert.match(commands, /\(cd dist && sha256sum --check SHA256SUMS\)/);
  assert.doesNotMatch(
    releaseNotes,
    /`/,
    "release notes must not turn Markdown into shell substitutions",
  );
});

test("Go module version includes the standard library vulnerability fix", () => {
  const goVersionMatch = readRepositoryFile("go.mod").match(
    /^go (\d+\.\d+(?:\.\d+)?)$/m,
  );
  assert.ok(goVersionMatch, "go.mod must declare the project Go version");
  assert.ok(
    isVersionAtLeast(goVersionMatch[1], [1, 26, 12]),
    "govulncheck reports reachable standard library vulnerabilities before Go 1.26.12",
  );
});
