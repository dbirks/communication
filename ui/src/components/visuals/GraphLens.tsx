/**
 * GraphLens — the `graph` lens of a `visual-doc/v1` document (ADR-0097 § 1, § 4).
 *
 * The document is data: it arrived through `internal/visuals.Parse`, and every
 * string here is drawn as a React text node — nothing an agent wrote becomes
 * markup, an SVG child, a URL or a `src`.
 *
 * Layout is dagre (`@dagrejs/dagre`, already shipped) and the canvas is drawn
 * by hand, exactly like `../m4/DefinitionGraph.tsx`: absolutely-positioned HTML
 * boxes for the nodes, one SVG layer under them for the edges, group boxes
 * computed from their members' bounding boxes plus padding and a label bar.
 * Hand-drawing is deliberate — it keeps the geometry the renderer reads back the
 * same geometry dagre was given (so a `TB` graph provably lays out top-to-bottom
 * in a test as well as in a browser), keeps the node names real DOM text, and
 * costs no new dependency. Inside dagre a group is registered under `"#"` plus
 * its id, the same convention `lib/pipeline/layout.ts` uses: a document may
 * name a node and a group the same thing (`Parse` accepts it), and two dagre
 * nodes with one id would make the cluster its own parent and refuse the whole
 * layout.
 *
 * The canvas is read-only: nothing here is draggable or connectable, because an
 * agent's claim about a system is not an editing surface. Panning (drag the
 * frame with a mouse, scroll it with a finger, arrow keys once the frame has
 * focus — it is a tab stop so a keyboard user can reach what the fit cut off)
 * and zooming (the −/+/fit row, built from `ds/Button`) are on; the graph fits
 * the frame it is given, but never below the size where its own labels stop
 * being readable: a graph too big for the frame pans. The frame is 320px tall
 * and 420px from 768px up — the heights are Tailwind classes on the frame, and
 * a caller that puts the lens in a box of its own (the wide visual dialog) may
 * name a `frameClassName` instead, which replaces the defaults wholesale: the
 * fit is computed from the frame the lens is actually given (a `ResizeObserver`
 * re-reads it on every size change, and `fit` recomputes against it), so the
 * dialog's frame is what a graph fits to on open and on every resize. A caller
 * that owns the frame (the dialog) may also name a `minScale` below
 * `MIN_READABLE_SCALE` — down to `DEEP_FIT_MIN_SCALE` — so the dialog fit shows
 * every node at phone width instead of stopping at the readable floor. The List toggle in
 * `VisualView` is the same graph in words, and it is the route a keyboard or
 * screen-reader user takes.
 *
 * Every test id is `${testid}-…` with `testid` defaulting to `visual`, so two
 * documents open in one chat never share an id.
 */
import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { Graph, layout as dagreLayout } from "@dagrejs/dagre";
import { measureText, wrappedLineCount } from "../../lib/pipeline/layout";
import { Button } from "../ds/Button";
import {
  STATE_STYLE,
  type Direction,
  type Graph as VisualGraph,
  type Node as VisualNode,
  type State,
} from "./types";

/** Every node card is this wide (brief: 180px). */
export const NODE_WIDTH = 180;
/** Clear space between a group's members and its box. */
const GROUP_PAD = 14;
/** The group's label bar, reserved above its members. */
const GROUP_BAR = 20;
const NODE_SEP = 28;
const RANK_SEP = 64;
const MARGIN = 16;
/** The text column inside a card: its width minus `px-[10px]` and two borders. */
const NODE_TEXT_PX = NODE_WIDTH - 22;
/** The two sizes of type a card draws. */
const NODE_LABEL_PX = 13;
const NODE_NOTE_PX = 12;
/** Edge and group labels are mono at this size. */
const CANVAS_LABEL_PX = 10.5;
/** The smallest type drawn inside the scaled canvas — a card's state tag. */
const SMALLEST_CANVAS_FONT_PX = 9.5;
/** The floor `DefinitionGraph` holds too: below this on-screen size the drawing
 * is decoration, not a graph, so the fit stops and the frame pans. Fitting a
 * 200-node graph into a 320px frame at any deeper scale put its 13px labels at
 * 4.6px, which is a smudge with a count next to it. */
export const MIN_READABLE_SCALE = 8 / SMALLEST_CANVAS_FONT_PX;
/** The floor the *dialog* fit goes to instead (the phone-width fix): the visual
 * dialog is the frame a document is meant to be read in, and at phone width the
 * dialog frame is ~340px wide, where the readable floor of ~0.84 cropped a
 * five-node graph at "84%" with nodes off the right edge. The dialog fit
 * (VisualView `fill`) may shrink further — down to this — so "fit" shows every
 * node; below it the drawing pans like any oversized frame. */
export const DEEP_FIT_MIN_SCALE = 0.35;
/** One keyboard pan of the frame, in px. */
const KEY_PAN_PX = 48;

/** How many rows `text` costs inside a card, measured the way the pipeline
 * graph measures (over-reporting on purpose: a too-tall card costs a few px, a
 * too-short one writes over its own label). Hard newlines cost their own rows;
 * the card clamps to `max`. */
function cardRows(text: string, px: number, max: number): number {
  let rows = 0;
  for (const hard of text.split("\n")) {
    rows += wrappedLineCount(hard, NODE_TEXT_PX, px, "ui");
  }
  return Math.min(max, Math.max(1, rows));
}

/** A node card's box: the width is fixed, the height is the text it holds. */
export function nodeBoxFor(node: VisualNode): { width: number; height: number } {
  const labelLines = cardRows(node.label, NODE_LABEL_PX, 2);
  const noteLines = node.note ? cardRows(node.note, NODE_NOTE_PX, 2) : 0;
  const tagRow = node.state === "existing" ? 0 : 16;
  return {
    width: NODE_WIDTH,
    height: 20 + labelLines * 18 + (noteLines ? 4 + noteLines * 15 : 0) + tagRow,
  };
}

/** A placed node card (x/y are the box's top-left corner). */
export interface VisualNodeBox extends VisualNode {
  x: number;
  y: number;
  width: number;
  height: number;
}

/** A group's drawn box: its members' bounds, padded, with room for the bar. */
export interface VisualGroupBox {
  id: string;
  label: string;
  x: number;
  y: number;
  width: number;
  height: number;
}

/** A placed edge: dagre's polyline, plus where its label sits. */
export interface VisualEdgeBox {
  id: string;
  from: string;
  to: string;
  label: string | null;
  state: State;
  points: { x: number; y: number }[];
  mid: { x: number; y: number };
}

export interface VisualGraphLayout {
  width: number;
  height: number;
  nodes: VisualNodeBox[];
  groups: VisualGroupBox[];
  edges: VisualEdgeBox[];
  /** What the document named that this drawing does not show. An edge pointing
   * at nothing, or a group with no members, costs nothing to draw; the count
   * line says so rather than quietly reporting a smaller graph. */
  undrawn: { edges: number; groups: number };
  /** dagre threw: the cards are stacked in document order and no connection is
   * drawn. The drawing says it; the count line says it; nothing pretends. */
  fellBack: boolean;
}

/**
 * The dagre id of a group's cluster, `#` + the group's id — the convention
 * `lib/pipeline/layout.ts:405` uses, and the reason it is one and not a
 * rename: `internal/visuals`' id grammar is `^[a-z0-9][a-z0-9._-]{0,63}$`, so
 * no document can name a node `#…`, so a cluster can never collide with a node.
 * They can collide without it: a node and a group that share an id make the
 * cluster its own parent (`Setting api as parent of api would create a cycle`)
 * and dagre refuses the whole layout, which would draw a document's connections
 * as none.
 */
function clusterId(groupId: string): string {
  return `#${groupId}`;
}

/**
 * Lay a graph out. `direction` is the document's own hint (LR when absent).
 *
 * Nodes with no group share the graph's rank space; a group is a cluster whose
 * box is measured from its members afterwards (dagre sizes a cluster to its
 * children, so the padding and the label bar are added here, not there).
 */
export function layoutVisualGraph(graph: VisualGraph): VisualGraphLayout {
  const direction: Direction = graph.direction === "TB" ? "TB" : "LR";
  const nodes = graph.nodes ?? [];
  const groups = graph.groups ?? [];
  const edges = graph.edges ?? [];
  if (nodes.length === 0) {
    return {
      width: 0,
      height: 0,
      nodes: [],
      groups: [],
      edges: [],
      undrawn: { edges: edges.length, groups: groups.length },
      fellBack: false,
    };
  }

  const groupIds = new Set(groups.map((group) => group.id));
  // `multigraph` keyed by the edge's own id: a document may join the same pair
  // of nodes twice (an `existing` dependency and a `proposed` second route),
  // and one polyline per edge is the document's claim, not dagre's convenience.
  const g = new Graph({ compound: true, multigraph: true });
  g.setGraph({
    rankdir: direction,
    nodesep: NODE_SEP,
    ranksep: RANK_SEP,
    marginx: MARGIN,
    marginy: MARGIN,
    acyclicer: "greedy",
    ranker: "network-simplex",
  });
  g.setDefaultEdgeLabel(() => ({}));

  const sizes = new Map<string, { width: number; height: number }>();
  for (const group of groups) g.setNode(clusterId(group.id), { width: 0, height: 0 });
  for (const node of nodes) {
    const size = nodeBoxFor(node);
    sizes.set(node.id, size);
    g.setNode(node.id, size);
    // A `group` naming something that is not a group is refused upstream by
    // `Parse`; a node whose group is absent from `groups` still draws, unboxed.
    if (node.group && groupIds.has(node.group)) g.setParent(node.id, clusterId(node.group));
  }
  for (const edge of edges) {
    if (!sizes.has(edge.from) || !sizes.has(edge.to)) continue;
    g.setEdge(
      edge.from,
      edge.to,
      {
        width: edge.label ? Math.min(160, measureText(edge.label, CANVAS_LABEL_PX, "mono")) : 0,
        height: 14,
      },
      edge.id,
    );
  }

  dagreLayout(g);

  const placed = nodes.map((node) => {
    const box = g.node(node.id) as { x?: number; y?: number };
    const size = sizes.get(node.id) ?? { width: NODE_WIDTH, height: 60 };
    return {
      ...node,
      x: (box?.x ?? 0) - size.width / 2,
      y: (box?.y ?? 0) - size.height / 2,
      width: size.width,
      height: size.height,
    };
  });
  const byId = new Map(placed.map((node) => [node.id, node]));

  const groupBoxes: VisualGroupBox[] = groups.map((group) => {
    const members = placed.filter((node) => node.group === group.id);
    if (members.length === 0) {
      // An empty group says nothing about the system; draw nothing around
      // nothing rather than a box with a name and no members.
      return { id: group.id, label: group.label, x: 0, y: 0, width: 0, height: 0 };
    }
    const left = Math.min(...members.map((node) => node.x));
    const top = Math.min(...members.map((node) => node.y));
    const right = Math.max(...members.map((node) => node.x + node.width));
    const bottom = Math.max(...members.map((node) => node.y + node.height));
    return {
      id: group.id,
      label: group.label,
      x: left - GROUP_PAD,
      y: top - GROUP_PAD - GROUP_BAR,
      width: right - left + GROUP_PAD * 2,
      height: bottom - top + GROUP_PAD * 2 + GROUP_BAR,
    };
  });
  // Only a drawn box takes part in the shift: an empty group's (0,0) is not
  // geometry, and counting it slid the whole graph over for nothing.
  const drawnBoxes = groupBoxes.filter((box) => box.width > 0);

  // A group's bar is added ABOVE where dagre put its members, so the box can
  // reach past the canvas's top-left corner. Slide the whole graph back in.
  const shiftX = Math.max(
    0,
    MARGIN - Math.min(...placed.map((node) => node.x), ...drawnBoxes.map((box) => box.x)),
  );
  const shiftY = Math.max(
    0,
    MARGIN - Math.min(...placed.map((node) => node.y), ...drawnBoxes.map((box) => box.y)),
  );
  for (const node of placed) {
    node.x += shiftX;
    node.y += shiftY;
  }
  for (const box of drawnBoxes) {
    box.x += shiftX;
    box.y += shiftY;
  }

  const placedEdges: VisualEdgeBox[] = [];
  for (const edge of edges) {
    const source = byId.get(edge.from);
    const target = byId.get(edge.to);
    if (!source || !target) continue;
    const label = g.edge({ v: edge.from, w: edge.to, name: edge.id }) as
      | { points?: { x?: number; y?: number }[] }
      | undefined;
    const points = (label?.points ?? []).map((point) => ({
      x: (point.x ?? 0) + shiftX,
      y: (point.y ?? 0) + shiftY,
    }));
    const fallback = [
      { x: source.x + source.width / 2, y: source.y + source.height / 2 },
      { x: target.x + target.width / 2, y: target.y + target.height / 2 },
    ];
    const route = points.length > 1 ? points : fallback;
    const mid = route[Math.floor(route.length / 2)] ?? route[0];
    placedEdges.push({
      id: edge.id,
      from: edge.from,
      to: edge.to,
      label: edge.label ?? null,
      state: edge.state,
      points: route,
      mid,
    });
  }

  const width = Math.max(
    g.graph().width ?? 0,
    ...placed.map((node) => node.x + node.width),
    ...drawnBoxes.map((box) => box.x + box.width),
    MARGIN,
  );
  const height = Math.max(
    g.graph().height ?? 0,
    ...placed.map((node) => node.y + node.height),
    ...drawnBoxes.map((box) => box.y + box.height),
    MARGIN,
  );
  return {
    width: Math.round(width),
    height: Math.round(height),
    nodes: placed,
    groups: drawnBoxes,
    edges: placedEdges,
    undrawn: {
      edges: edges.length - placedEdges.length,
      groups: groups.length - drawnBoxes.length,
    },
    fellBack: false,
  };
}

/**
 * The count line's three parts, said honestly: a connection the drawing does
 * not show is named as not drawn, never as a count of 0 that reads like the
 * document said "nothing connects".
 */
export function graphTally(shown: VisualGraphLayout): {
  nodes: string;
  connections: string;
  groups: string;
} {
  const drawnEdges = shown.edges.length;
  const namedEdges = drawnEdges + shown.undrawn.edges;
  const drawnGroups = shown.groups.length;
  const namedGroups = drawnGroups + shown.undrawn.groups;
  return {
    nodes: `${shown.nodes.length} node${shown.nodes.length === 1 ? "" : "s"}`,
    connections:
      shown.undrawn.edges === 0
        ? `${drawnEdges} connection${drawnEdges === 1 ? "" : "s"}`
        : drawnEdges === 0
          ? `${namedEdges} connection${namedEdges === 1 ? "" : "s"} not drawn`
          : `${drawnEdges} of ${namedEdges} connections drawn`,
    groups:
      shown.undrawn.groups === 0
        ? `${drawnGroups} group${drawnGroups === 1 ? "" : "s"}`
        : drawnGroups === 0
          ? `${namedGroups} group${namedGroups === 1 ? "" : "s"} not drawn`
          : `${drawnGroups} of ${namedGroups} groups boxed`,
  };
}

export interface GraphLensProps {
  graph: VisualGraph;
  /** Names the graph for assistive tech (the document's title). */
  title?: string;
  className?: string;
  /** Prefix for every test id in this lens; one per open document. */
  testid?: string;
  /**
   * The layout step, `layoutVisualGraph` unless the caller names another. The
   * seam exists because the fallback it guards is otherwise unobservable: a
   * dagre that refuses the document must say "connections not drawn" rather
   * than count them as none, and the only way to prove that is to make one
   * refuse.
   */
  place?: (graph: VisualGraph) => VisualGraphLayout;
  /**
   * Tailwind classes for the drawing frame's box. Given, they REPLACE the
   * lens' own `h-[320px] min-[768px]:h-[420px]` defaults — the seam the wide
   * visual dialog uses to grow the canvas into the dialog instead of cropping
   * the graph at 420px inside a taller frame. The fit still floors at
   * `MIN_READABLE_SCALE` unless `minScale` says otherwise; the frame it fits
   * against is whatever this box is.
   */
  frameClassName?: string;
  /**
   * The floor the fit stops at. Defaults to `MIN_READABLE_SCALE` (~0.84): below
   * it the lens' own frame pans rather than smudges. A caller that owns the
   * frame — the visual dialog — may lower it (the dialog passes
   * `DEEP_FIT_MIN_SCALE`, 0.35) so that at phone width the fit shows every node
   * instead of cropping the drawing at the readable floor. Zooming is untouched.
   */
  minScale?: number;
}

export function GraphLens({
  graph,
  title,
  className = "",
  testid = "visual",
  place,
  frameClassName,
  minScale = MIN_READABLE_SCALE,
}: GraphLensProps) {
  const shown = useMemo(() => safeLayout(graph, place ?? layoutVisualGraph), [graph, place]);
  // The arrowheads live in one `<defs>` per graph: an unprefixed id is the same
  // DOM id in two graphs on one page, and the second one's markers win.
  const uid = useId().replace(/[^a-zA-Z0-9_-]/g, "");
  const markerId = (state: State) => `${testid}-arrow-${uid}-${state}`;
  const frameRef = useRef<HTMLDivElement | null>(null);
  const [pane, setPane] = useState({ width: 0, height: 0 });
  /** The reader's zoom, multiplied into the fit; 1 = "fit the frame". */
  const [zoom, setZoom] = useState(1);
  const dragRef = useRef<{ x: number; y: number; left: number; top: number } | null>(null);
  const [dragging, setDragging] = useState(false);

  const observe = useCallback((node: HTMLDivElement | null) => {
    frameRef.current = node;
    if (node) setPane({ width: node.clientWidth, height: node.clientHeight });
  }, []);
  useEffect(() => {
    const node = frameRef.current;
    if (!node || typeof ResizeObserver === "undefined") return;
    const watcher = new ResizeObserver((entries) => {
      for (const entry of entries) {
        setPane({ width: entry.contentRect.width, height: entry.contentRect.height });
      }
    });
    watcher.observe(node);
    return () => watcher.disconnect();
  }, []);

  const fitScale = useMemo(() => {
    if (shown.width <= 0 || pane.width <= 0 || pane.height <= 0) return 1;
    return Math.max(
      minScale,
      Math.min(1, (pane.width - 2) / shown.width, (pane.height - 2) / shown.height),
    );
  }, [shown.width, shown.height, pane, minScale]);
  const scale = Math.min(2, fitScale * zoom);

  const nodes = shown.nodes;
  if (nodes.length === 0) {
    return (
      <p
        data-testid={`${testid}-graph-empty`}
        className={`p-[10px] font-mono text-[11px] text-muted ${className}`}
      >
        This document draws no nodes.
      </p>
    );
  }

  const pans = shown.width * scale > pane.width + 1 || shown.height * scale > pane.height + 1;
  const tally = graphTally(shown);

  return (
    <div className={className}>
      <div
        ref={observe}
        data-testid={`${testid}-graph`}
        data-layout={shown.fellBack ? "stacked" : "dagre"}
        role="group"
        aria-label={`Visual graph: ${tally.nodes}, ${tally.connections}${
          title ? ` — ${title}` : ""
        }. ${pans ? "Arrow keys pan. " : ""}The list view says the same thing in words.`}
        // The frame is a tab stop: a graph wider or taller than 320px is
        // otherwise unreachable by keyboard once the fit has cropped it.
        tabIndex={0}
        className={`relative flex w-full overflow-auto rounded-[10px] border border-line bg-paper ${
          frameClassName ?? "h-[320px] min-[768px]:h-[420px]"
        } focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent ${
          pans ? (dragging ? "cursor-grabbing" : "cursor-grab") : ""
        }`}
        onKeyDown={(event) => {
          // Only the frame's own focus: a key pressed on anything inside belongs
          // to whatever is inside.
          if (event.target !== event.currentTarget) return;
          const step: Record<string, [number, number]> = {
            ArrowLeft: [-KEY_PAN_PX, 0],
            ArrowRight: [KEY_PAN_PX, 0],
            ArrowUp: [0, -KEY_PAN_PX],
            ArrowDown: [0, KEY_PAN_PX],
          };
          const move = step[event.key];
          const frame = frameRef.current;
          if (!move || !frame) return;
          event.preventDefault();
          frame.scrollBy({ left: move[0], top: move[1] });
        }}
        onPointerDown={(event) => {
          // A mouse drags the canvas; a finger uses the frame's own touch
          // scrolling, which must not be swallowed (a phone cannot scroll the
          // chat otherwise).
          if (!pans || event.pointerType !== "mouse" || event.button !== 0) return;
          const frame = frameRef.current;
          if (!frame) return;
          dragRef.current = {
            x: event.clientX,
            y: event.clientY,
            left: frame.scrollLeft,
            top: frame.scrollTop,
          };
          setDragging(true);
        }}
        onPointerMove={(event) => {
          const frame = frameRef.current;
          const start = dragRef.current;
          if (!frame || !start) return;
          frame.scrollLeft = start.left - (event.clientX - start.x);
          frame.scrollTop = start.top - (event.clientY - start.y);
        }}
        onPointerUp={() => {
          dragRef.current = null;
          setDragging(false);
        }}
        onPointerLeave={() => {
          dragRef.current = null;
          setDragging(false);
        }}
      >
        {/* `m-auto` centres a graph smaller than its frame and collapses to 0
            when the graph is bigger, so the scrollbars still reach everything. */}
        <div
          className="relative m-auto shrink-0"
          style={{ width: shown.width * scale, height: shown.height * scale }}
        >
          <div
            data-testid={`${testid}-graph-canvas`}
            data-scale={scale.toFixed(3)}
            className="absolute origin-top-left"
            style={{
              width: shown.width,
              height: shown.height,
              transform: `scale(${scale})`,
            }}
          >
            <EdgeLayer layout={shown} markerId={markerId} testid={testid} />
            {shown.groups.map((group) => (
              <GroupBox key={group.id} group={group} testid={testid} />
            ))}
            {shown.nodes.map((node) => (
              <NodeCard key={node.id} node={node} testid={testid} />
            ))}
          </div>
        </div>
      </div>
      <div className="mt-[6px] flex flex-wrap items-center gap-x-[8px] gap-y-[4px]">
        <p className="font-mono text-[10.5px] text-faint" data-testid={`${testid}-graph-hint`}>
          {`${tally.nodes} · ${tally.connections} · ${tally.groups}${
            pans ? " · drag, scroll or arrow keys to pan" : ""
          }`}
        </p>
        <span className="ml-auto flex items-center gap-[3px]">
          <ZoomButton
            label="Zoom out"
            testid={`${testid}-zoom-out`}
            onClick={() => setZoom((z) => Math.max(0.4, z / 1.25))}
          >
            {"−"}
          </ZoomButton>
          <span
            className="w-[3.1rem] text-center font-mono text-[10.5px] tabular-nums text-faint"
            data-testid={`${testid}-graph-scale`}
          >
            {`${Math.round(scale * 100)}%`}
          </span>
          <ZoomButton
            label="Zoom in"
            testid={`${testid}-zoom-in`}
            onClick={() => setZoom((z) => Math.min(2, z * 1.25))}
          >
            {"+"}
          </ZoomButton>
          <ZoomButton
            label="Fit the graph to the frame"
            testid={`${testid}-zoom-fit`}
            onClick={() => setZoom(1)}
          >
            fit
          </ZoomButton>
        </span>
      </div>
    </div>
  );
}

/* ------------------------------------------------------------- fragments */

/** A `ds/Button` trimmed to a canvas control: 26px tall on a desktop, 44px on a
 * phone (CONTRACT "Touch targets ≥ 44px on phone"). */
function ZoomButton({
  label,
  testid,
  onClick,
  children,
}: {
  label: string;
  testid: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <Button
      variant="secondary"
      compact
      aria-label={label}
      data-testid={testid}
      onClick={onClick}
      className="min-w-[26px] px-[5px] font-mono text-[11px] max-[560px]:min-h-[44px] max-[560px]:min-w-[44px]"
    >
      {children}
    </Button>
  );
}

function GroupBox({ group, testid }: { group: VisualGroupBox; testid: string }) {
  return (
    <div
      data-testid={`${testid}-group-${group.id}`}
      className="pointer-events-none absolute rounded-[10px] border border-line-strong bg-accent-wash"
      style={{ left: group.x, top: group.y, width: group.width, height: group.height }}
    >
      <span className="absolute left-[10px] top-[3px] max-w-[calc(100%-20px)] truncate font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-ink-2">
        {group.label}
      </span>
    </div>
  );
}

function NodeCard({ node, testid }: { node: VisualNodeBox; testid: string }) {
  const style = STATE_STYLE[node.state];
  return (
    <div
      data-testid={`${testid}-node-${node.id}`}
      data-state={node.state}
      className={`pointer-events-none absolute overflow-hidden rounded-[10px] border bg-surface px-[10px] pt-[8px] pb-[6px] shadow-(--shadow-card) ${style.border} ${
        style.nodeDashed ? "border-dashed" : ""
      }`}
      style={{ left: node.x, top: node.y, width: node.width, height: node.height }}
    >
      <p
        className={`text-[13px] leading-[18px] font-semibold text-ink line-clamp-2 ${style.textExtra}`}
        data-testid={`${testid}-node-label-${node.id}`}
      >
        {node.label}
      </p>
      {node.note ? (
        <p
          className={`mt-[2px] text-[12px] leading-[15px] text-muted line-clamp-2 ${style.textExtra}`}
          data-testid={`${testid}-node-note-${node.id}`}
        >
          {node.note}
        </p>
      ) : null}
      {node.state === "existing" ? null : (
        <span
          // The state tag keeps its own colour and word: the fade and strike a
          // removed label wears is about the label, not the word "REMOVED".
          className={`mt-[3px] inline-block rounded-[2px] px-[4px] font-mono text-[9.5px] leading-[14px] font-semibold uppercase tracking-[.03em] ${style.tag}`}
          data-testid={`${testid}-node-state-${node.id}`}
        >
          {node.state}
        </span>
      )}
    </div>
  );
}

/**
 * One SVG layer under the boxes. The polylines are decorative — an edge cannot
 * say "token would call refresh" to a screen reader, and duplicating that as
 * hidden text would be a second source of truth; the list view says it in words
 * instead. Each edge still carries its id and its state as attributes, so a
 * check can read the drawing back.
 */
function EdgeLayer({
  layout,
  markerId,
  testid,
}: {
  layout: VisualGraphLayout;
  markerId: (state: State) => string;
  testid: string;
}) {
  const states = new Set<State>(layout.edges.map((edge) => edge.state));
  return (
    <svg
      className="pointer-events-none absolute inset-0"
      width={layout.width}
      height={layout.height}
      aria-hidden
      data-testid={`${testid}-graph-edges`}
    >
      <defs>
        {[...states].map((state) => (
          <marker
            key={state}
            id={markerId(state)}
            viewBox="0 0 8 8"
            refX="7"
            refY="4"
            markerWidth="7"
            markerHeight="7"
            orient="auto"
          >
            <path d="M0 0 L8 4 L0 8 z" fill={STATE_STYLE[state].stroke} />
          </marker>
        ))}
      </defs>
      {layout.edges.map((edge) => {
        const style = STATE_STYLE[edge.state];
        const labelWidth = edge.label
          ? Math.min(160, measureText(edge.label, CANVAS_LABEL_PX, "mono") + 12)
          : 0;
        return (
          <g key={edge.id} data-testid={`${testid}-edge-${edge.id}`} data-state={edge.state}>
            <polyline
              points={edge.points.map((point) => `${point.x},${point.y}`).join(" ")}
              fill="none"
              stroke={style.stroke}
              strokeWidth={1.25}
              strokeDasharray={style.dash ?? undefined}
              markerEnd={`url(#${markerId(edge.state)})`}
            />
            {edge.label ? (
              <>
                <rect
                  x={edge.mid.x - labelWidth / 2}
                  y={edge.mid.y - 8}
                  width={labelWidth}
                  height={16}
                  rx={2}
                  fill="var(--color-surface)"
                  stroke="var(--color-line)"
                />
                <text
                  x={edge.mid.x}
                  y={edge.mid.y + 4}
                  textAnchor="middle"
                  className="font-mono"
                  fontSize={CANVAS_LABEL_PX}
                  fill="var(--color-muted)"
                >
                  {edge.label}
                </text>
              </>
            ) : null}
          </g>
        );
      })}
    </svg>
  );
}

/** A document whose edges point at nothing, or whose ranks cannot be assigned,
 * must not take the chat down with it: fall back to an unplaced box list, which
 * the frame still draws and the list view still says. The fallback never
 * invents geometry it does not have — the count line says the connections are
 * not drawn, because they are not. */
export function safeLayout(
  graph: VisualGraph,
  place: (graph: VisualGraph) => VisualGraphLayout = layoutVisualGraph,
): VisualGraphLayout {
  const nodes = graph.nodes ?? [];
  try {
    return place(graph);
  } catch {
    return {
      width: NODE_WIDTH + MARGIN * 2,
      height: MARGIN * 2 + 64 * Math.max(1, nodes.length),
      nodes: nodes.map((node, index) => ({
        ...node,
        x: MARGIN,
        y: MARGIN + index * 64,
        width: NODE_WIDTH,
        height: 56,
      })),
      groups: [],
      edges: [],
      undrawn: {
        edges: (graph.edges ?? []).length,
        groups: (graph.groups ?? []).length,
      },
      fellBack: true,
    };
  }
}
