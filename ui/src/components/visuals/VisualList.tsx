/**
 * VisualList — the same document as words, and the accessible route into it.
 *
 * A canvas cannot say "the token service would call a silent refresh that does
 * not exist yet", and a tree row's indent is not information a screen reader
 * reads. So every visual document has one of these: for a graph, every node
 * with its state and its note, then every connection as a sentence; for a tree,
 * every path with its state. It is not a caption and not a summary — it is all
 * of it, in the order the drawing means.
 *
 * Every test id is `${testid}-…` (default `visual-list`), so two documents open
 * in one chat are two lists with nameable rows rather than a duplicated id.
 *
 * No mock names live here: every string is the document's, drawn as text.
 */
import { STATE_STYLE, type State, type VisualDoc } from "./types";

export interface VisualListProps {
  doc: VisualDoc;
  className?: string;
  /** Prefix for every test id in this list; one per open document. */
  testid?: string;
}

export function VisualList({ doc, className = "", testid = "visual-list" }: VisualListProps) {
  return (
    <div className={`space-y-[10px] p-[10px] ${className}`} data-testid={testid}>
      {doc.lens === "graph" ? (
        <GraphList doc={doc} testid={testid} />
      ) : (
        <TreeList doc={doc} testid={testid} />
      )}
    </div>
  );
}

function GraphList({ doc, testid }: { doc: VisualDoc; testid: string }) {
  const graph = doc.graph;
  const nodes = graph?.nodes ?? [];
  const edges = graph?.edges ?? [];
  const labels = new Map(nodes.map((node) => [node.id, node.label]));
  const groups = new Map((graph?.groups ?? []).map((group) => [group.id, group.label]));

  return (
    <>
      <section>
        <h4 className="font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted">
          Nodes ({nodes.length})
        </h4>
        {nodes.length === 0 ? (
          <p className="mt-[4px] text-[12.5px] text-muted" data-testid={`${testid}-no-nodes`}>
            This document draws no nodes.
          </p>
        ) : (
          <ul className="mt-[4px] space-y-[6px]">
            {nodes.map((node) => (
              <li
                key={node.id}
                data-testid={`${testid}-node-${node.id}`}
                data-state={node.state}
                className="min-w-0"
              >
                <div className="flex min-w-0 flex-wrap items-baseline gap-x-[6px]">
                  <span
                    className={`text-[13px] leading-[18px] font-semibold text-ink ${STATE_STYLE[node.state].textExtra}`}
                  >
                    {node.label}
                  </span>
                  <StateTag state={node.state} testid={`${testid}-node-state-${node.id}`} />
                  {node.group && groups.has(node.group) ? (
                    <span
                      className="font-mono text-[10.5px] text-faint"
                      data-testid={`${testid}-node-group-${node.id}`}
                    >
                      {groups.get(node.group)}
                    </span>
                  ) : null}
                </div>
                {node.note ? (
                  <p
                    className="text-[12px] leading-[16px] whitespace-pre-line text-muted"
                    data-testid={`${testid}-node-note-${node.id}`}
                  >
                    {node.note}
                  </p>
                ) : null}
                {node.refs && node.refs.length > 0 ? (
                  <p
                    className="font-mono text-[10.5px] text-faint"
                    data-testid={`${testid}-node-refs-${node.id}`}
                  >
                    {node.refs
                      .map((ref) => (ref.line ? `${ref.path}:${ref.line}` : ref.path))
                      .join(" · ")}
                  </p>
                ) : null}
              </li>
            ))}
          </ul>
        )}
      </section>

      <section>
        <h4 className="font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted">
          Connections ({edges.length})
        </h4>
        {edges.length === 0 ? (
          <p className="mt-[4px] text-[12.5px] text-muted" data-testid={`${testid}-no-edges`}>
            Nothing in this document points at anything else.
          </p>
        ) : (
          <ul className="mt-[4px] space-y-[4px]">
            {edges.map((edge) => (
              <li
                key={edge.id}
                data-testid={`${testid}-edge-${edge.id}`}
                data-state={edge.state}
                className="flex min-w-0 flex-wrap items-baseline gap-x-[6px]"
              >
                <span className="text-[12.5px] text-ink">
                  {`${labels.get(edge.from) ?? edge.from} \u2192 ${labels.get(edge.to) ?? edge.to}`}
                </span>
                {edge.label ? (
                  <span
                    className="font-mono text-[11px] text-muted"
                    data-testid={`${testid}-edge-label-${edge.id}`}
                  >
                    {edge.label}
                  </span>
                ) : null}
                <StateTag state={edge.state} testid={`${testid}-edge-state-${edge.id}`} />
              </li>
            ))}
          </ul>
        )}
      </section>
    </>
  );
}

function TreeList({ doc, testid }: { doc: VisualDoc; testid: string }) {
  const entries = doc.tree?.entries ?? [];
  return (
    <section>
      <h4 className="font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted">
        {`Paths (${entries.length})`}
        {doc.tree?.root ? ` · ${doc.tree.root}` : ""}
      </h4>
      {entries.length === 0 ? (
        <p className="mt-[4px] text-[12.5px] text-muted" data-testid={`${testid}-no-entries`}>
          This document lists no paths.
        </p>
      ) : (
        <ul className="mt-[4px] space-y-[4px]">
          {entries.map((entry) => (
            <li
              key={entry.path}
              data-testid={`${testid}-entry-${entry.path}`}
              data-state={entry.state}
              className="flex min-w-0 flex-wrap items-baseline gap-x-[6px]"
            >
              <span
                className={`min-w-0 break-all font-mono text-[12.5px] text-ink ${STATE_STYLE[entry.state].textExtra}`}
              >
                {entry.path}
                {entry.type === "dir" ? "/" : ""}
              </span>
              <StateTag state={entry.state} testid={`${testid}-entry-state-${entry.path}`} />
              {entry.note ? (
                <span
                  className="min-w-0 text-[12px] leading-[16px] text-muted"
                  data-testid={`${testid}-entry-note-${entry.path}`}
                >
                  {entry.note}
                </span>
              ) : null}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

/** The state in its word, on its colour — never the colour alone. */
export function StateTag({ state, testid }: { state: State; testid: string }) {
  return (
    <span
      data-testid={testid}
      className={`shrink-0 rounded-[2px] px-[4px] font-mono text-[9.5px] leading-[15px] font-semibold uppercase tracking-[.03em] ${STATE_STYLE[state].tag}`}
    >
      {state}
    </span>
  );
}
