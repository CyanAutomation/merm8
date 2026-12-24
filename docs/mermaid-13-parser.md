# Mermaid 13 parser adapter

The Node parser pins `mermaid` to **13.0.0**. This exact pin matters because
Merm8 reads Mermaid's experimental parse AST, whose shape can change between
releases. The adapter calls `prepare(source)` and maps `parse.ast` into Merm8's
existing `ParserAST`; the Go API, CLI response contract, lint rules, and
Cloudflare Worker parser contract remain unchanged.

## Supported diagram semantics

The adapter covers flowchart, sequence, class, ER, and state diagrams:

- Flowcharts keep node identity, direction, directed edges, and subgraph
  membership. Flowchart node labels remain empty in `ParserAST`, matching the
  v12 parser contract.
- Sequence diagrams keep participants, implicit actors, message direction,
  solid or dotted message type, and message text.
- Class diagrams keep classes and relations. Composition, aggregation,
  dependency, inheritance, and lollipop relations map to the existing edge
  types; inheritance direction is preserved.
- ER diagrams keep relationship direction, labels, and identifying versus
  non-identifying semantics.
- State diagrams keep named states, transition labels, and start states,
  including starts nested within compound states. Synthetic start/end nodes
  do not appear as ordinary nodes or edges.

Rule suppressions are still read from source comments by the existing
suppression parser. Mermaid AST ranges provide UTF-16 source offsets for node,
edge, participant, and relationship locations. Mermaid's structured parse
diagnostics provide line and column values; offsets are converted using
JavaScript string indexing when a diagnostic only provides a range.
AST traversal is limited to 200 nested levels; exceeding that bound, or a
state transition without both endpoints, returns an extraction error instead
of a partial or malformed successful AST.

## Regression and maintenance

`parser-node/test-fixtures/mermaid-v12-baseline.json` records the v12.4.1
ParserAST semantics for representative diagrams in all five supported
families. The parser tests compare the v13 output with this baseline and also
check v13 source locations and semantics that the v12 adapter did not expose
reliably. The baseline is a compatibility reference, not a second runtime.

When updating Mermaid, review its migration notes and AST documentation, update
the exact dependency and lockfile, inspect the AST shape for every supported
diagram family, and capture a fresh before/after semantic comparison. Keep the
Worker implementation separate; it does not consume this Node parser AST.

References: [Mermaid 13 migration guide](https://github.com/mermaid-js/mermaid/blob/mermaid%4013.0.0/packages/docs/config/migration.md)
and [Mermaid editor and AST notes](https://github.com/mermaid-js/mermaid/blob/mermaid%4013.0.0/packages/docs/config/editors.md).
