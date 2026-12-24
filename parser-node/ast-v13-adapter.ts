import type { DiagramType, RawRecord, SourceLocation } from "./ast-types.ts";
import { locationAtSourceOffset } from "./ast-common.ts";

const MAX_AST_NESTING_DEPTH = 200;

/**
 * Mermaid's v13 parse AST is experimental. Keep its shape in this file and
 * adapt it to the small database shape consumed by the stable Merm8 extractors.
 */
export function adaptMermaid13Parse(
  parseOutput: unknown,
  source: string,
  diagramType: DiagramType,
): RawRecord {
  const parse = asRecord(parseOutput);
  const document = asRecord(parse?.ast);
  if (document?.type !== "Document" || !Array.isArray(document.children)) {
    throw new Error("Mermaid 13 parse output did not contain a Document AST");
  }

  switch (diagramType) {
    case "flowchart":
      return adaptFlowchart(document, source);
    case "sequence":
      return adaptSequence(document, source);
    case "class":
      return adaptClass(document, source);
    case "er":
      return adaptER(document, source);
    case "state":
      return adaptState(document, source);
    default:
      throw new Error(`unsupported Mermaid diagram type for AST extraction: ${diagramType}`);
  }
}

function adaptFlowchart(document: RawRecord, source: string): RawRecord {
  const header = findFirst(document, "Header");
  const vertices: RawRecord = {};
  for (const node of findAll(document, "Node")) {
    const name = readString(node.name);
    if (!name || Object.hasOwn(vertices, name)) continue;
    // Mermaid 12's ParserAST exposed the identity but did not expose its label.
    vertices[name] = {
      text: "",
      location: locationForRange(source, node.nameRange ?? node.range),
    };
  }

  const edges = findAll(document, "Edge").map((edge) => ({
    start: readString(edge.from),
    end: readString(edge.to),
    // ParserAST consumers use this as a directed graph relation. Preserve the
    // old v12 `arrow_point` value while link styling remains a Mermaid concern.
    type: "arrow_point",
    location: locationForRange(source, edge.range),
  }));

  const subGraphs = findAll(document, "Subgraph").map((subgraph) => ({
    id: readString(subgraph.name),
    title: textValue(subgraph.title) || readString(subgraph.name),
    nodes: [...new Set(findAll(subgraph, "Node").map((node) => readString(node.name)).filter(Boolean))],
  }));

  return { direction: readString(header?.direction), vertices, edges, subGraphs };
}

function adaptSequence(document: RawRecord, source: string): RawRecord {
  const participants = findAll(document, "Participant").map((participant) => ({
    id: readString(participant.name),
    location: locationForRange(source, participant.nameRange ?? participant.range),
  }));
  const messages = findAll(document, "Message").map((message) => {
    const refs = records(message.children).filter((child) => child.type === "ParticipantRef");
    return {
      from: readString(message.from),
      to: readString(message.to),
      type: readString(message.arrow),
      message: readString(message.text),
      location: locationForRange(source, message.range),
      fromLocation: locationForRange(source, refs[0]?.range),
      toLocation: locationForRange(source, refs[1]?.range),
    };
  });
  return { participants, state: { records: { messages } } };
}

function adaptClass(document: RawRecord, source: string): RawRecord {
  const classes = findAll(document, "Class").map((classNode) => ({
    id: readString(classNode.classId) || readString(classNode.name),
    location: locationForRange(source, classNode.nameRange ?? classNode.range),
  }));
  const relations = findAll(document, "Relation").map((relation) => {
    const refs = records(relation.children).filter((child) => child.type === "ClassRef");
    const arrowRange = asRecord(relation.arrowRange);
    const arrow = rangeText(source, arrowRange);
    return {
      id1: readString(refs[0]?.classId) || readString(refs[0]?.name),
      id2: readString(refs[1]?.classId) || readString(refs[1]?.name),
      relation: { type1: classRelationType(arrow) },
      location: locationForRange(source, relation.range),
    };
  });
  return { classes, relations };
}

function classRelationType(arrow: string): number {
  if (arrow.includes("*")) return 2;
  if (/--\s*o/.test(arrow)) return 4;
  if (arrow.includes("o")) return 0;
  if (arrow.includes("|")) return 1;
  return 3;
}

function adaptER(document: RawRecord, source: string): RawRecord {
  const relationships = findAll(document, "Relationship").map((relationship) => {
    const entities = records(relationship.children).filter((child) => child.type === "Entity");
    const entityA = readString(relationship.from) || readString(entities[0]?.name);
    const entityB = readString(relationship.to) || readString(entities[1]?.name);
    const relRange = rangeText(source, asRecord(relationship.relRange));
    return {
      entityA: `entity-${entityA}-1`,
      entityB: `entity-${entityB}-2`,
      relSpec: { relType: relRange.includes("..") ? "NON_IDENTIFYING" : "IDENTIFYING" },
      roleA: textValue(relationship.label),
      location: locationForRange(source, relationship.range),
      entityALocation: locationForRange(source, entities[0]?.nameRange ?? entities[0]?.range),
      entityBLocation: locationForRange(source, entities[1]?.nameRange ?? entities[1]?.range),
    };
  });
  return { relationships };
}

function adaptState(document: RawRecord, source: string): RawRecord {
  const nodesById = new Map<string, RawRecord>();
  for (const state of findAll(document, "State")) {
    const id = readString(state.name);
    if (!id || id === "[*]" || nodesById.has(id)) continue;
    nodesById.set(id, {
      id,
      label: textValue(state.label) || id,
      location: locationForRange(source, state.nameRange ?? state.range),
    });
  }

  const edges = findAll(document, "Transition").map((transition) => {
    const from = readString(transition.from);
    const to = readString(transition.to);
    if (!from || !to) {
      throw new Error("Mermaid 13 Transition AST node is missing an endpoint");
    }
    for (const id of [from, to]) {
      if (id && id !== "[*]" && !nodesById.has(id)) {
        nodesById.set(id, {
          id,
          label: id,
          location: locationForRange(source, transition.range),
        });
      }
    }
    return {
      start: from === "[*]" ? "root_start" : from,
      end: to === "[*]" ? "root_end" : to,
      label: textValue(transition.label),
      location: locationForRange(source, transition.range),
    };
  });
  return { nodes: [...nodesById.values()], edges };
}

function locationForRange(source: string, value: unknown): SourceLocation | undefined {
  const range = asRecord(value);
  const offset = Number(range?.start);
  return locationAtSourceOffset(source, offset);
}

function findFirst(root: RawRecord, type: string): RawRecord | undefined {
  return findAll(root, type)[0];
}

function findAll(root: RawRecord, type: string): RawRecord[] {
  const found: RawRecord[] = [];
  const visit = (value: RawRecord, depth: number): void => {
    if (depth > MAX_AST_NESTING_DEPTH) {
      throw new Error(`Mermaid AST exceeds maximum nesting depth (${MAX_AST_NESTING_DEPTH})`);
    }
    if (value.type === type) found.push(value);
    for (const child of records(value.children)) visit(child, depth + 1);
  };
  visit(root, 0);
  return found;
}

function records(value: unknown): RawRecord[] {
  return Array.isArray(value) ? value.map(asRecord).filter((item): item is RawRecord => item !== null) : [];
}

function asRecord(value: unknown): RawRecord | null {
  return typeof value === "object" && value !== null ? value as RawRecord : null;
}

function readString(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function textValue(value: unknown): string {
  if (typeof value === "string") return value;
  const record = asRecord(value);
  return typeof record?.text === "string" ? record.text : "";
}

function rangeText(source: string, range: RawRecord | null): string {
  const start = Number(range?.start);
  const end = Number(range?.end);
  if (!Number.isInteger(start) || !Number.isInteger(end) || start < 0 || end < start || end > source.length) return "";
  return source.slice(start, end);
}
