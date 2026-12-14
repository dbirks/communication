/**
 * types.ts — the TypeScript mirror of `visual-doc/v1` (ADR-0097 § 1, the Go
 * authority in `internal/visuals/doc.go`). The shapes below are the wire
 * contract, field for field; the server parsed and validated the document
 * before it got here, so a component never has to guess.
 *
 * Shared state styling also lives here (see `STATE_STYLE`): the graph lens,
 * the tree lens, the list fallback and the legend must draw the same state the
 * same way, and any file that draws a state has to read this table. Putting it
 * in one of the components would make that component a dependency of the
 * others in a ring (VisualView renders the lenses; the lenses would render its
 * chip), so the table sits in the leaf module every one of them can import.
 */

/** The five states a node, edge or entry can be in. */
export type State = "existing" | "added" | "changed" | "removed" | "proposed";

/** The two lenses of `visual-doc/v1` (ADR-0097 § 4). */
export type Lens = "graph" | "tree";

/** The graph's layout hint. `Parse` defaults an absent direction to `LR`. */
export type Direction = "LR" | "TB";

/** `graph.kind` — a reading of the graph, not a different renderer. */
export type GraphKind = "flow" | "architecture" | "domain" | "auth" | "rules" | "tests";

/** `entry.type`. */
export type EntryType = "file" | "dir";

/** A ref points at repository-relative source, never a URL. */
export interface Ref {
  path: string;
  line?: number;
}

/** A titled box nodes belong to (a subsystem, a boundary). */
export interface Group {
  id: string;
  label: string;
}

/** One box in the graph. */
export interface Node {
  id: string;
  label: string;
  group?: string;
  state: State;
  note?: string;
  refs?: Ref[];
}

/** An edge joins two nodes. A `proposed` edge is drawn dashed. */
export interface Edge {
  id: string;
  from: string;
  to: string;
  label?: string;
  state: State;
}

/** The graph lens. */
export interface Graph {
  kind: GraphKind;
  direction?: Direction;
  groups?: Group[];
  nodes: Node[];
  edges?: Edge[];
}

/** One file or directory in the tree lens. */
export interface Entry {
  path: string;
  type: EntryType;
  state: State;
  note?: string;
}

/** The tree lens: a root label and entries whose paths are relative to it. */
export interface Tree {
  root: string;
  entries: Entry[];
}

/** A parsed `visual-doc/v1` document. Exactly one of `graph`/`tree` is set. */
export interface VisualDoc {
  schema: string;
  lens: Lens;
  title: string;
  summary?: string;
  graph?: Graph;
  tree?: Tree;
}

/** The order a legend lists states in — the validator's order, not alphabetical. */
export const STATES: readonly State[] = ["existing", "added", "changed", "removed", "proposed"];

/**
 * How each state is drawn. `edge`/`dashed` are the values an SVG takes, so the
 * graph's lines and every box/tag/row share one table (identity rule 06: a
 * state is a word plus its colour, never colour alone).
 */
export interface StateStyle {
  /** Tailwind classes for a bordered box (a graph node card, a tree row tag). */
  border: string;
  /** Tailwind classes for the state's tag: tag background + tag foreground. */
  tag: string;
  /** Tailwind classes for the state's own text. */
  text: string;
  /** The stroke colour of an edge in this state (a CSS var, for SVG attrs). */
  stroke: string;
  /** `stroke-dasharray` for an edge in this state; null = solid. */
  dash: string | null;
  /** Whether a state's own box is drawn dashed (only `proposed`). */
  nodeDashed: boolean;
  /** Extra classes on text drawn in this state (a removed entry is struck). */
  textExtra: string;
}

export const STATE_STYLE: Record<State, StateStyle> = {
  existing: {
    border: "border-line-strong",
    tag: "bg-fill text-ink-2",
    text: "text-ink",
    stroke: "var(--color-line-strong)",
    dash: null,
    nodeDashed: false,
    textExtra: "",
  },
  added: {
    border: "border-st-done-strong",
    tag: "bg-st-done-tag text-st-done-tag-fg",
    text: "text-st-done-tag-fg",
    stroke: "var(--color-st-done-strong)",
    dash: null,
    nodeDashed: false,
    textExtra: "",
  },
  changed: {
    border: "border-st-running-strong",
    tag: "bg-st-running-tag text-st-running-tag-fg",
    text: "text-st-running-tag-fg",
    stroke: "var(--color-st-running-strong)",
    dash: null,
    nodeDashed: false,
    textExtra: "",
  },
  removed: {
    border: "border-st-failed-strong",
    tag: "bg-st-failed-tag text-st-failed-tag-fg",
    text: "text-st-failed-tag-fg",
    stroke: "var(--color-st-failed-strong)",
    dash: null,
    nodeDashed: false,
    textExtra: "opacity-60 line-through",
  },
  // Proposed is never a claim about the world, so it is dashed everywhere and
  // wears the accent rather than a state colour.
  proposed: {
    border: "border-accent",
    tag: "bg-accent-tint text-accent-edge",
    text: "text-accent-edge",
    stroke: "var(--color-accent)",
    dash: "6 4",
    nodeDashed: true,
    textExtra: "",
  },
};

/**
 * The states a document actually uses, in `STATES` order. The legend lists
 * exactly these — a legend row for a state the document never shows would be
 * a claim the document does not make.
 *
 * A tree lens draws one state no entry states: a folder the paths only imply
 * is painted `existing` (see `TreeLens`'s `treeStatesDrawn`), so
 * `VisualView` legends a tree from that, not from this. This function stays
 * the document's own words, which is what a body-level question asks.
 */
export function statesIn(doc: VisualDoc): State[] {
  const used = new Set<State>();
  for (const node of doc.graph?.nodes ?? []) used.add(node.state);
  for (const edge of doc.graph?.edges ?? []) used.add(edge.state);
  for (const entry of doc.tree?.entries ?? []) used.add(entry.state);
  return STATES.filter((state) => used.has(state));
}
