/**
 * The tree lens rebuilds nesting from a flat list of paths, so its tests are
 * about that rebuild: the folders the entries only imply show up and say so,
 * folders sort before files, a closed folder hides what is under it and nothing
 * else, and a visitor who asked for reduced motion gets no animation — not a
 * shorter one, and not one that keeps running after the OS changes its mind.
 * Then the things a review found: a path listed as a file that is also a parent
 * keeps what the document said about it whichever order the entries came in
 * (2), the drawing's implied folders appear in the legend (3), and the list is
 * one an assistive technology can actually walk (7).
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import {
  CARET_COLUMN_CLASS,
  INDENT_PX,
  REDUCED_MOTION_QUERY,
  REVEAL_TOTAL_MS,
  ROW_PAD_LEFT_PX,
  TreeLens,
  buildTreeBranches,
  buildTreeRows,
  treeStatesDrawn,
  visibleRows,
} from "./TreeLens";
import { treeAddedDoc } from "./fixtures";
import type { Entry, Tree } from "./types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const tree = treeAddedDoc.tree!;

/** The MediaQueryList `useMediaQuery` will be handed, with its listeners kept
 * so a test can flip the OS answer mid-session like an OS does. */
function makeMediaQueryList(reduceMotion: { value: boolean }) {
  const listeners = new Set<() => void>();
  return {
    list: {
      get matches() {
        return reduceMotion.value;
      },
      media: REDUCED_MOTION_QUERY,
      onchange: null,
      addEventListener: (_type: string, cb: () => void) => listeners.add(cb),
      removeEventListener: (_type: string, cb: () => void) => listeners.delete(cb),
      addListener: (cb: () => void) => listeners.add(cb),
      removeListener: (cb: () => void) => listeners.delete(cb),
      dispatchEvent: () => false,
    },
    /** What an OS settings flip does. */
    flip(next: boolean) {
      reduceMotion.value = next;
      act(() => {
        for (const listener of listeners) listener();
      });
    },
  };
}

function stubMatchMedia(reduceMotion: boolean) {
  const state = { value: reduceMotion };
  const media = makeMediaQueryList(state);
  vi.stubGlobal("matchMedia", (query: string) =>
    query.includes("prefers-reduced-motion") ? media.list : { ...media.list, matches: false },
  );
  return media;
}

/** A tree with one listing of a path and one listing under it. */
function treeOf(entries: Entry[]): Tree {
  return { root: "r", entries };
}

describe("buildTreeRows", () => {
  it("creates the folders the entries only imply, as existing", () => {
    const paths = buildTreeRows(tree).map((row) => row.path);
    expect(paths).toContain("internal");
    expect(paths).toContain("internal/api");
    expect(paths).toContain("internal/visuals/testdata");
    const implied = buildTreeRows(tree).filter((row) => row.implied);
    expect(implied.map((row) => row.path).sort()).toEqual([
      "internal",
      "internal/api",
      "internal/visuals/testdata",
    ]);
    for (const row of implied) expect(row.state).toBe("existing");
    // A folder the document listed keeps the state the document gave it.
    expect(buildTreeRows(tree).find((row) => row.path === "internal/visuals")).toMatchObject({
      state: "added",
      implied: false,
    });
  });

  it("sorts folders before files, then by name", () => {
    const rows = buildTreeRows(tree);
    const parentOf = (path: string) => path.slice(0, path.lastIndexOf("/"));
    const under = (parent: string, depth: number) =>
      rows.filter((row) => row.depth === depth && parentOf(row.path) === parent);
    expect(under("internal", 1).map((row) => row.path)).toEqual([
      "internal/api",
      "internal/visuals",
    ]);
    const underVisuals = under("internal/visuals", 2).map((row) => row.name);
    expect(underVisuals).toEqual([
      "testdata",
      "doc.go",
      "fuzz_test.go",
      "validate.go",
      "validate_test.go",
    ]);
    // A child never prints before its own folder.
    const order = rows.map((row) => row.path);
    expect(order.indexOf("internal/visuals")).toBeLessThan(
      order.indexOf("internal/visuals/doc.go"),
    );
  });

  it("sorts by code point, the way a directory listing does", () => {
    const rows = buildTreeRows(
      treeOf([
        { path: "Zip", type: "file", state: "added" },
        { path: "under", type: "file", state: "added" },
        { path: "alpha", type: "file", state: "added" },
        { path: "Beta", type: "file", state: "added" },
      ]),
    );
    expect(rows.map((row) => row.name)).toEqual(["Beta", "Zip", "alpha", "under"]);
  });

  it("keeps a listed file's own state and note when it turns out to be a parent", () => {
    const deleted: Entry = {
      path: "docs",
      type: "file",
      state: "removed",
      note: "Deleted whole tree.",
    };
    const child: Entry = { path: "docs/a.md", type: "file", state: "added" };
    const first = buildTreeRows(treeOf([deleted, child]));
    const second = buildTreeRows(treeOf([child, deleted]));
    // A removed claim never draws as a fact, and entry order changes nothing:
    // the folder that has to stand where `docs` was says `removed` either way.
    for (const rows of [first, second]) {
      expect(rows.find((row) => row.path === "docs")).toMatchObject({
        type: "dir",
        state: "removed",
        note: "Deleted whole tree.",
        implied: false,
        hasChildren: true,
      });
    }
    expect(first.map((row) => row.path)).toEqual(second.map((row) => row.path));
    expect(first).toEqual(second);
  });

  it("keeps a listed folder ahead of a file of the same name", () => {
    const rows = buildTreeRows(
      treeOf([
        { path: "docs", type: "file", state: "added" },
        { path: "docs/a.md", type: "file", state: "added" },
      ]),
    );
    expect(rows).toHaveLength(2);
    expect(rows[0]).toMatchObject({ path: "docs", type: "dir", hasChildren: true });
  });

  it("hides a fold's whole subtree and nothing else", () => {
    const rows = buildTreeRows(tree);
    const shown = visibleRows(rows, new Set(["internal/visuals"])).map((row) => row.path);
    // The closed folder stays (it is the thing you can open again); the file it
    // lists and the folder it implies are the ones that go.
    expect(shown).toEqual([
      "internal",
      "internal/api",
      "internal/api/visuals.go",
      "internal/visuals",
    ]);
  });

  it("nests the visible rows the way the folders nest", () => {
    const rows = buildTreeRows(tree);
    const roots = buildTreeBranches(rows, new Set());
    // `internal` is the only root, and the whole body hangs under it.
    expect(roots.map((branch) => branch.row.path)).toEqual(["internal"]);
    const internal = roots[0]!;
    expect(internal.children.map((branch) => branch.row.path)).toEqual([
      "internal/api",
      "internal/visuals",
    ]);
    const visuals = internal.children[1]!;
    expect(visuals.children.map((branch) => branch.row.name)).toEqual([
      "testdata",
      "doc.go",
      "fuzz_test.go",
      "validate.go",
      "validate_test.go",
    ]);
    // A closed folder's children are not in the list at all.
    const closed = buildTreeBranches(rows, new Set(["internal/visuals"]));
    expect(closed[0]!.children[1]!.children).toEqual([]);
  });

  it("draws `existing` in the states a tree uses, because it draws them", () => {
    // Implied folders are painted with the `existing` tag and no entry states
    // it; a legend that only read the entries would understate the drawing.
    expect(treeStatesDrawn(tree)).toEqual(["existing", "added", "proposed"]);
    // A one-segment listing implies nothing, and draws no `existing` it did not
    // say.
    const flat = treeOf([{ path: "README.md", type: "file", state: "added" }]);
    expect(treeStatesDrawn(flat)).toEqual(["added"]);
  });
});

describe("TreeLens", () => {
  it("renders each entry with its path as its test id and its state", () => {
    stubMatchMedia(false);
    render(<TreeLens tree={tree} title={treeAddedDoc.title} />);
    const row = screen.getByTestId("visual-entry-internal/visuals/doc.go");
    expect(row.getAttribute("data-state")).toBe("added");
    expect(row.textContent).toContain("doc.go");
    expect(screen.getByTestId("visual-entry-state-internal/api/visuals.go").textContent).toBe(
      "proposed",
    );
    expect(
      screen.getByTestId("visual-entry-internal/api/visuals.go").getAttribute("data-state"),
    ).toBe("proposed");
    expect(screen.getByTestId("visual-entry-note-internal/visuals").textContent).toBe(
      "New package: typed documents plus the validator.",
    );
    // An implied folder says it is one, rather than pretending the agent wrote it.
    expect(screen.getByTestId("visual-entry-implied-internal").textContent).toBe("implied");
    expect(screen.getByTestId("visual-tree-root").textContent).toContain("communication");
    // And the document says how much of it it listed versus inferred.
    expect(screen.getByTestId("visual-tree-hint").textContent).toContain("8 paths");
    expect(screen.getByTestId("visual-tree-hint").textContent).toContain("3 folders implied");
  });

  it("indents a row 16px per level and draws a folder name with its bar", () => {
    stubMatchMedia(false);
    render(<TreeLens tree={tree} />);
    const deep = screen.getByTestId("visual-entry-internal/visuals/testdata/graph-flow.json");
    expect((deep.firstElementChild as HTMLElement).style.paddingLeft).toBe("54px"); // 3 × 16 + 6
    expect(screen.getByTestId("visual-entry-name-internal/visuals").textContent).toBe("visuals/");
  });

  it("indents every row of one depth alike, with the caret column reserved on files too", () => {
    // The live visuals run caught siblings that did not line up: a depth-0 file
    // (`doc.go`) sat at a different left offset than the depth-0 folder
    // (`testdata/`), because the folder's caret column flexed and grew on a
    // phone while the file's spacer neither. Indent is now a strict function of
    // depth — same padding for every row at a depth, and one reserved caret
    // column (`CARET_COLUMN_CLASS`, 44px on a phone) on folders AND files.
    stubMatchMedia(false);
    render(<TreeLens tree={tree} />);
    const rowBox = (path: string) =>
      screen.getByTestId(`visual-entry-${path}`).firstElementChild as HTMLElement;
    const caretColumn = (path: string) => rowBox(path).firstElementChild as HTMLElement;
    const folder = caretColumn("internal/visuals"); // a folder with its button
    const file = caretColumn("internal/visuals/doc.go"); // a file with its spacer
    for (const token of CARET_COLUMN_CLASS.split(" ")) {
      expect(folder.classList.contains(token), `folder carries ${token}`).toBe(true);
      expect(file.classList.contains(token), `file carries ${token}`).toBe(true);
    }
    // The inline padding is depth alone. `doc.go` is two levels under the
    // listing's root folder; so is its sibling `validate.go`.
    expect(rowBox("internal/visuals/doc.go").style.paddingLeft).toBe(
      String(2 * INDENT_PX + ROW_PAD_LEFT_PX) + "px",
    );
    // A deeper sibling and a deeper folder share the same box, files and dirs
    // alike: `internal/api` and `internal/visuals` are both depth 1.
    expect(rowBox("internal/api").style.paddingLeft).toBe(
      rowBox("internal/visuals").style.paddingLeft,
    );
  });

  it("draws the root row's caret in the state the root is in: expanded", () => {
    // The root's children are the whole listing — they never fold away — so a
    // right-pointing "collapsed" caret on it was a caret that lied.
    stubMatchMedia(false);
    render(<TreeLens tree={tree} title={treeAddedDoc.title} />);
    const root = screen.getByTestId("visual-tree-root");
    const caret = root.firstElementChild as HTMLElement;
    expect(caret.getAttribute("aria-hidden")).toBe("true");
    expect(caret.style.transform).toBe("rotate(90deg)"); // the open state, as any open folder's
    // The root sits in the row grid too: its caret column is the reserved one,
    // so its name lands where every depth-0 name lands.
    for (const token of CARET_COLUMN_CLASS.split(" ")) {
      expect(caret.classList.contains(token), `root caret carries ${token}`).toBe(true);
    }
    expect((root as HTMLElement).style.paddingLeft).toBe(`${ROW_PAD_LEFT_PX}px`);
  });

  it("is a list an assistive technology can walk", () => {
    stubMatchMedia(false);
    render(<TreeLens tree={tree} />);
    const body = screen.getByTestId("visual-tree");
    // No `role="tree"` over a flat group of `treeitem`s: a real nesting of
    // `<ul>`/`<li>`, with a real button owning each folder's children.
    expect(body.getAttribute("role")).not.toBe("tree");
    expect(body.querySelectorAll('[role="treeitem"]').length).toBe(0);
    const visuals = screen.getByTestId("visual-entry-internal/visuals");
    expect(visuals.tagName).toBe("LI");
    // Its children live in a `<ul>` of their own, under the row that owns them.
    const children = document.getElementById(
      screen.getByTestId("visual-toggle-internal/visuals").getAttribute("aria-controls")!,
    );
    expect(children?.tagName).toBe("UL");
    expect(children?.contains(screen.getByTestId("visual-entry-internal/visuals/doc.go")!)).toBe(
      true,
    );
    expect(screen.getByTestId("visual-toggle-internal/visuals").getAttribute("aria-expanded")).toBe(
      "true",
    );
    // A leaf has no button and nothing to expand.
    expect(screen.queryByTestId("visual-toggle-internal/visuals/doc.go")).toBeNull();
    expect(
      screen.getByTestId("visual-entry-internal/visuals/doc.go").querySelector("ul"),
    ).toBeNull();
  });

  it("opens every folder and closes the one you click", () => {
    stubMatchMedia(false);
    render(<TreeLens tree={tree} />);
    expect(screen.getByTestId("visual-entry-internal/visuals/doc.go")).toBeTruthy();
    fireEvent.click(screen.getByTestId("visual-toggle-internal/visuals"));
    expect(screen.queryByTestId("visual-entry-internal/visuals/doc.go")).toBeNull();
    expect(
      screen.queryByTestId("visual-entry-internal/visuals/testdata/graph-flow.json"),
    ).toBeNull();
    // The folder itself and its siblings stay.
    expect(screen.getByTestId("visual-entry-internal/visuals")).toBeTruthy();
    expect(screen.getByTestId("visual-entry-internal/api/visuals.go")).toBeTruthy();
    expect(screen.getByTestId("visual-toggle-internal/visuals").getAttribute("aria-expanded")).toBe(
      "false",
    );
    expect(screen.getByTestId("visual-tree-hint").textContent).toContain(
      "hidden by closed folders",
    );
    fireEvent.click(screen.getByTestId("visual-toggle-internal/visuals"));
    expect(screen.getByTestId("visual-entry-internal/visuals/doc.go")).toBeTruthy();
  });

  it("prefixes every id it emits, so two trees on one page are two trees", () => {
    stubMatchMedia(false);
    render(
      <div>
        <TreeLens tree={tree} testid="visual-a" />
        <TreeLens tree={tree} testid="visual-b" />
      </div>,
    );
    expect(screen.getAllByTestId("visual-a-tree")).toHaveLength(1);
    expect(screen.getAllByTestId("visual-b-tree")).toHaveLength(1);
    expect(screen.getAllByTestId("visual-a-entry-internal")).toHaveLength(1);
    expect(screen.queryByTestId("visual-tree")).toBeNull();
  });

  it("reveals rows with a capped stagger, and not at all under reduced motion", () => {
    stubMatchMedia(false);
    const first = render(<TreeLens tree={tree} />);
    const rows = screen.getAllByTestId(/^visual-entry-internal/);
    expect(rows.some((row) => row.className.includes("visuals-reveal"))).toBe(true);
    for (const row of rows) {
      const delay = Number.parseFloat((row as HTMLElement).style.animationDelay || "0");
      expect(delay).toBeLessThanOrEqual(REVEAL_TOTAL_MS - 180);
    }
    expect((rows[1] as HTMLElement).style.animationDelay).toBe("25ms");
    first.unmount();

    const reduced = stubMatchMedia(true);
    render(<TreeLens tree={tree} />);
    const still = screen.getAllByTestId(/^visual-entry-internal/);
    expect(still.length).toBeGreaterThan(0);
    for (const row of still) {
      expect(row.className).not.toContain("visuals-reveal");
      expect((row as HTMLElement).style.animationDelay).toBe("");
    }
    // The posture is shared with `Shell`, and it subscribes: an OS that changes
    // its mind mid-session changes what mounts.
    reduced.flip(false);
    for (const row of screen.getAllByTestId(/^visual-entry-internal/)) {
      expect(row.className).toContain("visuals-reveal");
    }
  });

  it("says so when a document lists no paths", () => {
    stubMatchMedia(false);
    render(<TreeLens tree={{ root: "r", entries: [] }} />);
    expect(screen.getByTestId("visual-tree-empty").textContent).toContain("no paths");
  });

  it("builds and renders 2000 entries inside two seconds", () => {
    stubMatchMedia(false);
    const entries: Entry[] = Array.from({ length: 2000 }, (_unused, index) => ({
      path: `src/${`dir${index % 40}`}/file${index}.go`,
      type: index % 40 === 0 ? "dir" : "file",
      state: index % 3 === 0 ? "added" : "changed",
    }));
    const started = performance.now();
    const rows = buildTreeRows({ root: "repo", entries });
    const built = performance.now();
    render(<TreeLens tree={{ root: "repo", entries }} />);
    const drawn = performance.now();
    expect(rows.length).toBeGreaterThan(entries.length);
    expect(built - started).toBeLessThan(2000);
    expect(drawn - built).toBeLessThan(2000);
    // It says how many paths it listed rather than letting a scroll do the
    // counting.
    expect(screen.getByTestId("visual-tree-hint").textContent).toContain("2000 paths");
  });
});
