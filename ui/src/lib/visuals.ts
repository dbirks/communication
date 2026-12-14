/**
 * The browser door of ADR-0097 § 2 in one place: the two cookie reads a chat
 * needs to draw its **Shows** rail, the keys they are cached under, the
 * narrowing that turns a served body into something a lens may draw, and the
 * invalidation a live-update hook will call.
 *
 * Why the reads are two and not one (`api/openapi.yaml`, ADR-0097 § 2): the list
 * route answers closed summary rows — `id`, `title`, `lens`, `head_revision`,
 * `updated_at` — and carries no body, which is the rule that keeps an
 * agent-authored picture out of a payload the journal can replay. The body, the
 * whole revision history and the advisory `stale` answer travel together on the
 * single-document read, so a revision switcher pays one round trip for the
 * history it is about to offer rather than one per revision.
 *
 * Three facts about the wire a caller has to live with, recorded here rather than
 * discovered at the screen:
 *
 * - **The list row carries no staleness answer today.** `VisualDocument` is
 *   `additionalProperties: false` and names no `stale` member, so the rail can
 *   only mark a row Stale from a read it performed (§ 4's flag is computed on the
 *   read), plus from a member a later replica starts serving on the row itself.
 *   `visualRowIsStale` reads both and infers nothing: an unread document is not
 *   a fresh document, it is an unknown one, and unknown never draws a tag.
 * - **The live update rides the conversation stream, not a timer.** § 3 journals
 *   `visual.created` and `visual.revised` with a `conversation_id` (the Go
 *   constants at `internal/events/events.go:2329-2332`), the conversation stream
 *   filters by that column (`internal/store/postgres/events.go:71`), and the
 *   client now listens for both names (`VISUAL_EVENT_TYPES` below, joined to
 *   `api/events.ts` `M2_EVENT_TYPES` so the `EventSource` delivers them).
 *   `invalidateConversationVisuals` is what that listener calls — see
 *   `useConversationSession.ts` — and ADR-0097 § 4's "no background refresh" is
 *   honoured: the rail polls nothing, it refetches on those frames and on the
 *   window's own focus return.
 * - **The rail's key already sits under the conversation prefix.**
 *   `conversationVisualsKey` is `["conversation", id, "visuals"]`, a child of
 *   `queryKeys.conversation(id)` (`api/queries.ts:69`), so the one
 *   `invalidateConversation()` every state-bearing frame already performs covers
 *   this rail too: turn boundaries, which is when agents publish, are a second
 *   path to the same refetch. The two names above are what make the refresh
 *   land *at* the publish instead of at the end of the turn that made it.
 */
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { ApiError, apiFetch, problemOf } from "../api/client";
import type { components } from "../api/schema";
import type { EventEnvelope } from "../api/types";
import { STATES, type VisualDoc } from "../components/visuals/types";

export type VisualDocument = components["schemas"]["VisualDocument"];
export type VisualList = components["schemas"]["VisualList"];
export type VisualRead = components["schemas"]["VisualRead"];
/** One member of the read's `revisions[]`: a number, a date, a flag, no body. */
export type VisualRevisionSummary = VisualRead["revisions"][number];

/**
 * A list row as the rail reads it: the closed `VisualDocument` schema plus the
 * advisory `stale` member § 4's flag would need on a summary row someday.
 * Nothing here claims the server sends `stale` today; `visualRowIsStale` reads
 * it if it arrives and reads nothing when it does not.
 */
export type VisualRow = VisualDocument & { stale?: boolean };

/**
 * ADR-0097 § 3's two journal rows, spelled exactly as `internal/events/events.go`
 * emits them (`TypeVisualCreated`, `TypeVisualRevised`). Both carry
 * `conversation_id` and `payload.document_id`, which is the pair a listener needs
 * to dirty exactly the reads one chat's rail is drawn from. They join
 * `api/events.ts` `M2_EVENT_TYPES` — the list the conversation `EventSource`
 * registers — and `invalidateConversationVisuals` is the answer to them.
 */
export const VISUAL_EVENT_TYPES: readonly string[] = ["visual.created", "visual.revised"];

/** The rail's cache key, and one document-at-one-revision's. */
export const conversationVisualsKey = (conversationId: string) =>
  ["conversation", conversationId, "visuals"] as const;

export const visualReadKey = (visualId: string, revision: number | null) =>
  ["visual", visualId, revision ?? "head"] as const;

/** The rail's rows: `[]` for a thread with nothing drawn, never null. */
export function visualRows(list: VisualList | undefined): VisualRow[] {
  const rows = list?.visuals;
  return Array.isArray(rows) ? (rows as VisualRow[]) : [];
}

/**
 * Whether one row may wear the Stale tag: the wire's own answer when the row
 * carries one, else the answer the document's read gave for its head. `false`
 * for a row nothing has read (see the module comment).
 */
export function visualRowIsStale(
  row: VisualRow,
  read: VisualRead | undefined,
  headRevision: number,
): boolean {
  if (row.stale === true) return true;
  if (!read || read.document.id !== row.id) return false;
  return visualHeadIsStale(read, headRevision);
}

/**
 * The head revision's staleness, read off the history the body travelled with.
 * A read that names no head in its own history (a short list, which the schema
 * forbids but a replica may still answer) falls back to the flag on the body it
 * returned, which is the same answer for the same revision.
 */
export function visualHeadIsStale(read: VisualRead, headRevision: number): boolean {
  const head = read.revisions.find((entry) => entry.revision === headRevision);
  return (head?.stale ?? read.revision.stale) === true;
}

/**
 * The switcher's options: every revision the read named, newest first, whatever
 * revision the read itself returned. A document published once gets one option
 * and a switcher that cannot move, which is the truth about its history.
 */
export function visualRevisionOptions(read: VisualRead | undefined): VisualRevisionSummary[] {
  if (!read) return [];
  return [...read.revisions].sort((a, b) => b.revision - a.revision);
}

/** The words beside the switcher: `Revision 1 of 2`. */
export function visualRevisionLabel(revision: number, total: number): string {
  return `Revision ${revision} of ${total}`;
}

/**
 * The document one visual frame names — `payload.document_id` (ADR-0097 § 3:
 * the frame carries the summary a reader needs to decide whether to fetch a
 * body, and never the body). `null` for a frame that names none, which the
 * caller reads as "dirty the rail, but nothing was open".
 */
export function visualFrameDocumentId(event: EventEnvelope): string | null {
  const payload = event.payload as { document_id?: unknown } | undefined;
  return typeof payload?.document_id === "string" && payload.document_id.length > 0
    ? payload.document_id
    : null;
}

/**
 * Forget the rail and one open document's read: `visual.created` /
 * `visual.revised` call this through the conversation stream's `onEvent`
 * (`useConversationSession.ts`), so a document an agent just drew appears in the
 * rail without a reload, and the body of a document it just revised is read
 * again rather than left on screen as the stale thing it now is. A frame with no
 * `visualId` dirties only the list — the rail's rows changed, nothing was open.
 */
export function invalidateConversationVisuals(
  queryClient: ReturnType<typeof useQueryClient>,
  conversationId: string,
  visualId?: string,
): void {
  void queryClient.invalidateQueries({ queryKey: conversationVisualsKey(conversationId) });
  if (visualId) void queryClient.invalidateQueries({ queryKey: ["visual", visualId] });
}

/**
 * True when a refused rail read says "there is nothing to show here" rather than
 * "something broke", which is exactly one status: `404`. It means two different
 * things on this route and hides the section in both — a chat with no visuals
 * must look like a chat with no visuals (`api/openapi.yaml`,
 * listConversationVisuals):
 *
 * - the `404` of a replica that predates ADR-0097, where the route is not
 *   registered at all, so an unknown path is what it answers; and
 * - the `404` the route itself answers for a thread that is not yours or does
 *   not exist — the same refusal as an unknown conversation, deliberately not
 *   distinguishable (ADR-0097 Security: the surface cannot be probed).
 *
 * A `422` is NOT absence: it is the thread route refusing a malformed
 * `conversationId`, which is our own bug, and a rail that swallowed it would
 * hide a broken link behind an empty thread. Everything else — `403`, `5xx`, a
 * transport failure — is a real failure the rail says so about.
 */
export function visualsReadIsAbsence(error: unknown): boolean {
  return error instanceof ApiError && error.status === 404;
}

/** The problem copy the rail shows when its read was refused for real. */
export function visualsErrorDetail(error: unknown): string {
  return problemOf(error).detail || "Shows could not be loaded.";
}

/** The rail read: the conversation's documents, newest activity first. */
export function fetchConversationVisuals(conversationId: string): Promise<VisualList> {
  return apiFetch<VisualList>(
    `/api/v1/conversations/${encodeURIComponent(conversationId)}/visuals`,
  );
}

/**
 * The body read: one document, one revision (the head when `revision` is null),
 * with its history and its staleness answer in the same payload.
 */
export function fetchVisualRead(visualId: string, revision: number | null): Promise<VisualRead> {
  const query = revision === null ? "" : `?revision=${revision}`;
  return apiFetch<VisualRead>(`/api/v1/visuals/${encodeURIComponent(visualId)}${query}`);
}

/**
 * The rail's list read. It refreshes on the conversation stream's visual frames
 * (§ 3, above), on the conversation-prefix invalidation every state-bearing frame
 * already performs, and on the window's own focus return — and it times nothing:
 * ADR-0097 § 4 says staleness and the revision history are computed on read, so a
 * background tick would be a request per chat per minute for an answer that cannot
 * have moved (`refetchInterval` stays off, and this is the whole reason).
 */
export function useConversationVisuals(
  conversationId: string,
  options: { enabled?: boolean } = {},
) {
  return useQuery({
    queryKey: conversationVisualsKey(conversationId),
    queryFn: () => fetchConversationVisuals(conversationId),
    enabled: conversationId.length > 0 && (options.enabled ?? true),
    refetchOnWindowFocus: true,
    refetchInterval: false,
  });
}

/**
 * One open document's body read. Idle while no document is open.
 *
 * `keepPreviousData` is what makes a revision switch a switch rather than a
 * blank: mid-flight the hook still answers with the body already on screen (and
 * the caller keeps drawing it, labelled with the revision it actually is) while
 * the asked-for one loads. Without it the whole document unmounts between two
 * revisions, which throws away the lens' own state — its Diagram/List mode and
 * the graph's pan offset — for the length of one round trip.
 */
export function useVisualRead(visualId: string | null, revision: number | null) {
  return useQuery({
    queryKey: visualReadKey(visualId ?? "", revision),
    queryFn: () => fetchVisualRead(visualId ?? "", revision),
    placeholderData: keepPreviousData,
    enabled: visualId !== null && visualId.length > 0,
  });
}

/**
 * Narrow a served `revision.body` to a `visual-doc/v1` a lens may draw, or refuse
 * it. `internal/visuals` validated the document before it was stored, so
 * anything that fails here is a document this build does not understand — a
 * future schema value, a body whose lens field has no counterpart in the shape —
 * and the honest answer is one sentence on screen rather than a half-read object
 * handed to a renderer that would draw `undefined` boxes or index `STATE_STYLE`
 * with a state word it has never seen.
 *
 * The version test is exact, not a prefix: ADR-0097 § 1 says a state-changing
 * edit to the grammar is a NEW schema value and a superseding ADR, so a
 * `visual-doc/v2` is a document this build has no rules for — and the fail-closed
 * rule the paragraph above states is precisely why the v1 lenses may not be
 * pointed at it "because the fields look the same". `startsWith("visual-doc/")`
 * would have drawn a future body with today's `STATE_STYLE`, today's caps and
 * today's meaning of `edge.state`.
 *
 * Nothing in here interprets anything: strings are checked to be strings and
 * arrays to be arrays, so a label that reads like markup stays the label it is
 * (V-D1: every agent string is a React text node, never markup).
 */
export function visualDocFrom(body: unknown): VisualDoc | null {
  if (!isRecord(body)) return null;
  const schema = body.schema;
  if (schema !== "visual-doc/v1") return null;
  const title = body.title;
  if (typeof title !== "string" || title.length === 0) return null;
  const text = body.summary;
  const summary = typeof text === "string" ? { summary: text } : {};

  if (body.lens === "graph") {
    const graph = body.graph;
    if (!isRecord(graph) || typeof graph.kind !== "string") return null;
    if (!Array.isArray(graph.nodes) || !graph.nodes.every(isNode)) return null;
    if (graph.edges !== undefined && !(Array.isArray(graph.edges) && graph.edges.every(isEdge)))
      return null;
    if (graph.groups !== undefined && !(Array.isArray(graph.groups) && graph.groups.every(isGroup)))
      return null;
    return { schema, lens: "graph", title, ...summary, graph: graph as unknown as VisualGraphBody };
  }

  if (body.lens === "tree") {
    const tree = body.tree;
    if (!isRecord(tree) || typeof tree.root !== "string") return null;
    if (!Array.isArray(tree.entries) || !tree.entries.every(isEntry)) return null;
    return { schema, lens: "tree", title, ...summary, tree: tree as unknown as VisualTreeBody };
  }

  return null;
}

/** The two lens bodies `VisualDoc` is drawn from. */
type VisualGraphBody = NonNullable<VisualDoc["graph"]>;
type VisualTreeBody = NonNullable<VisualDoc["tree"]>;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** A node the graph lens can draw: an id, a label, a state the table knows. */
function isNode(value: unknown): boolean {
  return (
    isRecord(value) &&
    typeof value.id === "string" &&
    typeof value.label === "string" &&
    typeof value.state === "string" &&
    VISUAL_STATES.has(value.state)
  );
}

function isEdge(value: unknown): boolean {
  return (
    isRecord(value) &&
    typeof value.id === "string" &&
    typeof value.from === "string" &&
    typeof value.to === "string" &&
    typeof value.state === "string" &&
    VISUAL_STATES.has(value.state)
  );
}

function isGroup(value: unknown): boolean {
  return isRecord(value) && typeof value.id === "string" && typeof value.label === "string";
}

function isEntry(value: unknown): boolean {
  return (
    isRecord(value) &&
    typeof value.path === "string" &&
    (value.type === "file" || value.type === "dir") &&
    typeof value.state === "string" &&
    VISUAL_STATES.has(value.state)
  );
}

const VISUAL_STATES = new Set<string>(STATES);
