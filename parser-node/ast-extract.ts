import { extractClassAST } from "./ast-class.ts";
import { extractERAST } from "./ast-er.ts";
import { extractFlowchartAST } from "./ast-flowchart.ts";
import { extractSequenceAST } from "./ast-sequence.ts";
import { extractStateAST } from "./ast-state.ts";
import { extractSuppressions } from "./ast-common.ts";
import { adaptMermaid13Parse } from "./ast-v13-adapter.ts";
import type { DiagramType, ParserAST } from "./ast-types.ts";

export function extractAST(
  parseOutput: unknown,
  source: string,
  diagramType: DiagramType,
): ParserAST {
  if (diagramType === "unknown") {
    throw new Error("unsupported Mermaid diagram type for AST extraction: unknown");
  }
  const ast: ParserAST = {
    type: diagramType,
    direction: "TD",
    nodes: [],
    edges: [],
    subgraphs: [],
    suppressions: extractSuppressions(source),
  };
  const sourceLines = source.split(/\r\n|\r|\n/);
  const db = adaptMermaid13Parse(parseOutput, source, diagramType);
  if (diagramType === "sequence") return extractSequenceAST(ast, db, sourceLines);
  if (diagramType === "class") return extractClassAST(ast, db, sourceLines);
  if (diagramType === "er") return extractERAST(ast, db, sourceLines);
  if (diagramType === "state") return extractStateAST(ast, db, sourceLines);
  if (diagramType !== "flowchart") return ast;
  return extractFlowchartAST(ast, db, sourceLines);
}
