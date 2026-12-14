/**
 * VisualView is the reader's only way into a visual document: its own words, a
 * legend of the states it actually draws, and a switch between the drawing and
 * the same facts in words. These tests check the switch works, that the list
 * says everything (nothing is only on the canvas), that the legend never claims
 * a state the document does not draw — and never omits one it paints — and that
 * two documents in one chat share no id, because `getByTestId` reads a
 * duplicate as an error rather than as two things.
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { VisualView } from "./VisualView";
import { graphFlowDoc, treeAddedDoc } from "./fixtures";
import type { VisualDoc } from "./types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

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

describe("VisualView · graph", () => {
  it("shows the document's own words and the states it uses", () => {
    noMotion();
    render(<VisualView doc={graphFlowDoc} meta="rev 2 · stale" />);
    expect(screen.getByTestId("visual-view-title").textContent).toBe("Checkout auth flow");
    expect(screen.getByTestId("visual-view-summary").textContent).toBe(
      "How a checkout request reaches the token service.\nThe refresh step is proposed, not built.",
    );
    expect(screen.getByTestId("visual-view-meta").textContent).toBe("rev 2 · stale");
    const legend = screen.getByTestId("visual-view-legend");
    expect(legend.textContent).toContain("existing");
    expect(legend.textContent).toContain("proposed");
    expect(legend.textContent).not.toContain("added");
    expect(legend.textContent).not.toContain("removed");
  });

  it("defaults to the diagram and switches to the list on click", () => {
    noMotion();
    render(<VisualView doc={graphFlowDoc} />);
    expect(screen.getByTestId("visual-view-mode-diagram").getAttribute("aria-pressed")).toBe(
      "true",
    );
    expect(screen.getByTestId("visual-view-mode-list").getAttribute("aria-pressed")).toBe("false");
    expect(screen.getByTestId("visual-view-node-login")).toBeTruthy();

    fireEvent.click(screen.getByTestId("visual-view-mode-list"));
    expect(screen.getByTestId("visual-view-mode-list").getAttribute("aria-pressed")).toBe("true");
    expect(screen.queryByTestId("visual-view-node-login")).toBeNull();
    expect(screen.getByTestId("visual-view-list")).toBeTruthy();

    fireEvent.click(screen.getByTestId("visual-view-mode-diagram"));
    expect(screen.getByTestId("visual-view-node-login")).toBeTruthy();
  });

  it("the list says every node and every connection in words", () => {
    noMotion();
    render(<VisualView doc={graphFlowDoc} />);
    fireEvent.click(screen.getByTestId("visual-view-mode-list"));
    for (const id of ["login", "token", "refresh"]) {
      expect(
        screen.getByTestId(`visual-view-list-node-${id}`).getAttribute("data-state"),
      ).toBeTruthy();
    }
    expect(screen.getByTestId("visual-view-list-node-state-refresh").textContent).toBe("proposed");
    expect(screen.getByTestId("visual-view-list-node-note-login").textContent).toBe(
      "Posts the credential exchange.\nSends no tokens itself.",
    );
    expect(screen.getByTestId("visual-view-list-node-refs-login").textContent).toBe(
      "internal/api/auth.go:42",
    );
    expect(screen.getByTestId("visual-view-list-node-group-token").textContent).toBe("API");
    expect(screen.getByTestId("visual-view-list-edge-token-refresh").textContent).toContain(
      "Token service → Silent refresh",
    );
    expect(screen.getByTestId("visual-view-list-edge-label-token-refresh").textContent).toBe(
      "would call",
    );
    expect(screen.getByTestId("visual-view-list-edge-state-token-refresh").textContent).toBe(
      "proposed",
    );
  });
});

describe("VisualView · tree", () => {
  it("draws the tree and lists every path it names", () => {
    noMotion();
    render(<VisualView doc={treeAddedDoc} />);
    expect(screen.getByTestId("visual-view-entry-internal/visuals/doc.go")).toBeTruthy();
    fireEvent.click(screen.getByTestId("visual-view-mode-list"));
    for (const entry of treeAddedDoc.tree!.entries) {
      expect(
        screen.getByTestId(`visual-view-list-entry-${entry.path}`).getAttribute("data-state"),
      ).toBe(entry.state);
    }
    expect(screen.getByTestId("visual-view-list-entry-internal/visuals").textContent).toContain(
      "New package: typed documents plus the validator.",
    );
  });

  it("legends `existing` for the folders the entries only imply", () => {
    noMotion();
    render(<VisualView doc={treeAddedDoc} />);
    const legend = screen.getByTestId("visual-view-legend");
    expect(legend.textContent).toContain("added");
    expect(legend.textContent).toContain("proposed");
    expect(legend.textContent).not.toContain("changed");
    // The drawing tags every implied folder `existing`, so the legend says
    // `existing` even though no entry does.
    expect(legend.textContent).toContain("existing");
    expect([...legend.querySelectorAll("li")].map((li) => li.getAttribute("data-state"))).toEqual([
      "existing",
      "added",
      "proposed",
    ]);
  });

  it("legends all five states when a document uses all five", () => {
    noMotion();
    render(
      <VisualView
        doc={{
          schema: "visual-doc/v1",
          lens: "graph",
          title: "Every state",
          graph: {
            kind: "domain",
            nodes: [
              { id: "a", label: "A", state: "existing" },
              { id: "b", label: "B", state: "added" },
              { id: "c", label: "C", state: "changed" },
              { id: "d", label: "D", state: "removed" },
              { id: "e", label: "E", state: "proposed" },
            ],
          },
        }}
      />,
    );
    const legend = screen.getByTestId("visual-view-legend");
    expect(legend.textContent).toContain("existing");
    expect(legend.textContent).toContain("added");
    expect(legend.textContent).toContain("changed");
    expect(legend.textContent).toContain("removed");
    expect(legend.textContent).toContain("proposed");
    // The legend is in the validator's order, not alphabetical.
    expect([...legend.querySelectorAll("li")].map((li) => li.getAttribute("data-state"))).toEqual([
      "existing",
      "added",
      "changed",
      "removed",
      "proposed",
    ]);
  });

  it("legends the states the tree uses, and says so when a body is missing", () => {
    noMotion();
    render(
      <VisualView
        doc={{
          schema: "visual-doc/v1",
          lens: "tree",
          title: "One file",
          tree: { root: "r", entries: [{ path: "README", type: "file", state: "added" }] },
        }}
      />,
    );
    const legend = screen.getByTestId("visual-view-legend");
    expect(legend.textContent).toContain("added");
    // A single-segment listing implies no folder, so no `existing` appears.
    expect(legend.textContent).not.toContain("existing");
    cleanup();

    render(<VisualView doc={{ schema: "visual-doc/v1", lens: "tree", title: "Empty" }} />);
    expect(screen.getByTestId("visual-view-no-body").textContent).toContain("no tree body");
    expect(screen.getByTestId("visual-view-legend-empty").textContent).toContain(
      "No states in use",
    );
  });
});

describe("VisualView · more than one document", () => {
  const treeDoc: VisualDoc = { ...treeAddedDoc, title: "A second tree" };

  it("gives two documents no id in common", () => {
    noMotion();
    render(
      <div>
        <VisualView doc={graphFlowDoc} testid="visual-1" />
        <VisualView doc={treeDoc} testid="visual-2" />
      </div>,
    );
    // Every id in the DOM is unique — the check `getByTestId` makes for itself.
    const ids = [...document.querySelectorAll("[data-testid]")].map((node) =>
      node.getAttribute("data-testid")!,
    );
    expect(ids.length).toBeGreaterThan(10);
    expect(new Set(ids).size).toBe(ids.length);
    // The named halves of the contract: one legend, one list and one title each.
    expect(screen.getAllByTestId("visual-1-legend")).toHaveLength(1);
    expect(screen.getAllByTestId("visual-2-legend")).toHaveLength(1);
    fireEvent.click(screen.getByTestId("visual-2-mode-list"));
    expect(screen.getAllByTestId("visual-2-list")).toHaveLength(1);
    expect(screen.getAllByTestId("visual-2-title")).toHaveLength(1);
    fireEvent.click(screen.getByTestId("visual-1-mode-list"));
    expect(screen.getAllByTestId("visual-1-list")).toHaveLength(1);
    // Both are in List mode now: the words carry each document's own nodes.
    expect(screen.getAllByTestId("visual-1-list-node-login")).toHaveLength(1);
    expect(screen.getAllByTestId("visual-2-list-entry-internal/visuals")).toHaveLength(1);
  });
});
