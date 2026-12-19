/**
 * TreeLens — the `tree` lens of a `visual-doc/v1` document (ADR-0097 § 4): a
 * folder view of what a change added, changed, removed or proposes.
 *
 * The document carries a *flat* list of paths (that is what a changeset is);
 * this component rebuilds the nesting from them. A directory the entries only
 * imply — `internal/visuals` names `internal` without listing it — is drawn as
 * an `existing` folder, because the only honest reading of a file at that path
 * is that its parent folders were already there. Such a row says `implied`, so
 * the reader can tell a folder the agent listed from one the renderer inferred,
 * and `treeStatesDrawn` hands `VisualView` the states the *drawing* wears, so an
 * `existing` the document never stated is still in the legend.
 *
 * An entry the document *listed* always keeps its own state and note: a path
 * listed as a file that turns out to be somebody's parent draws as a folder in
 * the state the document gave it, and the same two entries in either order draw
 * the same row.
 *
 * The rows are a plain nested list — `<ul>`/`<li>` with a real `aria-expanded`
 * disclosure button — because that is what a collapsing listing is to an
 * assistive technology; `role="tree"` over a flat group of non-focusable
 * `treeitem`s that do not own their children is a tree the AT cannot walk.
 *
 * Indentation is a strict function of depth: every row at one depth starts at
 * `depth × INDENT_PX + 6`, files and folders alike, and the caret column is
 * reserved on every row — a folder's button and a file's spacer share one width
 * at every breakpoint (44px on a phone for both, not just for the button), so
 * siblings line up and a child sits exactly one column and one step from its
 * parent. The root row carries the same column with its caret in the state the
 * root is always in — expanded, since the rows under it are the whole listing —
 * and its name lands where every depth-0 name lands.
 *
 * Rows mount with a 4px rise and a 25ms stagger, capped so the last row lands
 * inside 600ms. Under `prefers-reduced-motion: reduce` nothing animates and no
 * row carries the animation class — the answer comes from `matchMedia` through
 * `useMediaQuery` (the hook `Shell` uses for the phone frame, and it subscribes,
 * so an OS flip mid-session is felt), not from a stylesheet media query, because
 * what mounts is a question the code answers.
 */
import { useCallback, useMemo, useState } from "react";
import { Button } from "../ds/Button";
import { useMediaQuery } from "../Shell";
import { STATE_STYLE, STATES, type EntryType, type State, type Tree } from "./types";

/** The reduced-motion question, asked once for the visuals. */
export const REDUCED_MOTION_QUERY = "(prefers-reduced-motion: reduce)";

/**
 * Does this visitor ask for reduced motion? One line over `Shell`'s
 * `useMediaQuery`, which is the point: the same hook answers the same question
 * for the phone frame, it holds a live subscription (an OS that flips its mind
 * mid-session is felt), and where `matchMedia` is missing — a server render, or
 * a jsdom without it — the answer is no, because motion is the designed default
 * and its absence is what the visitor opted out of.
 */
export function usePrefersReducedMotion(): boolean {
  return useMediaQuery(REDUCED_MOTION_QUERY);
}

/** The indent one level of the tree costs, in px. */
export const INDENT_PX = 16;
/** The caret column every row reserves, folders and files alike: one width at
 * every breakpoint, a touch target on a phone. The row's caret button and the
 * file row's empty spacer both carry these classes, and both are `shrink-0` —
 * a column that flexes is a column that misaligns its row's siblings. */
export const CARET_COLUMN_CLASS = "w-[22px] max-[560px]:w-[44px] shrink-0";
/** The row box's own left inset at depth 0, and every row's padding. */
export const ROW_PAD_LEFT_PX = 6;
/** The gap between two rows' reveals. */
export const REVEAL_STAGGER_MS = 25;
/** One revealed row's own animation. */
export const REVEAL_MS = 180;
/** The whole reveal never runs longer than this. */
export const REVEAL_TOTAL_MS = 600;
/** Where the reveal starts: a row rises 4px into place. */
export const REVEAL_RISE_PX = 4;

/** One line of the built tree. */
export interface TreeRow {
  /** The slash path, relative to the tree's root. */
  path: string;
  /** The last segment of `path` — what the row prints. */
  name: string;
  depth: number;
  type: EntryType;
  state: State;
  note: string | null;
  /** A folder with children that a click can hide. */
  hasChildren: boolean;
  /** A folder the entries implied rather than listed. */
  implied: boolean;
}

/** A folder, listed or implied. */
interface Folder {
  path: string;
  name: string;
  depth: number;
  state: State;
  note: string | null;
  /** Did an entry name this path? */
  listed: boolean;
  children: Map<string, Row>;
}

/** A path the document listed as a file, with nothing under it. */
interface Leaf {
  path: string;
  name: string;
  depth: number;
  state: State;
  note: string | null;
  /** Always listed: a Leaf only ever comes from an entry. */
  leaf: true;
}

type Row = Folder | Leaf;

const isFolder = (row: Row): row is Folder => "children" in row;

/** Folders before files, then name in code-point order — a plain `<`, not a
 * locale collation: this is a listing of paths, and `validate.go` before
 * `validate_test.go` is what the filesystem, `git status` and every other code
 * listing in the app say. `Zip` therefore precedes `alpha`, as it does in `ls`. */
function rowOrder(a: Row, b: Row): number {
  const aFolder = isFolder(a);
  const bFolder = isFolder(b);
  if (aFolder !== bFolder) return aFolder ? -1 : 1;
  return a.name < b.name ? -1 : a.name > b.name ? 1 : 0;
}

/**
 * Flatten a tree document into ordered rows, implied folders included.
 *
 * Sort is folders first, then by name in code-point order — the order a person
 * reads a directory listing in, and the order `VisualList` repeats.
 */
export function buildTreeRows(tree: Tree): TreeRow[] {
  const roots = new Map<string, Row>();
  // The path index lets a file find an already-built parent in constant time,
  // instead of walking (and slicing) its complete ancestor list again.
  const nodes = new Map<string, Row>();

  /** The folder at `segments`, creating any missing parent as an implied one. */
  const folderAt = (segments: string[], length = segments.length): Folder => {
    let level = roots;
    let folder: Folder | null = null;
    for (let index = 0; index < length; index += 1) {
      const name = segments[index] as string;
      const found = level.get(name);
      if (found && isFolder(found)) {
        folder = found;
      } else {
        // A path can be both a listed file and somebody's parent: `docs` listed
        // as a removed file with a note, and `docs/a.md` listed under it. It
        // cannot be both, so it draws as the folder its children need — and it
        // carries over what the listing said about it: the entry's own state and
        // note, and the fact that a document stated it, which is what makes it
        // not implied. Without carrying, the one order draws a removed claim as
        // a fact; with it, entry order changes nothing.
        const carried: Leaf | null = found && !isFolder(found) ? found : null;
        folder = {
          path: segments.slice(0, index + 1).join("/"),
          name,
          depth: index,
          state: carried ? carried.state : "existing",
          note: carried ? carried.note : null,
          listed: carried !== null,
          children: new Map(),
        };
        nodes.set(folder.path, folder);
        level.set(name, folder);
      }
      level = folder.children;
    }
    return folder as Folder;
  };

  for (const entry of tree.entries ?? []) {
    const segments = entry.path.split("/").filter(Boolean);
    if (segments.length === 0) continue;
    const name = segments[segments.length - 1] as string;
    const path = segments.join("/");
    if (entry.type === "dir") {
      const folder = folderAt(segments);
      folder.state = entry.state;
      folder.note = entry.note ?? null;
      folder.listed = true;
      continue;
    }
    const parentPath = segments.length > 1 ? path.slice(0, path.lastIndexOf("/")) : "";
    const parent = parentPath ? nodes.get(parentPath) : undefined;
    const level =
      segments.length === 1
        ? roots
        : parent && isFolder(parent)
          ? parent.children
          : folderAt(segments, segments.length - 1).children;
    const found = level.get(name);
    if (found && isFolder(found)) {
      // The same claim arriving from the other side: the folder stands, and the
      // state and note the document listed are the ones it says.
      found.state = entry.state;
      found.note = entry.note ?? null;
      found.listed = true;
    } else if (!found) {
      const leaf: Leaf = {
        path,
        name,
        depth: segments.length - 1,
        state: entry.state,
        note: entry.note ?? null,
        leaf: true,
      };
      level.set(name, leaf);
      nodes.set(path, leaf);
    }
    // A Leaf already on the map is the same path listed twice; `Parse` refuses
    // duplicate paths, so the word already there is the document's own.
  }

  const rows: TreeRow[] = [];
  const walk = (level: Map<string, Row>) => {
    for (const row of [...level.values()].sort(rowOrder)) {
      const folder = isFolder(row);
      rows.push({
        path: row.path,
        name: row.name,
        depth: row.depth,
        type: folder ? "dir" : "file",
        state: row.state,
        note: row.note,
        hasChildren: folder && row.children.size > 0,
        implied: folder && !row.listed,
      });
      if (folder) walk(row.children);
    }
  };
  walk(roots);
  return rows;
}

/** The states the document names, plus any state its implied folders are drawn
 * in — the legend's source of truth, in `STATES` order. */
export function treeStatesDrawn(tree: Tree): State[] {
  const drawn = new Set<State>(tree.entries?.map((entry) => entry.state) ?? []);
  for (const row of buildTreeRows(tree)) {
    if (row.implied) drawn.add(row.state);
  }
  return STATES.filter((state) => drawn.has(state));
}

/** A row and the rows nested under it. */
export interface TreeBranch {
  row: TreeRow;
  children: TreeBranch[];
}

/**
 * The visible rows as a nesting, closed folders' subtrees left out.
 *
 * The drawing walks this. The words (`VisualList`) and `buildTreeRows` stay
 * flat, because a flat path list is what the document actually is.
 */
export function buildTreeBranches(rows: TreeRow[], closed: ReadonlySet<string>): TreeBranch[] {
  return buildBranchesFromVisible(visibleRows(rows, closed));
}

/** Build the nested drawing from an already-filtered flat listing. */
function buildBranchesFromVisible(rows: TreeRow[]): TreeBranch[] {
  const roots: TreeBranch[] = [];
  const open: { branch: TreeBranch; depth: number }[] = [];
  for (const row of rows) {
    const branch: TreeBranch = { row, children: [] };
    while (open.length > 0 && (open[open.length - 1] as { depth: number }).depth >= row.depth) {
      open.pop();
    }
    const parent = open[open.length - 1];
    if (parent) parent.branch.children.push(branch);
    else roots.push(branch);
    open.push({ branch, depth: row.depth });
  }
  return roots;
}

/** Rows a closed folder hides: the fold itself and everything under its path. */
export function visibleRows(rows: TreeRow[], closed: ReadonlySet<string>): TreeRow[] {
  const shown: TreeRow[] = [];
  let fold: string | null = null;
  for (const row of rows) {
    if (fold !== null) {
      if (row.path.startsWith(`${fold}/`)) continue;
      fold = null;
    }
    if (row.hasChildren && closed.has(row.path)) fold = row.path;
    shown.push(row);
  }
  return shown;
}

export interface TreeLensProps {
  tree: Tree;
  /** The document's title, carried into the region's accessible name. */
  title?: string;
  className?: string;
  /** Prefix for every test id in this lens; one per open document. */
  testid?: string;
}

export function TreeLens({ tree, title, className = "", testid = "visual" }: TreeLensProps) {
  const rows = useMemo(() => buildTreeRows(tree), [tree]);
  const [closed, setClosed] = useState<ReadonlySet<string>>(() => new Set());
  const reduceMotion = usePrefersReducedMotion();
  const lastDelay = Math.max(0, REVEAL_TOTAL_MS - REVEAL_MS);
  // Filter once and build the drawing from that same listing. The exported
  // helpers remain available for callers that need the flat or nested form.
  const visible = useMemo(() => {
    const shown = visibleRows(rows, closed);
    return { shown, branches: buildBranchesFromVisible(shown) };
  }, [rows, closed]);
  const { shown, branches } = visible;
  // The stagger counts from the flat listing, so a nested row lands where it
  // reads, not where it nests. Calculate each delay once per visible listing.
  const delays = useMemo(
    () =>
      new Map(
        shown.map((row, index) => [row.path, Math.min(index * REVEAL_STAGGER_MS, lastDelay)]),
      ),
    [shown, lastDelay],
  );
  // Depth indentation and the sanitized path in a children id are tree
  // properties, not per-render work. Keep them beside the rows they describe.
  const layouts = useMemo(
    () =>
      new Map(
        rows.map((row) => [
          row.path,
          {
            paddingLeft: row.depth * INDENT_PX + ROW_PAD_LEFT_PX,
            childrenId: row.hasChildren
              ? `${testid}-children-${row.path.replace(/[^\w.-]/g, "_")}`
              : "",
          },
        ]),
      ),
    [rows, testid],
  );
  const toggleFolder = useCallback((path: string) => {
    setClosed((current) => {
      const next = new Set(current);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });
  }, []);
  // A folder gets one stable handler for its lifetime, rather than a new
  // closure on every row on every render.
  const toggleHandlers = useMemo(() => {
    const handlers = new Map<string, () => void>();
    for (const row of rows) {
      if (row.hasChildren) {
        const path = row.path;
        handlers.set(path, () => toggleFolder(path));
      }
    }
    return handlers;
  }, [rows, toggleFolder]);
  const implied = useMemo(
    () => rows.reduce((count, row) => count + (row.implied ? 1 : 0), 0),
    [rows],
  );
  const listed = useMemo(() => (tree.entries ?? []).length, [tree]);

  if (shown.length === 0) {
    return (
      <p
        data-testid={`${testid}-tree-empty`}
        className={`p-[10px] font-mono text-[11px] text-muted ${className}`}
      >
        This document lists no paths.
      </p>
    );
  }

  // Every row rides the same reveal, counted from its place in the listing and
  // capped so the last one lands inside REVEAL_TOTAL_MS. A re-render does not
  // replay it: the DOM node persists, and a CSS animation runs once per node.
  const hidden = rows.length - shown.length;
  const renderContext = { delays, layouts, toggleHandlers, closed, reduceMotion, testid };

  return (
    <div className={className}>
      <style>{`
        @keyframes visuals-tree-reveal {
          from { opacity: 0; transform: translateY(${REVEAL_RISE_PX}px); }
          to { opacity: 1; transform: none; }
        }
        .visuals-reveal {
          animation: visuals-tree-reveal ${REVEAL_MS}ms ease-out both;
        }
      `}</style>
      <div
        role="group"
        aria-label={`Visual tree${title ? ` — ${title}` : ""}${tree.root ? ` under ${tree.root}` : ""}. The list view says the same thing in words.`}
        data-testid={`${testid}-tree`}
        className="overflow-x-auto"
      >
        {tree.root ? (
          <div
            data-testid={`${testid}-tree-root`}
            className="flex h-[26px] items-center gap-[6px] border-b border-line font-mono text-[12.5px] font-semibold text-ink"
            style={{ paddingLeft: ROW_PAD_LEFT_PX }}
          >
            {/* The root is never closed — the rows under it are the whole
                listing — so its caret sits in the expanded state, rotated the
                same 90° an open folder rotates its own, in the same reserved
                column every row reserves. */}
            <span
              aria-hidden
              className={`inline-block text-center text-[10px] ${CARET_COLUMN_CLASS}`}
              style={{ transform: "rotate(90deg)" }}
            >
              {"\u25B8"}
            </span>
            {tree.root}
          </div>
        ) : null}
        <ul className="m-0 list-none p-0">
          {branches.map((branch) => renderTreeBranchRow(branch, renderContext))}
        </ul>
      </div>
      <p
        className="mt-[6px] font-mono text-[10.5px] text-faint"
        data-testid={`${testid}-tree-hint`}
      >
        {`${listed} paths${implied > 0 ? ` · ${implied} folders implied` : ""}${
          hidden > 0 ? ` · ${hidden} hidden by closed folders` : ""
        }`}
      </p>
    </div>
  );
}

interface TreeRenderContext {
  /** Precomputed reveal delay for every visible row. */
  delays: ReadonlyMap<string, number>;
  /** Precomputed indentation and children id for every tree row. */
  layouts: ReadonlyMap<string, { paddingLeft: number; childrenId: string }>;
  /** Stable folder toggle handlers, keyed by path. */
  toggleHandlers: ReadonlyMap<string, () => void>;
  closed: ReadonlySet<string>;
  reduceMotion: boolean;
  testid: string;
}

/** One row, and the list of rows the folder it names contains. Rendering
 * this as a plain function avoids a React component fiber for every row. */
function renderTreeBranchRow(branch: TreeBranch, context: TreeRenderContext) {
  const { delays, layouts, toggleHandlers, closed, reduceMotion, testid } = context;
  const row = branch.row;
  const style = STATE_STYLE[row.state];
  const delay = delays.get(row.path) ?? 0;
  const layout = layouts.get(row.path)!;
  const fold = row.hasChildren && closed.has(row.path);
  const childrenId = layout.childrenId;
  return (
    <li
      key={row.path}
      data-testid={`${testid}-entry-${row.path}`}
      data-state={row.state}
      className={`min-w-0 ${reduceMotion ? "" : "visuals-reveal"}`}
      style={reduceMotion ? undefined : { animationDelay: `${delay}ms` }}
    >
      <div
        className="flex min-w-0 flex-wrap items-baseline gap-x-[6px] border-b border-line-soft py-[3px] pr-[6px] last:border-b-0"
        style={{ paddingLeft: layout.paddingLeft }}
      >
        {row.hasChildren ? (
          <Button
            variant="ghost"
            compact
            data-testid={`${testid}-toggle-${row.path}`}
            aria-expanded={!fold}
            // Only names the children list when it is on the page: a reference
            // to an id that is not rendered is a broken relationship, not a
            // collapsed one.
            aria-controls={fold ? undefined : childrenId}
            aria-label={`${fold ? "Show" : "Hide"} the contents of ${row.name}/`}
            onClick={toggleHandlers.get(row.path)}
            className={`self-center min-w-0 px-0 text-[10px] ${CARET_COLUMN_CLASS} max-[560px]:h-[44px] max-[560px]:min-w-[44px]`}
          >
            <span
              aria-hidden
              className="inline-block"
              style={{ transform: fold ? undefined : "rotate(90deg)" }}
            >
              {"\u25B8"}
            </span>
          </Button>
        ) : (
          // The same column, reserved: a file row that skipped it would indent
          // its name away from the folders it sits beside.
          <span aria-hidden className={`inline-block ${CARET_COLUMN_CLASS}`} />
        )}
        <span
          className={`min-w-0 break-all font-mono text-[12.5px] leading-[17px] ${
            row.type === "dir" ? "font-semibold" : ""
          } ${style.text} ${style.textExtra}`}
          data-testid={`${testid}-entry-name-${row.path}`}
        >
          {row.name}
          {row.type === "dir" ? "/" : ""}
        </span>
        <span
          className={`shrink-0 rounded-[2px] px-[4px] font-mono text-[9.5px] leading-[15px] font-semibold uppercase tracking-[.03em] ${style.tag}`}
          data-testid={`${testid}-entry-state-${row.path}`}
        >
          {row.state}
        </span>
        {row.implied ? (
          <span
            className="shrink-0 font-mono text-[9.5px] leading-[15px] text-faint"
            data-testid={`${testid}-entry-implied-${row.path}`}
          >
            implied
          </span>
        ) : null}
        {row.note ? (
          <span
            className="min-w-0 text-[12px] leading-[16px] text-muted"
            data-testid={`${testid}-entry-note-${row.path}`}
          >
            {row.note}
          </span>
        ) : null}
      </div>
      {branch.children.length > 0 && !fold ? (
        <ul id={childrenId} className="m-0 list-none p-0">
          {branch.children.map((child) => renderTreeBranchRow(child, context))}
        </ul>
      ) : null}
    </li>
  );
}
