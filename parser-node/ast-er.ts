import { findNodeLocation, readLocation } from "./ast-common.ts";
import type { ParserAST, RawRecord } from "./ast-types.ts";

export function extractERAST(
  ast: ParserAST,
  db: RawRecord,
  sourceLines: string[],
): ParserAST {
  const relationships = Array.isArray(db.relationships) ? db.relationships : [];
  const entityNames = new Set<string>();
  const entityLocations = new Map<string, ReturnType<typeof readLocation>>();
  appendRelationshipEdges(ast, relationships, entityNames, entityLocations);
  appendEntityNodes(ast, entityNames, entityLocations, sourceLines);
  return ast;
}

function appendRelationshipEdges(
  ast: ParserAST,
  relationships: RawRecord[],
  entityNames: Set<string>,
  entityLocations: Map<string, ReturnType<typeof readLocation>>,
): void {
  for (const relationship of relationships) {
    const entityA = decodeEntityID(relationship.entityA);
    const entityB = decodeEntityID(relationship.entityB);
    rememberEntity(entityNames, entityLocations, entityA, relationship.entityALocation);
    rememberEntity(entityNames, entityLocations, entityB, relationship.entityBLocation);
    ast.edges.push({
      from: entityA,
      to: entityB,
      type: relationship.relSpec?.relType === "NON_IDENTIFYING" ? "non-identifying" : "identifying",
      label: String(relationship.roleA || relationship.roleB || ""),
      ...(readLocation(relationship) || {}),
    });
  }
}

function decodeEntityID(value: unknown): string {
  return String(value || "").replace(/^entity-/, "").replace(/-\d+$/, "");
}

function rememberEntity(
  names: Set<string>,
  locations: Map<string, ReturnType<typeof readLocation>>,
  name: string,
  location: unknown,
): void {
  if (!name) return;
  names.add(name);
  if (!locations.has(name)) locations.set(name, readLocation({ location }));
}

function appendEntityNodes(
  ast: ParserAST,
  entityNames: Set<string>,
  entityLocations: Map<string, ReturnType<typeof readLocation>>,
  sourceLines: string[],
): void {
  for (const entityName of entityNames) {
    const loc = entityLocations.get(entityName) ?? findNodeLocation(sourceLines, entityName);
    ast.nodes.push({
      id: entityName,
      label: "",
      ...(loc || {}),
    });
  }
}
