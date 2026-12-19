/**
 * The graph lens is a drawing of a document, so its tests read the drawing
 * back: every node and edge the document names is on the canvas with the state
 * the document gave it, a proposed edge is dashed, a group is a labelled box,
 * and a `TB` document actually lays out top-to-bottom. Then the things a review
 * found: a node id that is also a group id must not eat the layout (1), the
 * arrowhead ids must be unique per graph (4), the frame must be a keyboard stop
 * (6), the card must be measured, not guessed (10), and a 200-node document
 * must still arrive inside two seconds (9).
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import {
  GraphLens,
  DEEP_FIT_MIN_SCALE,
  MIN_READABLE_SCALE,
  NODE_WIDTH,
  graphTally,
  layoutVisualGraph,
  nodeBoxFor,
  safeLayout,
} from "./GraphLens";
import { graphFlowDoc, graphFlowDocTB } from "./fixtures";
import type { Graph } from "./types";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const graph = graphFlowDoc.graph!;
const graphTB = graphFlowDocTB.graph!;

function nodeState(id: string, prefix = "visual"): string | null {
  return screen.getByTestId(`${prefix}-node-${id}`).getAttribute("data-state");
}

function boxOf(id: string, prefix = "visual"): { x: number; y: number } {
  const el = screen.getByTestId(`${prefix}-node-${id}`) as HTMLElement;
  return { x: parseFloat(el.style.left), y: parseFloat(el.style.top) };
}

/** The review's own document: node `api` lives in group `api`. */
const collisionGraph: Graph = {
  kind: "architecture",
  groups: [{ id: "api", label: "API" }],
  nodes: [
    { id: "api", label: "Gateway", group: "api", state: "existing" },
    { id: "edge", label: "CDN", group: "api", state: "existing" },
  ],
  edges: [{ id: "e1", from: "api", to: "edge", state: "existing" }],
};

describe("GraphLens", () => {
  it("draws every node the document names, in its own state", () => {
    render(<GraphLens graph={graph} title={graphFlowDoc.title} />);
    expect(screen.getByTestId("visual-node-login")).toBeTruthy();
    expect(screen.getByTestId("visual-node-token")).toBeTruthy();
    expect(screen.getByTestId("visual-node-refresh")).toBeTruthy();
    expect(nodeState("login")).toBe("existing");
    expect(nodeState("token")).toBe("existing");
    expect(nodeState("refresh")).toBe("proposed");
    // The state is a word as well as a colour (rule 06).
    expect(screen.getByTestId("visual-node-state-refresh").textContent).toBe("proposed");
    expect(screen.getByTestId("visual-node-label-refresh").textContent).toBe("Silent refresh");
    expect(screen.getByTestId("visual-node-note-refresh").textContent).toBe(
      "Drawn dashed until the next revision says existing.",
    );
    // An existing node needs no tag: it is the state the graph is drawn in.
    expect(screen.queryByTestId("visual-node-state-login")).toBeNull();
  });

  it("draws every edge, and dashes the one that is only proposed", () => {
    render(<GraphLens graph={graph} />);
    const solid = screen.getByTestId("visual-edge-login-token");
    const proposed = screen.getByTestId("visual-edge-token-refresh");
    expect(solid.getAttribute("data-state")).toBe("existing");
    expect(proposed.getAttribute("data-state")).toBe("proposed");
    const line = proposed.querySelector("polyline")!;
    expect(line.getAttribute("stroke-dasharray")).toBe("6 4");
    expect(line.getAttribute("stroke")).toBe("var(--color-accent)");
    // The solid line is not dashed.
    expect(solid.querySelector("polyline")!.getAttribute("stroke-dasharray")).toBeNull();
    // An edge's label is drawn, as text.
    expect(proposed.textContent).toContain("would call");
  });

  it("says in the count line what it drew, in words the document supports", () => {
    render(<GraphLens graph={graph} />);
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("2 connections");
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("2 groups");
    expect(screen.getByTestId("visual-graph").getAttribute("aria-label")).toContain(
      "2 connections",
    );
  });

  it("draws a node card 180px wide and a labelled box around its group", () => {
    render(<GraphLens graph={graph} />);
    const login = screen.getByTestId("visual-node-login") as HTMLElement;
    expect(login.style.width).toBe(`${NODE_WIDTH}px`);
    const group = screen.getByTestId("visual-group-api");
    expect(group.textContent).toBe("API");
    const edgeTier = screen.getByTestId("visual-group-edge-tier");
    expect(edgeTier.textContent).toBe("Edge");
    // The API box contains both of its members.
    const box = {
      x: parseFloat(login.style.left),
      y: parseFloat(login.style.top),
      w: parseFloat(login.style.width),
    };
    expect(parseFloat(edgeTier.style.left)).toBeLessThanOrEqual(box.x);
    expect(
      parseFloat(edgeTier.style.left) + parseFloat(edgeTier.style.width),
    ).toBeGreaterThanOrEqual(box.x + box.w);
  });

  it("lays a TB graph out top-to-bottom and an LR one left-to-right", () => {
    const lr = render(<GraphLens graph={graph} />);
    const loginLR = boxOf("login");
    const tokenLR = boxOf("token");
    expect(tokenLR.x).toBeGreaterThan(loginLR.x);
    lr.unmount();

    render(<GraphLens graph={graphTB} />);
    const loginTB = boxOf("login");
    const tokenTB = boxOf("token");
    expect(tokenTB.y).toBeGreaterThan(loginTB.y);
    // A `TB` body is taller than its `LR` self: the same chain, stood up.
    expect(layoutVisualGraph(graphTB).height).toBeGreaterThan(layoutVisualGraph(graph).height);
  });

  it("draws every state its own way: colour, word, dash or strike", () => {
    render(
      <GraphLens
        graph={{
          kind: "domain",
          nodes: [
            { id: "a", label: "One", state: "existing" },
            { id: "b", label: "Two", state: "added" },
            { id: "c", label: "Three", state: "changed" },
            { id: "d", label: "Four", state: "removed", note: "Taken out." },
            { id: "e", label: "Five", state: "proposed" },
          ],
        }}
      />,
    );
    expect(screen.getByTestId("visual-node-a").className).toContain("border-line-strong");
    expect(screen.getByTestId("visual-node-b").className).toContain("border-st-done-strong");
    expect(screen.getByTestId("visual-node-c").className).toContain("border-st-running-strong");
    const removed = screen.getByTestId("visual-node-d");
    expect(removed.className).toContain("border-st-failed-strong");
    expect(screen.getByTestId("visual-node-label-d").className).toContain("line-through");
    expect(screen.getByTestId("visual-node-label-d").className).toContain("opacity-60");
    const proposed = screen.getByTestId("visual-node-e");
    expect(proposed.className).toContain("border-accent");
    expect(proposed.className).toContain("border-dashed");
    // Every state says its own word, not just its colour.
    for (const state of ["added", "changed", "removed", "proposed"]) {
      expect(
        screen.getByTestId(
          `visual-node-state-${{ added: "b", changed: "c", removed: "d", proposed: "e" }[state as "added" | "changed" | "removed" | "proposed"]}`,
        ).textContent,
      ).toBe(state);
    }
  });

  it("strikes the removed label, never the word that says it is removed", () => {
    render(
      <GraphLens
        graph={{ kind: "domain", nodes: [{ id: "d", label: "Four", state: "removed" }] }}
      />,
    );
    const tag = screen.getByTestId("visual-node-state-d");
    expect(tag.className).not.toContain("line-through");
    expect(tag.className).not.toContain("opacity-60");
    expect(tag.textContent).toBe("removed");
    // The label itself still wears the strike.
    expect(screen.getByTestId("visual-node-label-d").className).toContain("line-through");
  });

  it("routes two edges between the same pair of nodes separately", () => {
    const layout = layoutVisualGraph({
      kind: "flow",
      nodes: [
        { id: "a", label: "A", state: "existing" },
        { id: "b", label: "B", state: "existing" },
      ],
      edges: [
        { id: "e1", from: "a", to: "b", state: "existing" },
        { id: "e2", from: "a", to: "b", label: "or not", state: "proposed" },
      ],
    });
    expect(layout.edges).toHaveLength(2);
    expect(layout.edges[0].points).not.toEqual(layout.edges[1].points);
    // Every edge is drawn inside the canvas the layout reports.
    for (const edge of layout.edges) {
      for (const point of edge.points) {
        expect(point.x).toBeGreaterThanOrEqual(0);
        expect(point.y).toBeGreaterThanOrEqual(0);
        expect(point.x).toBeLessThanOrEqual(layout.width);
        expect(point.y).toBeLessThanOrEqual(layout.height);
      }
    }
  });

  it("draws a node whose id is also a group id, connections and all", () => {
    // A node and a group sharing an id is a document `Parse` accepts. Without a
    // cluster key of its own dagre sees the cluster as its own parent, refuses
    // the layout, and the drawing loses every connection the document names.
    const layout = layoutVisualGraph(collisionGraph);
    expect(layout.edges).toHaveLength(1);
    expect(layout.groups).toHaveLength(1);
    expect(layout.fellBack).toBe(false);

    render(<GraphLens graph={collisionGraph} />);
    expect(screen.getByTestId("visual-node-api")).toBeTruthy();
    expect(screen.getByTestId("visual-edge-e1")).toBeTruthy();
    expect(screen.getByTestId("visual-group-api")).toBeTruthy();
    expect(screen.getByTestId("visual-graph").getAttribute("data-layout")).toBe("dagre");
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("1 connection");
    expect(screen.getByTestId("visual-graph-hint").textContent).not.toContain("0 connections");
  });

  it("says the connections are not drawn when the layout cannot be trusted", () => {
    const thrower = () => {
      throw new Error("Setting api as parent of api would create a cycle");
    };
    const refused = safeLayout(collisionGraph, thrower);
    expect(refused.fellBack).toBe(true);
    expect(refused.edges).toHaveLength(0);
    expect(refused.groups).toHaveLength(0);
    expect(refused.undrawn.edges).toBe(1);
    // Not "0 connections": the document names one, and the drawing cannot say
    // it away.
    expect(graphTally(refused).connections).toBe("1 connection not drawn");

    render(<GraphLens graph={collisionGraph} place={thrower} />);
    expect(screen.getByTestId("visual-graph").getAttribute("data-layout")).toBe("stacked");
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("1 connection not drawn");
    expect(screen.getByTestId("visual-graph-hint").textContent).not.toContain("0 connections");
    expect(screen.getByTestId("visual-graph").getAttribute("aria-label")).toContain(
      "1 connection not drawn",
    );
    // The nodes are still drawn, stacked: the fallback loses geometry, never content.
    expect(screen.getByTestId("visual-node-api")).toBeTruthy();
    expect(screen.getByTestId("visual-node-edge")).toBeTruthy();
  });

  it("keeps one group's emptiness from moving every other box", () => {
    const withEmpty = layoutVisualGraph({
      kind: "flow",
      groups: [
        { id: "used", label: "Used" },
        { id: "unused", label: "Unused" },
      ],
      nodes: [
        { id: "a", label: "A", group: "used", state: "existing" },
        { id: "b", label: "B", group: "used", state: "existing" },
      ],
      edges: [{ id: "e1", from: "a", to: "b", state: "existing" }],
    });
    const without = layoutVisualGraph({
      kind: "flow",
      groups: [{ id: "used", label: "Used" }],
      nodes: withEmpty.nodes.map((node) => ({
        id: node.id,
        label: node.label,
        group: node.group,
        state: node.state,
      })),
      edges: [{ id: "e1", from: "a", to: "b", state: "existing" }],
    });
    expect(withEmpty.groups).toHaveLength(1);
    for (const [index, node] of without.nodes.entries()) {
      expect(withEmpty.nodes[index]!.x).toBe(node.x);
      expect(withEmpty.nodes[index]!.y).toBe(node.y);
    }
    // And the count line still says the empty group is not boxed.
    expect(graphTally(withEmpty).groups).toBe("1 of 2 groups boxed");
  });

  it("sizes a card from the text it holds, not from a guess at 22 characters", () => {
    const short = nodeBoxFor({ id: "a", label: "API", state: "existing" });
    const wide = nodeBoxFor({ id: "b", label: "m".repeat(20), state: "existing" });
    expect(wide.height).toBeGreaterThan(short.height);
    // 20 `m`s at 13px need 3 measured lines; the card clamps to the 2 it shows
    // and reserves exactly those, so the label is clamped, not cut mid-word.
    expect(wide.height).toBe(20 + 2 * 18);
    expect(wide.width).toBe(NODE_WIDTH);
  });

  it("does not fit a graph below the size where its own labels are readable", () => {
    // 200 nodes do not shrink into a 320px frame; they pan. A scale under this
    // is a smudge with a count next to it.
    expect(MIN_READABLE_SCALE).toBeGreaterThan(0.8);
    render(<GraphLens graph={graph} />);
    const canvas = screen.getByTestId("visual-graph-canvas") as HTMLElement;
    expect(parseFloat(canvas.dataset.scale!)).toBeGreaterThanOrEqual(MIN_READABLE_SCALE - 1e-9);
  });

  it("lets the dialog fit below the readable floor, down to 0.35, so fit shows every node", () => {
    // The phone run opened the graph at "84%" — the readable floor — with nodes
    // cut off the right edge: the lens' own frame is too small for the drawing,
    // and the dialog is the frame the document is meant to be read in. The floor
    // is 0.35 there (DEEP_FIT_MIN_SCALE); the default frame keeps the readable
    // floor and pans.
    expect(DEEP_FIT_MIN_SCALE).toBe(0.35);
    expect(DEEP_FIT_MIN_SCALE).toBeLessThan(MIN_READABLE_SCALE);
    // jsdom measures nothing: give the frame the phone dialog's box (~340×320,
    // the 390px sheet minus the dialog's own padding), which is what the lens'
    // ResizeObserver/attach read delivers in the browser.
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(340);
    vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(320);
    const laid = layoutVisualGraph(graph);
    const trueFit = Math.min(1, (340 - 2) / laid.width, (320 - 2) / laid.height);
    // The fixture's graph really is wider than the phone frame can hold at the
    // readable floor — otherwise this test could not tell the two floors apart.
    expect(trueFit).toBeLessThan(MIN_READABLE_SCALE);

    // The default frame stops at the readable floor: the "84%" crop.
    render(<GraphLens graph={graph} />);
    const cropped = parseFloat(screen.getByTestId("visual-graph-canvas").dataset.scale!);
    expect(cropped).toBeCloseTo(Math.max(MIN_READABLE_SCALE, trueFit), 3);
    cleanup();

    // The dialog frame (the seam VisualView's `fill` drives) fits the drawing:
    // the whole graph inside the frame, every node visible, below the floor.
    render(<GraphLens graph={graph} minScale={DEEP_FIT_MIN_SCALE} />);
    const scale = parseFloat(screen.getByTestId("visual-graph-canvas").dataset.scale!);
    expect(scale).toBeCloseTo(Math.max(DEEP_FIT_MIN_SCALE, trueFit), 3);
    expect(scale).toBeLessThan(cropped);
  });

  it("is a tab stop and takes arrow keys, so a panned graph is still reachable", () => {
    render(<GraphLens graph={graph} />);
    const frame = screen.getByTestId("visual-graph");
    expect(frame.getAttribute("tabindex")).toBe("0");
    const scrollBy = vi.fn();
    (frame as HTMLElement).scrollBy = scrollBy;
    fireEvent.keyDown(frame, { key: "ArrowRight" });
    expect(scrollBy).toHaveBeenCalledWith({ left: 48, top: 0 });
    fireEvent.keyDown(frame, { key: "ArrowDown" });
    expect(scrollBy).toHaveBeenCalledWith({ left: 0, top: 48 });
    fireEvent.keyDown(frame, { key: "Enter" });
    expect(scrollBy).toHaveBeenCalledTimes(2);
    // And the zoom row is `ds/Button`, at the phone's 44px touch floor.
    const zoomOut = screen.getByTestId("visual-zoom-out") as HTMLElement;
    expect(zoomOut.className).toContain("ds-btn");
    expect(zoomOut.className).toContain("max-[560px]:min-h-[44px]");
  });

  it("gives its arrowheads ids no other graph on the page has", () => {
    // Two graphs, one test id prefix: only the per-instance `useId` half can
    // keep their `<defs>` apart, and without it the second graph borrows the
    // first one's markers.
    render(
      <div>
        <GraphLens graph={graph} testid="visual" />
        <GraphLens graph={graph} testid="visual" />
      </div>,
    );
    const ids = [...document.querySelectorAll("marker")].map((marker) => marker.id);
    expect(ids.length).toBe(4);
    expect(new Set(ids).size).toBe(ids.length);
    for (const line of document.querySelectorAll("polyline")) {
      const end = line.getAttribute("marker-end") ?? "";
      const ref = /url\(#(.+)\)/.exec(end)?.[1];
      expect(ref).toBeTruthy();
      expect(document.getElementById(ref!)).toBeTruthy();
    }
  });

  it("says so when a document draws no nodes", () => {
    render(<GraphLens graph={{ kind: "flow", nodes: [] }} />);
    expect(screen.getByTestId("visual-graph-empty").textContent).toContain("no nodes");
  });

  it("lays out and renders a 200-node, 400-edge document inside two seconds", () => {
    const nodes = Array.from({ length: 200 }, (_unused, index) => ({
      id: `n${index}`,
      label: `Service ${index}`,
      state: index % 5 === 0 ? ("proposed" as const) : ("existing" as const),
    }));
    const edges = Array.from({ length: 400 }, (_unused, index) => ({
      id: `e${index}`,
      from: `n${index % 200}`,
      to: `n${(index * 7 + 1) % 200}`,
      state: "existing" as const,
    }));
    const doc: Graph = { kind: "architecture", nodes, edges };
    const started = performance.now();
    const layout = layoutVisualGraph(doc);
    const laidOut = performance.now();
    render(<GraphLens graph={doc} />);
    const drawn = performance.now();
    expect(layout.nodes).toHaveLength(200);
    expect(layout.edges).toHaveLength(400);
    expect(laidOut - started).toBeLessThan(2000);
    expect(drawn - laidOut).toBeLessThan(2000);
    // It says how big it is rather than silently drawing a fraction of it.
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("200 nodes");
    expect(screen.getByTestId("visual-graph-hint").textContent).toContain("400 connections");
  });
});
