/**
 * VisualView.xss.test.tsx — the `<img onerror=…>` probe ADR-0097's Verification
 * item 1 asks for: a visual document whose title, summary, labels, notes, refs
 * and tree paths carry markup payloads is rendered through the real VisualView
 * (graph and tree lenses, diagram and list modes), and the probe asserts the
 * payloads never became markup — `window.__pwned` stays undefined, no `img` or
 * `script` element exists anywhere in the rendered container, and every payload
 * appears on screen as literal text.
 *
 * This is the renderer-side half of the ADR's XSS-safety claim ("agent text
 * never becomes markup"): React text nodes escape, and nothing here calls
 * `dangerouslySetInnerHTML`/`innerHTML` (grep-pinned in the components).
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { VisualView } from "./VisualView";
import type { VisualDoc } from "./types";

const IMG_TAG = '<img src=x onerror="window.__pwned=1">';
const SCRIPT_TAG = "<script>window.__pwned=1</script>";

/** The probe's tripwire: set only if a payload ever executes. */
function pwned(): unknown {
  return (window as unknown as { __pwned?: unknown }).__pwned;
}

/** The tree's rows animate on mount; the test viewport asks them not to. */
function noMotion(): void {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: false,
    media: query,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    onchange: null,
    dispatchEvent: () => false,
  }));
}

/** A `visual-doc/v1` graph whose every text slot carries a payload. */
const payloadGraphDoc: VisualDoc = {
  schema: "visual-doc/v1",
  lens: "graph",
  title: SCRIPT_TAG,
  summary: IMG_TAG,
  graph: {
    kind: "flow",
    direction: "LR",
    groups: [{ id: "g1", label: IMG_TAG }],
    nodes: [
      {
        id: "n1",
        label: IMG_TAG,
        group: "g1",
        state: "existing",
        note: SCRIPT_TAG,
        refs: [{ path: IMG_TAG }],
      },
      { id: "n2", label: SCRIPT_TAG, state: "proposed" },
    ],
    edges: [{ id: "e1", from: "n1", to: "n2", label: IMG_TAG, state: "proposed" }],
  },
};

/** A `visual-doc/v1` tree whose root, paths and notes carry payloads. */
const payloadTreeDoc: VisualDoc = {
  schema: "visual-doc/v1",
  lens: "tree",
  title: IMG_TAG,
  summary: SCRIPT_TAG,
  tree: {
    root: IMG_TAG,
    entries: [
      { path: IMG_TAG, type: "file", state: "added", note: SCRIPT_TAG },
      { path: SCRIPT_TAG, type: "file", state: "proposed" },
    ],
  },
};

describe("VisualView · markup payloads never become markup (ADR-0097 probe)", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("graph document: payloads render as literal text in both modes", () => {
    noMotion();
    const { container } = render(<VisualView doc={payloadGraphDoc} testid="xss-graph" />);

    // Header: the document's own words, literal.
    expect(screen.getByTestId("xss-graph-title").textContent).toBe(SCRIPT_TAG);
    expect(screen.getByTestId("xss-graph-summary").textContent).toBe(IMG_TAG);

    // Diagram mode: node labels, the node note and the group bar are text.
    expect(screen.getByTestId("xss-graph-node-label-n1").textContent).toBe(IMG_TAG);
    expect(screen.getByTestId("xss-graph-node-label-n2").textContent).toBe(SCRIPT_TAG);
    expect(screen.getByTestId("xss-graph-node-note-n1").textContent).toBe(SCRIPT_TAG);
    expect(screen.getByTestId("xss-graph-group-g1").textContent).toContain(IMG_TAG);
    expect(screen.getByTestId("xss-graph-edge-e1").textContent).toContain(IMG_TAG);

    // Nothing executed, nothing became an element.
    expect(pwned()).toBeUndefined();
    expect(container.querySelectorAll("img, script")).toHaveLength(0);

    // List mode: the same facts in words — still literal.
    fireEvent.click(screen.getByTestId("xss-graph-mode-list"));
    expect(screen.getByTestId("xss-graph-list-node-n1").textContent).toContain(IMG_TAG);
    expect(screen.getByTestId("xss-graph-list-node-note-n1").textContent).toBe(SCRIPT_TAG);
    expect(screen.getByTestId("xss-graph-list-node-refs-n1").textContent).toBe(IMG_TAG);
    expect(screen.getByTestId("xss-graph-list-edge-label-e1").textContent).toBe(IMG_TAG);

    expect(pwned()).toBeUndefined();
    expect(container.querySelectorAll("img, script")).toHaveLength(0);
  });

  it("tree document: payloads render as literal text in both modes", () => {
    noMotion();
    const { container } = render(<VisualView doc={payloadTreeDoc} testid="xss-tree" />);

    // Header: literal.
    expect(screen.getByTestId("xss-tree-title").textContent).toBe(IMG_TAG);
    expect(screen.getByTestId("xss-tree-summary").textContent).toBe(SCRIPT_TAG);

    // Diagram mode: the root row and the entry's note are text.
    expect(screen.getByTestId("xss-tree-tree-root").textContent).toContain(IMG_TAG);
    expect(screen.getByTestId(`xss-tree-entry-note-${IMG_TAG}`).textContent).toBe(SCRIPT_TAG);

    expect(pwned()).toBeUndefined();
    expect(container.querySelectorAll("img, script")).toHaveLength(0);

    // List mode: every path verbatim, slashes and all.
    fireEvent.click(screen.getByTestId("xss-tree-mode-list"));
    const list = screen.getByTestId("xss-tree-list");
    expect(list.textContent).toContain(IMG_TAG);
    expect(list.textContent).toContain(SCRIPT_TAG);

    expect(pwned()).toBeUndefined();
    expect(container.querySelectorAll("img, script")).toHaveLength(0);
  });
});
