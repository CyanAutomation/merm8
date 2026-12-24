import { extractNamedDefinitions, readLocation } from "./ast-common.ts";
import type { ParserAST, RawRecord, SourceLocation } from "./ast-types.ts";

export function extractSequenceAST(
  ast: ParserAST,
  db: RawRecord,
  sourceLines: string[],
): ParserAST {
  const state = db?.state?.records;
  if (!state) return ast;

  const rawParticipants = Array.isArray(db.participants) ? db.participants : [];
  const definitions = rawParticipants.length > 0
    ? rawParticipants.map((participant) => ({
      id: String(participant.id || "").trim(),
      ...(readLocation(participant) || {}),
    })).filter(({ id }) => id.length > 0)
    : extractNamedDefinitions(sourceLines, /^participant\s+(.+?)(?:\s+as\s+.+)?$/i);
  const actorLocations = appendSequenceMessages(ast, Array.isArray(state.messages) ? state.messages : []);
  appendParticipantNodes(ast, definitions);
  appendImplicitActors(ast, actorLocations, definitions);
  return ast;
}

function appendSequenceMessages(ast: ParserAST, messages: RawRecord[]): Map<string, SourceLocation> {
  const actors = new Map<string, SourceLocation>();
  for (const message of messages) {
    const from = String(message.from || "").trim();
    const to = String(message.to || "").trim();
    const messageLocation = readLocation(message);
    rememberActor(actors, from, readLocation({ location: message.fromLocation }) ?? messageLocation);
    rememberActor(actors, to, readLocation({ location: message.toLocation }) ?? messageLocation);
    ast.edges.push(messageEdge(message, from, to, messageLocation));
  }
  return actors;
}

function rememberActor(
  actors: Map<string, SourceLocation>,
  actor: string,
  location: SourceLocation | null | undefined,
): void {
  if (actor && location && !actors.has(actor)) actors.set(actor, location);
}

function messageEdge(
  message: RawRecord,
  from: string,
  to: string,
  location: SourceLocation | null,
): ParserAST["edges"][number] {
  return {
    from,
    to,
    type: message.type === 1 || message.type === "dotted" ? "dotted" : "solid",
    label: String(message.message || ""),
    ...(location || {}),
  };
}

function appendParticipantNodes(
  ast: ParserAST,
  definitions: (SourceLocation & { id: string })[],
): void {
  for (const definition of definitions) {
    ast.nodes.push({
      id: definition.id,
      label: "",
      line: definition.line,
      column: definition.column,
    });
  }
}

function appendImplicitActors(
  ast: ParserAST,
  actors: Map<string, SourceLocation>,
  definitions: (SourceLocation & { id: string })[],
): void {
  const declaredActors = new Set(definitions.map(({ id }) => id));
  for (const [actor, location] of actors) {
    if (!declaredActors.has(actor)) ast.nodes.push({ id: actor, label: "", ...location });
  }
}
