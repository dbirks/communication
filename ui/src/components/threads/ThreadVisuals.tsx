/**
 * Thread rail — the SHOWS section (ADR-0097 § 2, § 3, § 4; goal V2): the visual
 * documents the agents published in this conversation, listed beside Artifacts,
 * each openable in place with the lens it carries, its revision history and its
 * staleness answer.
 *
 * The rail is drawn entirely out of the two browser reads: the conversation's
 * list (`GET /api/v1/conversations/{id}/visuals`) and, for the one document that
 * is open, that document's body at one revision
 * (`GET /api/v1/visuals/{id}?revision=N`). Nothing is fetched for a document
 * nobody opened — a body is up to 256 KiB of agent-authored JSON, and the list
 * exists precisely so a rail does not pay for it (ADR-0097 § 2). What does reach
 * the screen goes through `visualDocFrom` and then through
 * `components/visuals/VisualView`, which keeps every agent string a React text
 * node (V-D1): the rail owns no renderer and no markup path of its own.
 *
 * Four behaviours the brief fixes, and where each comes from:
 *
 * - **The section is hidden when there is nothing to show.** § 2's read answers
 *   `visuals: []` for a thread with nothing drawn, and § 4's profile flag is not
 *   a fact a session read exposes (`AgentProfile` in `api/openapi.yaml` carries no
 *   `visuals_enabled`), so the honest proxy is the list itself: an empty list, or
 *   a `404` — which is what a replica predating ADR-0097 answers for an unregistered
 *   route and what the route itself answers when the thread is not the caller's —
 *   renders nothing at all, heading included. A chat with no visuals looks exactly
 *   like a chat with no visuals. A *failed refresh* over rows already on screen is
 *   the other case: the rows stay (they are the last read, and the last read was
 *   true once) with one inline line saying the refresh did not land.
 * - **Opened as a dialog at every width — a wide one from `md` up.** A visual
 *   document is drawn in the shell's own `ds/Sheet`: `role="dialog"`,
 *   `aria-modal`, focus moved in and returned to the row that opened it, focus
 *   trapped against the covered list, and the list itself `inert` while it is
 *   up. Below `md` that was always the rule — the section lives inside a 22rem
 *   drawer and a graph does not fit a drawer. At `md` and up it became the rule
 *   too for the same reason in a new costume: the rail column is still too
 *   narrow for a graph to read (one node of five visible, edges running off the
 *   frame, “fit” fitting to a frame the drawer set rather than to the drawing),
 *   so the dialog opens wide — `min(1100px, 92vw)` across, and for a graph a
 *   canvas that fills `min(820px, 88vh)` of height, so the fit the lens computes
 *   is the fit against the dialog frame and “fit” shows every node. The list
 *   stays in the rail behind it at every width. A tree — rows of words, not a
 *   canvas — keeps the dialog's natural height, capped at the same box.
 *   Escape and Back close the opened document before either closes the chat. The
 *   rail claims the key for its own boxes — for a keypress that comes out of one of
 *   them, out of anything inside them (the dialog's panel, and the `role="dialog"`
 *   frame `ds/Sheet` portals the panel into), or out of anything ABOVE them, which
 *   is the case that matters: the `inert` list blurs the row that opened the dialog,
 *   so the keypress that follows belongs to `document.body`. The handler is
 *   registered on the rail's boxes AND on `document`, both in the BUBBLE phase — not
 *   at the window, and it never stops propagation — so it fires before the details
 *   sheet's window listener (which then respects the `preventDefault`) while a menu
 *   that owns the key, a control outside this rail, or a keypress that began in
 *   some other layer keeps the key for itself.
 *   The rail also returns focus to the row that opened the document when the
 *   document closes: `ds/Sheet` gives focus back to whatever was focused when the
 *   dialog mounted, and the browser's blur of a focused row inside the just-
 *   `inert` list can make that `body` — at any width — so the sheet's own return
 *   lands nowhere and the rail performs the last, aimed one.
 * - **Refreshed by the journal, not by a timer.** § 3 journals `visual.created` and
 *   `visual.revised` with the conversation id, and ADR-0097 § 4 explicitly rules out
 *   a background refresh, so the rail polls nothing: `refetchInterval` is off and
 *   `refetchOnWindowFocus` stays. The two names are in `api/events.ts`
 *   `M2_EVENT_TYPES` — the vocabulary the chat's own stream subscribes to — and
 *   `useConversationSession` answers each one with `invalidateConversationVisuals`,
 *   which dirties this list and the open document's body and nothing else. The list
 *   key also sits under `queryKeys.conversation(id)`, so the invalidation every
 *   state-bearing frame already performs refetches this rail at the turn boundary
 *   too — the publish-time frame is what narrows that gap to the publish itself.
 * - **One revision on screen at a time.** Opening a document always starts at its
 *   head: the revision picked for one document never rides over to the next (a rail
 *   that asked the wire for a revision the history does not hold is answered the
 *   same `404` as an unknown document, and the reader would be told the visual could
 *   not be loaded when the truth is that the rail asked for a revision it had no
 *   right to ask for). Switching revisions keeps the previous body drawn — see
 *   `useVisualRead`'s `placeholderData` — under a live-region line that says the new
 *   one is on its way.
 */
import { useCallback, useEffect, useRef, useState, type Ref } from "react";
import { IconArrowLeft } from "@tabler/icons-react";
import { Alert } from "../ds/Alert";
import { Button } from "../ds/Button";
import { Sheet } from "../ds/Sheet";
import { formatAge } from "../../lib/format";
import { VisualView } from "../visuals/VisualView";
import {
  useConversationVisuals,
  useVisualRead,
  visualDocFrom,
  visualHeadIsStale,
  visualRevisionLabel,
  visualRevisionOptions,
  visualRowIsStale,
  visualRows,
  visualsErrorDetail,
  visualsReadIsAbsence,
  type VisualRow,
} from "../../lib/visuals";

/** The heading class the section shares with Artifacts (identity contract: one
 * label style for every section of the rail). */
const SHOWS_HEADING_CLASS =
  "font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted";

export interface ThreadVisualsProps {
  conversationId: string;
  /** The element `ChatThread` scrolls into view when the header opens the section. */
  anchorRef?: Ref<HTMLDivElement>;
}

export function ThreadVisuals({ conversationId, anchorRef }: ThreadVisualsProps) {
  const query = useConversationVisuals(conversationId);
  const rows = visualRows(query.data);
  const [openId, setOpenId] = useState<string | null>(null);
  // The revision on screen; `null` is the head, so a document that moved while
  // it was open moves on screen too rather than freezing on what was first read.
  const [revision, setRevision] = useState<number | null>(null);
  // A row's Stale tag outlives its document: the flag is a fact about the head
  // revision that only a read ever answers (§ 4), so the rail remembers what the
  // last read said for every document id it has read, for the life of the view.
  // A later read that says fresh takes the tag back.
  const [staleIds, setStaleIds] = useState<ReadonlySet<string>>(() => new Set());

  const close = useCallback(() => {
    setOpenId(null);
    setRevision(null);
  }, []);

  // The row that opened the document, and the document that row opened: the pair
  // the focus return needs. Captured here rather than read back off the dialog,
  // because the row is inside the list the dialog makes `inert`.
  const railBoxRef = useRef<HTMLDivElement | null>(null);
  const openerRef = useRef<HTMLElement | null>(null);
  const openFrom = useCallback((row: VisualRow) => {
    openerRef.current =
      railBoxRef.current?.querySelector<HTMLElement>(`[data-visual-id="${row.id}"]`) ?? null;
    setRevision(null);
    setOpenId(row.id);
  }, []);

  // Focus goes back where the reader left it. This runs AFTER the dialog's own
  // return of focus (a parent effect, and the child's cleanup has already run), so
  // it is the last word — which is what it needs to be, since with the list inert
  // the dialog's return can aim at a row the list had just blurred.
  const previousOpenId = useRef<string | null>(null);
  useEffect(() => {
    const was = previousOpenId.current;
    previousOpenId.current = openId;
    if (was === null || openId !== null) return;
    const opener = openerRef.current;
    openerRef.current = null;
    if (opener !== null && opener.isConnected) opener.focus();
  }, [openId]);

  useEffect(() => {
    setOpenId(null);
    setRevision(null);
    setStaleIds(new Set());
  }, [conversationId]);

  const read = useVisualRead(openId, revision);

  useEffect(() => {
    const data = read.data;
    // A placeholder carried across a switch belongs to another document; the
    // answer remembered for one document is never the answer for another.
    if (!data || data.document.id !== openId) return;
    const stale = visualHeadIsStale(data, data.document.head_revision);
    setStaleIds((current) => {
      if (current.has(data.document.id) === stale) return current;
      const next = new Set(current);
      if (stale) next.add(data.document.id);
      else next.delete(data.document.id);
      return next;
    });
  }, [read.data, openId]);

  useEffect(() => {
    setOpenId((current) => (current && rows.some((row) => row.id === current) ? current : null));
  }, [rows]);

  // Escape, scoped to this rail: see the header's second bullet for the whole
  // rule. The details sheet's window listener sees the key and respects the
  // preventDefault; a `ds/Menu` that owns the key keeps it (it listens on
  // `document`, and a menu that has focus is not inside this rail); and a keypress
  // from a control outside this rail is not this section's to take.
  const attachEscapeHost = useEscapeWithinRail(openId !== null, close);

  // Two refs on one element: the rail box is the Escape host AND the anchor
  // `ChatThread` scrolls into view, so one callback owns both. `ds/Sheet` portals
  // the opened document out of this box, which is why the document takes the same
  // attach callback for its own box below.
  const setRailBox = useCallback(
    (node: HTMLDivElement | null) => {
      railBoxRef.current = node;
      attachEscapeHost(node);
      if (typeof anchorRef === "function") anchorRef(node);
      else if (anchorRef && typeof anchorRef === "object") anchorRef.current = node;
    },
    [attachEscapeHost, anchorRef],
  );

  // A rail with nothing on it is not a section: the heading would be a label over
  // an absence, and ADR-0097 § 2 is explicit that an empty thread is what an
  // empty thread always looked like. A refused REFRESH over rows the cache still
  // holds is the opposite case — the rows were true once, so they stay on screen
  // with one honest line about the read that did not land.
  const failedWithoutRows = query.isError && query.data === undefined;
  const hidden =
    (query.isSuccess && rows.length === 0) ||
    (failedWithoutRows && visualsReadIsAbsence(query.error));
  if (hidden) return null;

  const openRow = rows.find((row) => row.id === openId);

  return (
    <div
      ref={setRailBox}
      id="chat-details-shows"
      data-testid="shows-rail"
      inert={openId !== null ? true : undefined}
      className="min-w-0 space-y-2"
    >
      <h3 className={SHOWS_HEADING_CLASS} data-testid="shows-heading">
        Shows
      </h3>

      {query.isPending ? (
        <p className="text-[12.5px] text-muted">Loading this thread&apos;s shows…</p>
      ) : failedWithoutRows ? (
        <div data-testid="shows-rail-error" className="space-y-2">
          <Alert state="failed" label="FAILED" role="alert">
            {visualsErrorDetail(query.error)}
          </Alert>
          <Button compact className="max-md:min-h-[44px]" onClick={() => void query.refetch()}>
            Retry
          </Button>
        </div>
      ) : rows.length === 0 ? null : (
        <ul className="min-w-0 space-y-[4px]" data-testid="thread-visuals">
          {rows.map((row) => (
            <li key={row.id}>
              <ThreadVisualRow
                row={row}
                open={row.id === openId}
                stale={visualRowIsStale(row, read.data, row.head_revision) || staleIds.has(row.id)}
                onToggle={() => (row.id === openId ? close() : openFrom(row))}
              />
            </li>
          ))}
        </ul>
      )}

      {query.isError && query.data !== undefined ? (
        <p
          className="flex flex-wrap items-center gap-[6px] text-[11.5px] text-st-waiting-pale-fg"
          role="status"
          data-testid="shows-rail-note"
        >
          Couldn&apos;t refresh — showing the last read.
          <Button compact onClick={() => void query.refetch()}>
            Retry
          </Button>
        </p>
      ) : null}

      {openId === null || openRow === undefined ? null : (
        <ThreadVisualDocument
          visualId={openId}
          title={openRow.title}
          lens={openRow.lens}
          revision={revision}
          read={read}
          onRevision={setRevision}
          onClose={close}
          attachEscapeHost={attachEscapeHost}
        />
      )}
    </div>
  );
}

/**
 * A `keydown` listener in the BUBBLE phase that closes the opened document and
 * nothing else. It is registered on:
 *
 * - every box the rail attaches through the returned ref (the rail box, and the
 *   opened-document box, which on phone rides in a portal), and the `role="dialog"`
 *   frame `ds/Sheet` portals that box into — the sheet focuses its own frame when
 *   the panel has no control yet, and a key that comes out of the frame is this
 *   document's key;
 * - `document`, for the one case no element of this rail can catch: the keypress
 *   that arrives with focus on `document.body`, which is where the browser leaves
 *   the keyboard when the `inert` list blurs the row that opened the dialog.
 *
 * It never stops propagation, so the details sheet's own window listener still
 * sees the key — and respects the `preventDefault` this handler performs. It bails
 * on an event a menu already owns (a `ds/Menu` panel closes itself on Escape), on a
 * key some control already consumed, and on a keypress that came out of a control
 * outside this rail — that key belongs to the control holding focus.
 *
 * Returns the ref-callback the boxes attach through.
 */
function useEscapeWithinRail(
  active: boolean,
  onClose: () => void,
): (node: HTMLElement | null) => void {
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  const nodes = useRef(new Set<HTMLElement>());
  const binder = useRef<{
    add: (node: HTMLElement) => void;
    drop: (node: HTMLElement) => void;
  } | null>(null);

  useEffect(() => {
    if (!active) return;
    /** Does this keypress belong to the opened document? */
    const owns = (target: EventTarget | null): boolean => {
      // A key dispatched at the window or the document itself (the shape a test
      // fires, and the shape nothing a person types has) is not this rail's.
      if (!(target instanceof Element)) return false;
      // A `ds/Menu` that is open closes itself on Escape; it owns the key.
      if (target.closest('[role="menu"]') !== null) return false;
      for (const node of nodes.current) {
        // Out of the rail's own box, or out of anything inside it.
        if (node === target || node.contains(target)) return true;
        // Out of anything the rail's box sits INSIDE: the dialog frame around the
        // portaled panel, and, at the root of every path, the `document.body` a
        // blurred keyboard falls back to.
        if (target.contains(node)) return true;
      }
      return false;
    };
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented || !owns(event.target)) return;
      event.preventDefault();
      closeRef.current();
    };
    const targetsFor = (node: HTMLElement): EventTarget[] => {
      const frame = node.closest('[role="dialog"], [role="alertdialog"]');
      return frame && frame !== node ? [node, frame] : [node];
    };
    // The dialog frame is an `Element`, so the typed listener travels as the
    // generic one `EventTarget.addEventListener` asks for.
    const listener = onKeyDown as EventListener;
    binder.current = {
      add: (node) => {
        for (const target of targetsFor(node)) target.addEventListener("keydown", listener);
      },
      drop: (node) => {
        for (const target of targetsFor(node)) target.removeEventListener("keydown", listener);
      },
    };
    for (const node of nodes.current) binder.current.add(node);
    // The `document` registration is what catches a keypress whose target is
    // `document.body`: an event that starts at the body never reaches an element
    // inside it, and the details sheet's window listener is next in line to close
    // the whole sheet with the document still open on it.
    document.addEventListener("keydown", onKeyDown);
    return () => {
      for (const node of nodes.current) binder.current?.drop(node);
      document.removeEventListener("keydown", onKeyDown);
      binder.current = null;
    };
  }, [active]);

  return useCallback((node: HTMLElement | null) => {
    if (node instanceof HTMLElement) {
      // A box arriving is also the moment to sweep the boxes that left: React
      // detaches a ref while the node it spoke for may still be in the tree, so a
      // swap (inline panel to portaled dialog, or back) can leave a box that is on
      // its way out standing in the set.
      for (const held of Array.from(nodes.current)) {
        if (held === node || held.isConnected) continue;
        binder.current?.drop(held);
        nodes.current.delete(held);
      }
      if (nodes.current.has(node)) return;
      nodes.current.add(node);
      binder.current?.add(node);
      return;
    }
    // A null call is a box leaving the tree — the opened document closing, or the
    // dialog swapping presentations. Drop whatever it detached, keeping the set
    // to the boxes actually on screen.
    for (const held of nodes.current) {
      if (held.isConnected) continue;
      binder.current?.drop(held);
      nodes.current.delete(held);
    }
  }, []);
}

/**
 * One rail row: the document's own title, the lens that draws it, how many
 * revisions it has reached, how old the head is, and — only where a read (or a
 * later replica) said so — a Stale tag in the waiting colour. The row is a
 * toggle and not a link: opening draws the document inside this rail, and
 * `aria-expanded` is the fact a screen reader gets.
 */
export function ThreadVisualRow({
  row,
  open,
  stale,
  onToggle,
}: {
  row: VisualRow;
  open: boolean;
  /** The wire's answer for the head revision — a read this rail performed (§ 4),
   * remembered across the document opening and closing. */
  stale: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      aria-expanded={open}
      onClick={onToggle}
      data-testid="thread-visual-row"
      data-visual-id={row.id}
      className="flex min-h-[34px] w-full min-w-0 items-center gap-[9px] rounded-[3px] border border-line bg-surface px-[10px] text-left hover:border-line-strong focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent max-md:min-h-[44px]"
    >
      <span className="min-w-0 truncate text-[12.5px] font-semibold">{row.title}</span>
      <span className="shrink-0 font-mono text-[10.5px] uppercase tracking-[.06em] text-muted">
        {row.lens === "graph" ? "Graph" : "Tree"}
      </span>
      <span className="shrink-0 font-mono text-[10.5px] text-faint">rev {row.head_revision}</span>
      {stale ? (
        <span
          className="shrink-0 rounded-[3px] bg-st-waiting-tag px-[4px] py-[1px] font-mono text-[10.5px] text-st-waiting-tag-fg"
          data-testid="thread-visual-stale"
        >
          Stale
        </span>
      ) : null}
      <span className="ml-auto shrink-0 font-mono text-[10.5px] text-faint">
        {formatAge(row.updated_at)} ago
      </span>
    </button>
  );
}

export interface ThreadVisualDocumentProps {
  visualId: string;
  /** The rail's own words for this document — the dialog's accessible name, and
   * it is on screen before any body has been read. */
  title: string;
  /** The row's lens, known from the list before any body is read: a graph gets
   * the dialog sized as a canvas (a box that fills `min(820px, 88vh)` from `md`
   * up, so the fit the lens computes is computed against the dialog frame); a
   * tree — words, not a canvas — keeps the dialog's natural height. */
  lens: "graph" | "tree";
  revision: number | null;
  read: ReturnType<typeof useVisualRead>;
  onRevision: (revision: number) => void;
  onClose: () => void;
  /** Escape host (see `useEscapeWithinRail`) — the box that owns the key. */
  attachEscapeHost?: (node: HTMLElement | null) => void;
}

/**
 * The opened document, in the shell's dialog at every width: the revision
 * switcher, then `VisualView` drawing the body under the document's own test id
 * (`visual-<id>`, so two documents open in one chat own two of everything),
 * then the staleness line. From `md` up the dialog is wide
 * (`min(1100px, 92vw)`) and a graph's canvas fills its height
 * (`min(820px, 88vh)`) — a graph opened in the rail's own column was one node
 * of five and edges running off the drawer; opened in this frame it fits, and
 * it re-fits when the frame resizes. Below `md` the dialog is the phone sheet
 * it was, sized by the same rules the shell gives every sheet.
 *
 * The switcher is a real `<select>` over the history that travelled with the body
 * — every option is a revision the document names, so switching can never ask for
 * a number that answers `404` — and its label says `Revision N of M`, which is
 * the pair of facts a reader comparing revisions needs. It is the ONLY place the
 * count is said: the document card under it used to repeat the same label as its
 * own meta line, and a dialog showing "Revision 1 of 1" twice said it twice for
 * nothing. The staleness marker belongs to the revision on screen, not to the
 * head: a reader looking at revision 1 is being told about revision 1 — and the
 * line under the document ("This view may be out of date…") is where it is said.
 *
 * The numbers name what is DRAWN, never what is merely asked for: mid-switch the
 * previous body stays on screen (`useVisualRead`'s placeholder, so the lens keeps
 * its mode and the graph keeps its pan) beside a live-region line that says the
 * revision the reader chose is on its way.
 */
export function ThreadVisualDocument({
  visualId,
  title,
  lens,
  revision,
  read,
  onRevision,
  onClose,
  attachEscapeHost,
}: ThreadVisualDocumentProps) {
  const isGraph = lens === "graph";
  // A placeholder carried across a switch belongs to whichever document was open
  // before: drawing it under another document's id would put one visual's graph
  // inside another's frame.
  const view = read.data && read.data.document.id === visualId ? read.data : null;
  const options = visualRevisionOptions(view ?? undefined);
  const shown = view?.revision.revision ?? null;
  const total = view?.revisions.length ?? 0;
  const onScreen = view?.revisions.find((entry) => entry.revision === shown);
  const stale = (onScreen?.stale ?? view?.revision.stale) === true;
  const doc = view ? visualDocFrom(view.revision.body) : null;
  // The body on screen is not (yet) the revision the reader chose: `useVisualRead`
  // holds the last body so the document never blanks between two revisions.
  const switching = view !== null && revision !== null && shown !== revision;
  const loading = view === null || switching;
  const refusedSchema = view?.revision.body.schema;
  const newerFormat = typeof refusedSchema === "string" && refusedSchema.startsWith("visual-doc/");

  const panel = (
    <div
      ref={attachEscapeHost}
      data-testid="thread-visual-document"
      className={
        isGraph ? "min-w-0 space-y-2 md:flex md:min-h-0 md:flex-1 md:flex-col" : "min-w-0 space-y-2"
      }
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-[8px] gap-y-[6px]">
        <Button
          compact
          className="max-md:min-h-[44px]"
          onClick={onClose}
          data-testid="thread-visual-close"
        >
          <IconArrowLeft size={14} stroke={1.5} aria-hidden="true" />
          Back
        </Button>
        <span
          className="ml-auto min-w-0 font-mono text-[10.5px] text-faint"
          data-testid="thread-visual-count"
        >
          {shown === null ? "…" : visualRevisionLabel(shown, total)}
        </span>
        <label className="flex min-w-0 items-center gap-[6px] font-mono text-[10.5px] text-muted">
          <span>Revision</span>
          <select
            aria-label="Revision of this visual"
            value={shown ?? ""}
            disabled={options.length === 0 || read.isPending}
            onChange={(event) => {
              const next = Number(event.target.value);
              if (Number.isInteger(next) && next >= 1) onRevision(next);
            }}
            className="min-h-[28px] max-w-[9rem] rounded-[3px] border border-line-strong bg-surface px-[6px] font-mono text-[11px] text-ink focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent max-md:min-h-[44px]"
          >
            {options.length === 0 ? <option value="">loading…</option> : null}
            {options.map((entry) => (
              <option key={entry.revision} value={entry.revision}>
                Revision {entry.revision}
                {entry.revision === view?.document.head_revision ? " (head)" : ""}
                {entry.stale ? " — out of date" : ""}
              </option>
            ))}
          </select>
        </label>
      </div>

      {loading ? (
        <p
          className="text-[12.5px] text-muted"
          role="status"
          aria-live="polite"
          data-testid="thread-visual-loading"
        >
          {switching ? `Loading revision ${revision}…` : "Loading this visual…"}
        </p>
      ) : null}

      {read.isError ? (
        <p
          className="text-[12.5px] text-st-failed-tag-fg"
          role="alert"
          data-testid="thread-visual-error"
        >
          × This visual could not be loaded. {visualsErrorDetail(read.error)}
        </p>
      ) : null}

      {view && doc === null ? (
        <p className="text-[12.5px] text-muted" data-testid="thread-visual-refused">
          {newerFormat
            ? `This view uses a newer format than this build can draw — its schema reads ${JSON.stringify(refusedSchema)}, so nothing is rendered for it.`
            : `This document is not a visual this build can draw (its schema reads ${JSON.stringify(refusedSchema ?? null)}), so nothing is rendered for it.`}
        </p>
      ) : null}

      {doc ? (
        <VisualView
          doc={doc}
          testid={`visual-${visualId}`}
          headingLevel={4}
          className={isGraph ? "max-w-full md:min-h-0 md:flex-1" : "max-w-full"}
          fill={isGraph}
        />
      ) : null}

      {stale ? (
        <p
          className="text-[12.5px] text-st-waiting-pale-fg"
          data-testid="thread-visual-stale-marker"
        >
          This view may be out of date — the agent changed files after publishing it.
        </p>
      ) : null}
    </div>
  );

  return (
    <Sheet
      onClose={onClose}
      // The rail owns Escape itself (see `useEscapeWithinRail`) so the document
      // closes before the details sheet this one opened from; `ds/Sheet` would
      // otherwise close both on the same keypress.
      ignoreEsc
      ariaLabel={title}
      testid="thread-visual-dialog"
      widthClassName="w-full md:w-[min(1100px,92vw)]"
      panelClassName={
        isGraph
          ? "p-[12px] max-md:p-[12px] md:h-[min(820px,88vh)] md:flex md:flex-col"
          : "p-[12px] max-md:p-[12px] md:max-h-[min(820px,88vh)]"
      }
      backdropProps={{ "data-testid": "thread-visual-backdrop" }}
    >
      {panel}
    </Sheet>
  );
}
