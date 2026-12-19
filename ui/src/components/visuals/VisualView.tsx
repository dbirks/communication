/**
 * VisualView — one `visual-doc/v1` document on screen: what it is called, what
 * it says, which states it uses, and two ways to read it.
 *
 * The header is the document's own words (`title`, `summary`); the legend under
 * it names the states the *drawing* wears — the states the document uses, plus
 * `existing` whenever the tree lens paints a folder the entries only implied,
 * because a legend that left that colour out would not describe the screen. Then
 * a segmented toggle, Diagram / List: the drawing is the point, so it is what
 * you get, and the list is the same facts in words for anyone who wants them — a
 * keyboard user, a screen reader, a narrow phone, or a person reading a graph on
 * a train.
 *
 * The `testid` prefix travels all the way down: every id this view and its
 * lenses emit is `${testid}-…`, so a chat with two open documents has two of
 * everything, each nameable, and never a duplicate id for `getByTestId` to choke
 * on.
 *
 * Nothing here fetches. The document arrives as a prop, already parsed by
 * `internal/visuals.Parse`, and every string in it is drawn as a React text
 * node (ADR-0097 § 1: agent text never becomes markup).
 */
import { useState, type ReactNode } from "react";
import { GraphLens, DEEP_FIT_MIN_SCALE } from "./GraphLens";
import { TreeLens, treeStatesDrawn } from "./TreeLens";
import { VisualList } from "./VisualList";
import { STATE_STYLE, statesIn, type State, type VisualDoc } from "./types";

export interface VisualViewProps {
  doc: VisualDoc;
  /** Where this document came from, shown beside the title: `rev 3 · stale`. */
  meta?: ReactNode;
  headingLevel?: 3 | 4;
  className?: string;
  /** Test id of the region and prefix of every id inside it; a chat keeps one
   * per open document. */
  testid?: string;
  /**
   * Grow the drawing to the height the caller's box offers (the wide visual
   * dialog): the section becomes a flex column and the graph canvas fills it,
   * so the fit is computed against the dialog frame rather than the lens' own
   * 320/420px defaults — and the fit's floor drops to `DEEP_FIT_MIN_SCALE`, so
   * at phone width "fit" still shows every node instead of cropping the
   * drawing at the readable floor. The phone sheet and the inline callers leave
   * this off and keep the fixed frame heights. List mode ignores it — words flow.
   */
  fill?: boolean;
}

export function VisualView({
  doc,
  meta,
  headingLevel = 3,
  className = "",
  testid = "visual-view",
  fill = false,
}: VisualViewProps) {
  const [mode, setMode] = useState<"diagram" | "list">("diagram");
  const states = statesDrawn(doc);
  const Heading: "h3" | "h4" = headingLevel === 4 ? "h4" : "h3";
  const graph = doc.lens === "graph" ? doc.graph : undefined;
  const tree = doc.lens === "tree" ? doc.tree : undefined;

  return (
    <section
      data-testid={testid}
      data-lens={doc.lens}
      aria-labelledby={`${testid}-title`}
      className={`min-w-0 overflow-hidden rounded-[10px] border border-line bg-surface ${
        fill ? "md:flex md:flex-col" : ""
      } ${className}`}
    >
      <header className="flex min-w-0 flex-wrap items-baseline gap-x-[8px] gap-y-[2px] border-b border-line px-[10px] py-[8px]">
        <Heading
          id={`${testid}-title`}
          data-testid={`${testid}-title`}
          className="min-w-0 text-[13.5px] leading-[18px] font-semibold text-ink"
        >
          {doc.title}
        </Heading>
        <span className="font-mono text-[10.5px] uppercase tracking-[.06em] text-faint">
          {doc.lens === "graph" && graph ? `graph · ${graph.kind}` : "tree"}
        </span>
        {meta ? (
          <span
            className="ml-auto shrink-0 font-mono text-[10.5px] text-faint"
            data-testid={`${testid}-meta`}
          >
            {meta}
          </span>
        ) : null}
        {doc.summary ? (
          <p
            className="w-full text-[12.5px] leading-[17px] whitespace-pre-line text-muted"
            data-testid={`${testid}-summary`}
          >
            {doc.summary}
          </p>
        ) : null}
      </header>

      <div className="flex min-w-0 flex-wrap items-center gap-x-[10px] gap-y-[6px] px-[10px] pt-[8px]">
        <VisualLegend states={states} testid={testid} />
        <div
          role="group"
          aria-label="How to read this visual"
          className="ml-auto flex shrink-0 overflow-hidden rounded-[8px] border border-line-strong"
          data-testid={`${testid}-mode`}
        >
          {(
            [
              ["diagram", "Diagram"],
              ["list", "List"],
            ] as const
          ).map(([value, word]) => (
            <button
              key={value}
              type="button"
              aria-pressed={mode === value}
              data-testid={`${testid}-mode-${value}`}
              onClick={() => setMode(value)}
              className={`px-[10px] py-[3px] font-mono text-[10.5px] leading-[16px] max-[560px]:min-h-[44px] ${
                mode === value ? "bg-fill text-ink" : "bg-surface text-muted hover:text-ink"
              } focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent`}
            >
              {word}
            </button>
          ))}
        </div>
      </div>

      <div
        className={`min-w-0 pb-[10px] ${fill ? "md:flex md:min-h-0 md:flex-1 md:flex-col" : ""}`}
      >
        {mode === "list" ? (
          <VisualList doc={doc} testid={`${testid}-list`} />
        ) : graph ? (
          <div className={`p-[10px] ${fill ? "md:flex md:min-h-0 md:flex-1 md:flex-col" : ""}`}>
            <GraphLens
              graph={graph}
              title={doc.title}
              testid={testid}
              className={fill ? "md:flex md:min-h-0 md:flex-1 md:flex-col" : ""}
              frameClassName={fill ? "h-[320px] md:h-auto md:min-h-[420px] md:flex-1" : undefined}
              minScale={fill ? DEEP_FIT_MIN_SCALE : undefined}
            />
          </div>
        ) : tree ? (
          <TreeLens tree={tree} title={doc.title} className="p-[10px]" testid={testid} />
        ) : (
          <p className="p-[10px] text-[12.5px] text-muted" data-testid={`${testid}-no-body`}>
            This document carries no {doc.lens === "graph" ? "graph" : "tree"} body, so there is
            nothing to draw.
          </p>
        )}
      </div>
    </section>
  );
}

/**
 * The states this document draws, in the validator's order: what `statesIn`
 * reads off the body, plus what a lens paints that no entry stated (an implied
 * folder is `existing`, and a legend that said "added, proposed" over a screen
 * showing `EXISTING` tags would describe the document instead of the screen).
 */
function statesDrawn(doc: VisualDoc): State[] {
  if (doc.lens === "tree" && doc.tree) return treeStatesDrawn(doc.tree);
  return statesIn(doc);
}

/**
 * The states this document uses, in the validator's order, each by word and
 * colour together (identity rule 06) with the shape that carries the meaning:
 * a proposed state is drawn dashed here, in the legend, as it is on the canvas.
 */
export function VisualLegend({
  states,
  testid = "visual",
}: {
  states: readonly State[];
  /** Prefix for this legend's test ids; one per open document. */
  testid?: string;
}) {
  if (states.length === 0) {
    return (
      <p className="font-mono text-[10.5px] text-faint" data-testid={`${testid}-legend-empty`}>
        No states in use.
      </p>
    );
  }
  return (
    <ul
      className="flex min-w-0 flex-wrap items-center gap-x-[8px] gap-y-[3px]"
      data-testid={`${testid}-legend`}
      aria-label="What each state means in this document"
    >
      {states.map((state) => {
        const style = STATE_STYLE[state];
        return (
          <li key={state} className="flex items-center gap-[4px]" data-state={state}>
            <span
              aria-hidden
              className={`inline-block h-[10px] w-[14px] rounded-[2px] border ${style.border} ${
                style.nodeDashed ? "border-dashed" : ""
              }`}
              style={style.dash ? { borderStyle: "dashed" } : undefined}
            />
            <span className={`font-mono text-[10.5px] leading-[14px] ${style.text}`}>{state}</span>
            {state === "removed" ? (
              <span aria-hidden className="font-mono text-[10.5px] text-faint line-through">
                {"strikethrough"}
              </span>
            ) : null}
            {state === "proposed" ? (
              <span aria-hidden className="font-mono text-[10.5px] text-faint">
                {"dashed"}
              </span>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}
