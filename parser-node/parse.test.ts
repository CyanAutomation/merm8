import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { dirname } from "node:path";
import { fileURLToPath } from "node:url";

import { extractAST } from "./ast-extract.ts";
import type { RawRecord } from "./ast-types.ts";
import { withWorkerTimeout } from "./parse.ts";

const parserScript = fileURLToPath(new URL("./parse.ts", import.meta.url));
const v12Baseline = JSON.parse(
  readFileSync(new URL("./test-fixtures/mermaid-v12-baseline.json", import.meta.url), "utf8"),
) as Array<{ name: string; source: string; expected: unknown }>;

function runParser(args: string[], input: string) {
  return spawnSync(process.execPath, ["--experimental-strip-types", parserScript, ...args], {
    cwd: dirname(parserScript),
    encoding: "utf8",
    input,
    timeout: 15_000,
  });
}

function parseThroughCli(source: string) {
  const result = runParser(
    ["--worker"],
    `${JSON.stringify({ id: "test", code: source, timeout_ms: 10_000 })}\n`,
  );
  assert.equal(result.status, 0, result.stderr);
  const envelope = JSON.parse(result.stdout) as { result: {
    valid: boolean;
    diagram_type?: string;
    error?: { message: string; line: number; column: number };
    ast?: {
      type: string;
      direction: string;
      nodes: Array<{ id: string; label: string; line?: number; column?: number }>;
      edges: Array<{ from: string; to: string; type: string; label?: string; line?: number; column?: number }>;
      subgraphs: Array<{ id: string; label: string; nodes: string[] }>;
      suppressions: Array<{ ruleId: string; scope: string; line: number; targetLine: number }>;
      startStates?: string[];
    };
  } };
  return envelope.result;
}

function parseDocument(children: RawRecord[]): RawRecord {
  return { ast: { id: "doc", type: "Document", children } };
}

function sourceRange(source: string, text: string, occurrence = 0): { start: number; end: number } {
  let start = -1;
  let from = 0;
  for (let index = 0; index <= occurrence; index++) {
    start = source.indexOf(text, from);
    assert.notEqual(start, -1, `could not locate ${JSON.stringify(text)} in source`);
    from = start + text.length;
  }
  return { start, end: start + text.length };
}

function createTimerHarness() {
  let nextId = 0;
  const scheduled = new Map<number, () => void>();
  const cleared: number[] = [];

  return {
    timer: {
      setTimeout(fn: () => void, _timeoutMs: number) {
        const id = ++nextId;
        scheduled.set(id, fn);
        return id;
      },
      clearTimeout(id: ReturnType<typeof setTimeout> | number) {
        const numericId = typeof id === "number" ? id : Number(id);
        cleared.push(numericId);
        scheduled.delete(numericId);
      },
    },
    getCleared() {
      return [...cleared];
    },
    triggerTimeout(id = 1) {
      const fn = scheduled.get(id);
      if (!fn) {
        throw new Error("no timeout scheduled for id " + String(id));
      }
      fn();
    },
  };
}

function semanticSnapshot(ast: NonNullable<ReturnType<typeof parseThroughCli>["ast"]>) {
  return {
    type: ast.type,
    direction: ast.direction,
    nodes: ast.nodes.map(({ id, label }) => [id, label]),
    edges: ast.edges.map(({ from, to, type, label }) => [from, to, type, label ?? null]),
    subgraphs: ast.subgraphs.map((subgraph) => ({
      ...subgraph,
      nodes: [...subgraph.nodes].sort(),
    })),
    suppressions: ast.suppressions,
    startStates: ast.startStates ?? null,
  };
}

// @spec: PARSER-NODE-001: Settled worker requests clear their timeout timer.
test("withWorkerTimeout clears its timer when the wrapped promise settles", async () => {
  const resolvedHarness = createTimerHarness();
  const result = await withWorkerTimeout(
    Promise.resolve("ok"),
    25,
    resolvedHarness.timer,
  );
  assert.equal(result, "ok");
  assert.deepEqual(resolvedHarness.getCleared(), [1]);

  const rejectedHarness = createTimerHarness();
  const expected = new Error("boom");
  await assert.rejects(
    withWorkerTimeout(Promise.reject(expected), 25, rejectedHarness.timer),
    expected,
  );
  assert.deepEqual(rejectedHarness.getCleared(), [1]);
});

test("withWorkerTimeout keeps WORKER_TIMEOUT error code for timeout failures", async () => {
  const harness = createTimerHarness();
  let timeoutErr: (Error & { code?: string }) | undefined;

  const pending = withWorkerTimeout(
    new Promise(() => {}),
    25,
    harness.timer,
  ).catch((err: unknown) => {
    timeoutErr = err as Error & { code?: string };
    throw err;
  });

  harness.triggerTimeout(1);

  await assert.rejects(pending, (err: unknown) => {
    const timeoutError = err as Error & { code?: string };
    assert.equal(timeoutError.code, "WORKER_TIMEOUT");
    assert.equal(timeoutError.message, "worker parse timeout");
    return true;
  });
  assert.equal(timeoutErr?.code, "WORKER_TIMEOUT");
  assert.deepEqual(harness.getCleared(), []);
});

test("parser CLI extracts flowchart nodes, edge locations, direction, and suppressions", () => {
  const result = parseThroughCli("flowchart LR\n%% merm8-disable no-cycles\nA[Start] --> B[Finish]");

  assert.equal(result.valid, true);
  assert.equal(result.diagram_type, "flowchart");
  assert.equal(result.ast?.direction, "LR");
  assert.deepEqual(result.ast?.nodes.map(({ id, line, column }) => [id, line, column]), [
    ["A", 3, 1],
    ["B", 3, 14],
  ]);
  assert.deepEqual(result.ast?.edges.map(({ from, to, line, column }) => [from, to, line, column]), [
    ["A", "B", 3, 1],
  ]);
  assert.deepEqual(result.ast?.suppressions, [
    { ruleId: "no-cycles", scope: "file", line: 2, targetLine: 2 },
  ]);
});

test("v12 semantic baseline records behavior across all five supported diagram types", () => {
  for (const fixture of v12Baseline) {
    const result = parseThroughCli(fixture.source);
    assert.equal(result.valid, true, `${fixture.name} should parse on the v12 baseline`);
    assert.deepEqual(semanticSnapshot(result.ast!), fixture.expected, fixture.name);
  }
});

test("Mermaid 13 source ranges report exact locations for every supported diagram type", () => {
  const expected = new Map<string, {
    nodes: Array<[string, number | undefined, number | undefined]>;
    edges: Array<[string, string, number | undefined, number | undefined]>;
  }>([
    ["flowchart", {
      nodes: [["A", 4, 3], ["B", 4, 22], ["C", 6, 8]],
      edges: [["A", "B", 4, 3], ["B", "C", 6, 1]],
    }],
    ["sequence", {
      nodes: [["Alice", 2, 13], ["Bob", 3, 13]],
      edges: [["Alice", "Bob", 4, 1], ["Bob", "Alice", 5, 1]],
    }],
    ["class", {
      nodes: [["Base", 2, 7], ["Child", 3, 7]],
      edges: [["Child", "Base", 4, 1], ["Child", "Item", 5, 1]],
    }],
    ["er", {
      nodes: [["CUSTOMER", 2, 1], ["ORDER", 2, 17], ["ITEM", 3, 14]],
      edges: [["CUSTOMER", "ORDER", 2, 1], ["ORDER", "ITEM", 3, 1]],
    }],
    ["state", {
      nodes: [["Ready", 2, 9], ["Active", 3, 11]],
      edges: [["Ready", "Active", 3, 1]],
    }],
  ]);

  for (const fixture of v12Baseline) {
    const result = parseThroughCli(fixture.source);
    assert.equal(result.valid, true, fixture.name);
    const positions = expected.get(fixture.name)!;
    assert.deepEqual(result.ast?.nodes.map(({ id, line, column }) => [id, line, column]), positions.nodes, fixture.name);
    assert.deepEqual(result.ast?.edges.map(({ from, to, line, column }) => [from, to, line, column]), positions.edges, fixture.name);
  }
});

test("parser locations and suppressions handle CR-only line endings", () => {
  const source = "flowchart TD\r%% merm8-disable-next-line no-cycles\rA --> B\rB --> C";
  const result = parseThroughCli(source);

  assert.equal(result.valid, true);
  assert.deepEqual(result.ast?.nodes.map(({ id, line, column }) => [id, line, column]), [
    ["A", 3, 1],
    ["B", 3, 7],
    ["C", 4, 7],
  ]);
  assert.deepEqual(result.ast?.edges.map(({ from, to, line, column }) => [from, to, line, column]), [
    ["A", "B", 3, 1],
    ["B", "C", 4, 1],
  ]);
  assert.deepEqual(result.ast?.suppressions, [
    { ruleId: "no-cycles", scope: "next-line", line: 2, targetLine: 3 },
  ]);
});

test("parser CLI extracts sequence participants and messages", () => {
  const result = parseThroughCli("sequenceDiagram\nparticipant Alice\nparticipant Bob\nAlice->>Bob: Hello");

  assert.equal(result.valid, true);
  assert.equal(result.diagram_type, "sequence");
  assert.deepEqual(result.ast?.nodes.map(({ id }) => id), ["Alice", "Bob"]);
  assert.deepEqual(result.ast?.edges.map(({ from, to }) => [from, to]), [["Alice", "Bob"]]);
});

test("named class and participant locations include leading indentation", () => {
  const sequenceSource = "sequenceDiagram\n  participant r as r";
  const sequenceName = sourceRange(sequenceSource, "r as");
  const sequence = extractAST(
    parseDocument([{ type: "Participant", name: "r", nameRange: { start: sequenceName.start, end: sequenceName.start + 1 } }]),
    sequenceSource,
    "sequence",
  );
  assert.deepEqual(sequence.nodes.map(({ id, line, column }) => [id, line, column]), [
    ["r", 2, 15],
  ]);

  const classSource = "classDiagram\n   class a";
  const classNameOffset = classSource.lastIndexOf("a");
  const className = { start: classNameOffset, end: classNameOffset + 1 };
  const classDiagram = extractAST(
    parseDocument([{ type: "Class", name: "a", classId: "a", nameRange: className }]),
    classSource,
    "class",
  );
  assert.deepEqual(classDiagram.nodes.map(({ id, line, column }) => [id, line, column]), [
    ["a", 2, 10],
  ]);
});

test("parser CLI preserves class inheritance direction", () => {
  const result = parseThroughCli("classDiagram\nclass Animal\nclass Dog\nAnimal <|-- Dog");

  assert.equal(result.valid, true);
  assert.equal(result.diagram_type, "class");
  assert.deepEqual(result.ast?.nodes.map(({ id }) => id), ["Animal", "Dog"]);
  assert.deepEqual(result.ast?.edges.map(({ from, to, type }) => [from, to, type]), [
    ["Dog", "Animal", "extension"],
  ]);
});

test("parser CLI maps class composition, aggregation, dependency, inheritance, and lollipop relations", () => {
  const result = parseThroughCli([
    "classDiagram",
    "class A",
    "class B",
    "class C",
    "class D",
    "class E",
    "class F",
    "A o-- B",
    "A <|-- C",
    "A *-- D",
    "A ..> E",
    "A --o F",
  ].join("\n"));

  assert.equal(result.valid, true);
  assert.deepEqual(result.ast?.edges.map(({ from, to, type }) => [from, to, type]), [
    ["A", "B", "aggregation"],
    ["C", "A", "extension"],
    ["A", "D", "composition"],
    ["A", "E", "dependency"],
    ["A", "F", "lollipop"],
  ]);
});

test("parser CLI extracts ER relationships and state start transitions", () => {
  const er = parseThroughCli("erDiagram\nCUSTOMER ||--o{ ORDER : places");
  assert.equal(er.valid, true);
  assert.equal(er.diagram_type, "er");
  assert.deepEqual(er.ast?.nodes.map(({ id }) => id), ["CUSTOMER", "ORDER"]);
  assert.deepEqual(er.ast?.edges.map(({ from, to }) => [from, to]), [["CUSTOMER", "ORDER"]]);

  const state = parseThroughCli("stateDiagram-v2\n[*] --> Ready\nReady --> Done");
  assert.equal(state.valid, true);
  assert.equal(state.diagram_type, "state");
  assert.deepEqual(state.ast?.startStates, ["Ready"]);
  assert.deepEqual(state.ast?.edges.map(({ from, to }) => [from, to]), [["Ready", "Done"]]);
});

test("parser CLI keeps ER non-identifying semantics and nested state starts", () => {
  const er = parseThroughCli("erDiagram\nCUSTOMER ||..o{ ORDER : places");
  assert.equal(er.valid, true);
  assert.deepEqual(er.ast?.edges.map(({ from, to, type, label }) => [from, to, type, label]), [
    ["CUSTOMER", "ORDER", "non-identifying", "places"],
  ]);

  const state = parseThroughCli([
    "stateDiagram-v2",
    "[*] --> Ready",
    "state Ready {",
    "  [*] --> Active",
    "  Active --> Done",
    "}",
    "Done --> [*]",
  ].join("\n"));
  assert.equal(state.valid, true);
  assert.deepEqual(state.ast?.startStates, ["Ready", "Active"]);
  assert.deepEqual(state.ast?.nodes.map(({ id }) => id), ["Ready", "Active", "Done"]);
});

test("Mermaid 13 AST adapter maps all five supported diagram semantics", () => {
  const flowSource = "flowchart LR\n%% merm8-disable no-cycles\nsubgraph group[Group]\nA[Start] --> B[Finish]\nend";
  const sequenceSource = "sequenceDiagram\nparticipant Alice\nparticipant Bob\nAlice->>Bob: Hello";
  const classSource = "classDiagram\nclass Animal\nclass Dog\nAnimal <|-- Dog";
  const erSource = "erDiagram\nCUSTOMER ||..o{ ORDER : places";
  const stateSource = "stateDiagram-v2\n[*] --> Ready\nReady --> Done\nDone --> [*]";
  const flowchart = extractAST(parseDocument([
    { type: "Header", direction: "LR" },
    { type: "Subgraph", name: "group", title: { text: "Group" }, children: [
      { type: "Chain", children: [
        { type: "Node", name: "A", nameRange: sourceRange(flowSource, "A[Start]") },
        { type: "Node", name: "B", nameRange: sourceRange(flowSource, "B[Finish]") },
        { type: "Edge", from: "A", to: "B", range: sourceRange(flowSource, "A[Start] --> B[Finish]") },
      ] },
    ] },
  ]), flowSource, "flowchart");
  const sequence = extractAST(parseDocument([
    { type: "Participant", name: "Alice", nameRange: sourceRange(sequenceSource, "Alice") },
    { type: "Participant", name: "Bob", nameRange: sourceRange(sequenceSource, "Bob") },
    { type: "Message", from: "Alice", to: "Bob", arrow: "dotted", text: "Hello", range: sourceRange(sequenceSource, "Alice->>Bob: Hello") },
  ]), sequenceSource, "sequence");
  const classDiagram = extractAST(parseDocument([
    { type: "Class", name: "Animal", classId: "Animal", nameRange: sourceRange(classSource, "Animal") },
    { type: "Class", name: "Dog", classId: "Dog", nameRange: sourceRange(classSource, "Dog") },
    { type: "Relation", children: [
      { type: "ClassRef", name: "Animal", classId: "Animal" },
      { type: "ClassRef", name: "Dog", classId: "Dog" },
    ], arrowRange: sourceRange(classSource, "<|--"), range: sourceRange(classSource, "Animal <|-- Dog") },
  ]), classSource, "class");
  const er = extractAST(parseDocument([
    { type: "Relationship", from: "CUSTOMER", to: "ORDER", label: "places", relRange: sourceRange(erSource, "||..o{"), range: sourceRange(erSource, "CUSTOMER ||..o{ ORDER : places"), children: [
      { type: "Entity", name: "CUSTOMER", nameRange: sourceRange(erSource, "CUSTOMER") },
      { type: "Entity", name: "ORDER", nameRange: sourceRange(erSource, "ORDER") },
    ] },
  ]), erSource, "er");
  const state = extractAST(parseDocument([
    { type: "Transition", from: "[*]", to: "Ready", range: sourceRange(stateSource, "[*] --> Ready") },
    { type: "Transition", from: "Ready", to: "Done", label: "finish", range: sourceRange(stateSource, "Ready --> Done") },
    { type: "Transition", from: "Done", to: "[*]", range: sourceRange(stateSource, "Done --> [*]") },
  ]), stateSource, "state");

  assert.equal(flowchart.direction, "LR");
  assert.deepEqual(flowchart.nodes.map(({ id, label }) => [id, label]), [["A", ""], ["B", ""]]);
  assert.deepEqual(flowchart.subgraphs, [{ id: "group", label: "Group", nodes: ["A", "B"] }]);
  assert.deepEqual(flowchart.suppressions, [{ ruleId: "no-cycles", scope: "file", line: 2, targetLine: 2 }]);

  assert.deepEqual(sequence.edges.map(({ from, to, type, label }) => [from, to, type, label]), [["Alice", "Bob", "dotted", "Hello"]]);
  assert.deepEqual(classDiagram.edges.map(({ from, to, type }) => [from, to, type]), [["Dog", "Animal", "extension"]]);
  assert.deepEqual(er.edges.map(({ from, to, type, label }) => [from, to, type, label]), [["CUSTOMER", "ORDER", "non-identifying", "places"]]);
  assert.deepEqual(state.startStates, ["Ready"]);
  assert.deepEqual(state.edges.map(({ from, to }) => [from, to]), [["Ready", "Done"]]);
  assert.deepEqual(state.nodes.map(({ id }) => id), ["Ready", "Done"]);
});

test("parser CLI keeps syntax-error details and targeted hints", () => {
  const result = parseThroughCli("flowchart TD\nA -> B");

  assert.equal(result.valid, false);
  assert.equal(result.ast, undefined);
  assert.equal(result.error?.line, 2);
  assert.equal(result.error?.column, 3);
  assert.match(result.error?.message ?? "", /Use "-->" for connections, not "->"/);
});

test("Mermaid 13 diagnostics preserve UTF-16 line and column locations", () => {
  const result = parseThroughCli('flowchart TD\nA["😀"] -> B');

  assert.equal(result.valid, false);
  assert.equal(result.error?.line, 2);
  assert.equal(result.error?.column, 9);
});

test("unsupported types and missing AST data fail explicitly instead of returning empty success", () => {
  const unsupported = parseThroughCli('pie\ntitle sample\n"A": 1');
  assert.equal(unsupported.valid, false);
  assert.match(unsupported.error?.message ?? "", /unsupported Mermaid diagram type: pie/);

  for (const diagramType of ["flowchart", "sequence", "class", "er", "state"] as const) {
    assert.throws(
      () => extractAST({ ast: null }, "diagram", diagramType),
      /did not contain a Document AST/,
      diagramType,
    );
  }
});

test("Mermaid 13 adapter rejects AST nesting beyond its traversal bound", () => {
  let nested: RawRecord = { type: "Leaf" };
  for (let depth = 0; depth < 201; depth++) {
    nested = { type: "Nested", children: [nested] };
  }

  assert.throws(
    () => extractAST(parseDocument([nested]), "flowchart TD", "flowchart"),
    /AST exceeds maximum nesting depth/,
  );
});

test("Mermaid 13 adapter rejects state transitions missing either endpoint", () => {
  for (const transition of [
    { type: "Transition", from: "Ready" },
    { type: "Transition", from: " ", to: "Ready" },
  ]) {
    assert.throws(
      () => extractAST(parseDocument([transition]), "stateDiagram-v2", "state"),
      /Transition AST node is missing an endpoint/,
    );
  }
});

test("parser CLI returns targeted hints for Graphviz syntax and tabs", () => {
  const result = parseThroughCli("digraph G {\n\tA -> B\n}");

  assert.equal(result.valid, false);
  assert.match(result.error?.message ?? "", /This looks like Graphviz syntax/);
  assert.match(result.error?.message ?? "", /Replace tabs with spaces/);
  assert.match(result.error?.message ?? "", /Use "-->" for connections in Mermaid flowcharts/);
});

test("parser CLI supports one-shot and version-info modes", () => {
  const oneShot = runParser([], "flowchart TD\nA --> B\n");
  assert.equal(oneShot.status, 0, oneShot.stderr);
  const parsed = JSON.parse(oneShot.stdout) as { valid: boolean; diagram_type?: string };
  assert.equal(parsed.valid, true);
  assert.equal(parsed.diagram_type, "flowchart");

  const version = runParser(["--version-info"], "");
  assert.equal(version.status, 0, version.stderr);
  const versionInfo = JSON.parse(version.stdout) as { parser_version?: string; mermaid_version?: string };
  assert.ok(versionInfo.parser_version);
  assert.equal(versionInfo.mermaid_version, "13.0.0");
});

test("flowchart extraction adds edge nodes when Mermaid omits explicit node records", () => {
  const result = extractAST(parseDocument([
    { type: "Header", direction: "LR" },
    { type: "Edge", from: "A", to: "B" },
    { type: "Edge", from: "B", to: "C" },
  ]), "flowchart LR\nA --> B\nB --> C", "flowchart");

  assert.deepEqual(result.nodes.map(({ id }) => id), ["A", "B", "C"]);
});

test("sequence extraction includes actors mentioned only in messages", () => {
  const source = "sequenceDiagram\nAlice->>Bob: Hello";
  const messageRange = sourceRange(source, "Alice->>Bob: Hello");
  const result = extractAST(parseDocument([{
    type: "Message", from: "Alice", to: "Bob", arrow: "solid", text: "Hello", range: messageRange,
    children: [
      { type: "ParticipantRef", name: "Alice", range: sourceRange(source, "Alice->>") },
      { type: "ParticipantRef", name: "Bob", range: sourceRange(source, "Bob") },
    ],
  }]), source, "sequence");

  assert.deepEqual(result.nodes.map(({ id, label }) => [id, label]), [
    ["Alice", ""],
    ["Bob", ""],
  ]);
});

test("class extraction maps Mermaid relation syntax and preserves inheritance direction", () => {
  const operators = ["o--", "<|--", "*--", "..>", "--o", "---"];
  const source = `classDiagram\n${operators.map((operator, index) => `Base${index} ${operator} Child${index}`).join("\n")}`;
  const children = operators.map((operator, index) => {
    const line = `Base${index} ${operator} Child${index}`;
    return { type: "Relation", children: [
      { type: "ClassRef", name: `Base${index}`, classId: `Base${index}` },
      { type: "ClassRef", name: `Child${index}`, classId: `Child${index}` },
    ], arrowRange: sourceRange(source, operator), range: sourceRange(source, line) };
  });
  const result = extractAST(parseDocument(children), source, "class");

  assert.deepEqual(result.edges.map(({ from, to, type }) => [from, to, type]), [
    ["Base0", "Child0", "aggregation"],
    ["Child1", "Base1", "extension"],
    ["Base2", "Child2", "composition"],
    ["Base3", "Child3", "dependency"],
    ["Base4", "Child4", "lollipop"],
    ["Base5", "Child5", "dependency"],
  ]);
});

test("state extraction filters synthetic transitions and records valid starts", () => {
  const transitions = [
    { from: "[*]", to: "[*]" },
    { from: "[*]", to: "Ready" },
    { from: "Ready", to: "[*]" },
    { from: "root_end", to: "Ready" },
    { from: "Ready", to: "root_start" },
    { from: "Ready", to: "Done", label: "finish" },
  ].map((transition) => ({ type: "Transition", ...transition }));
  const result = extractAST(parseDocument(transitions), "stateDiagram-v2\n[*] --> Ready\nReady --> Done", "state");

  assert.deepEqual(result.startStates, ["Ready"]);
  assert.deepEqual(result.edges.map(({ from, to, label }) => [from, to, label]), [
    ["Ready", "Done", "finish"],
  ]);
});
