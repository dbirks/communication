/**
 * The pure half of the Shows rail — the reads' narrowing, the keys they are
 * cached under, the staleness answer, and the live-update invalidation — tested
 * without a screen.
 *
 * The two assertions the review asked for specifically:
 *
 * - `visualDocFrom` refuses a schema this build has no rules for *by its version*,
 *   with a complete, otherwise-drawable body (a guard that only passes because the
 *   stub body happens to be missing a `graph` proves nothing about the version
 *   rule, and ADR-0097 § 1 makes a new `schema` value a state-changing edit that
 *   this build may not draw).
 * - the live update fires on the two journal names, on this conversation's stream,
 *   and dirties exactly the reads that frame changed. There is no poll left to
 *   stand in for it (ADR-0097 § 4 rules a background refresh out).
 */
import { renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import {
  VISUAL_EVENT_TYPES,
  conversationVisualsKey,
  fetchVisualRead,
  invalidateConversationVisuals,
  useConversationVisuals,
  visualDocFrom,
  visualFrameDocumentId,
  visualHeadIsStale,
  visualReadKey,
  visualRevisionOptions,
  visualRowIsStale,
  visualRows,
  visualsReadIsAbsence,
} from "./visuals";
import { M2_EVENT_TYPES } from "../api/events";
import { ApiError } from "../api/client";
import { conversationId, envelopeFixture, mockFetch, projectFixture } from "../test/fakes";
import { graphFlowDoc } from "../components/visuals/fixtures";

/** The validator's own graph document, as the wire sends it. */
const graphFlowFixture = graphFlowDoc as unknown as Record<string, unknown>;

describe("visualDocFrom", () => {
  it("draws the validator's own `visual-doc/v1` graph, lens and all", () => {
    const doc = visualDocFrom(graphFlowFixture);
    expect(doc).not.toBeNull();
    expect(doc?.schema).toBe("visual-doc/v1");
    expect(doc?.lens).toBe("graph");
    expect(doc?.graph?.nodes.map((node) => node.id)).toEqual(["login", "token", "refresh"]);
  });

  it("refuses a COMPLETE `visual-doc/v2` body — the version is the rule", () => {
    // The same document with one segment of its schema different: every graph
    // field the v1 lenses understand is present, so only the version says no.
    const v2 = { ...graphFlowFixture, schema: "visual-doc/v2" };
    expect(visualDocFrom(v2)).toBeNull();
    // A prefix test would have drawn it, which is exactly the hole.
    expect(v2.schema.startsWith("visual-doc/")).toBe(true);
  });

  it("refuses a body whose schema is missing, wrong-typed, or not a visual at all", () => {
    expect(visualDocFrom(null)).toBeNull();
    expect(visualDocFrom("visual-doc/v1")).toBeNull();
    expect(visualDocFrom({ lens: "graph", title: "x" })).toBeNull();
    expect(visualDocFrom({ ...graphFlowFixture, schema: 1 })).toBeNull();
    expect(visualDocFrom({ ...graphFlowFixture, schema: "artifact/v1" })).toBeNull();
  });

  it("refuses a graph whose node wears a state word it has never seen", () => {
    const body = {
      ...graphFlowFixture,
      graph: { kind: "auth", nodes: [{ id: "a", label: "A", state: "on_fire" }] },
    };
    expect(visualDocFrom(body)).toBeNull();
  });
});

describe("the rail's rows and staleness", () => {
  it("answers [] for a list with no rows, never null", () => {
    expect(visualRows(undefined)).toEqual([]);
    expect(visualRows({ visuals: null as unknown as [] })).toEqual([]);
  });

  it("tags a row Stale only from the read that names it", () => {
    const row = { id: "a", title: "t", lens: "graph", head_revision: 2, updated_at: "x" } as const;
    expect(visualRowIsStale(row, undefined, 2)).toBe(false);
    // Another document's read is not an answer about this row.
    expect(visualRowIsStale(row, readFixture("b", [{ revision: 2, stale: true }]), 2)).toBe(false);
    expect(visualRowIsStale(row, readFixture("a", [{ revision: 2, stale: true }]), 2)).toBe(true);
    // A head missing from the history falls back to the flag on the body returned.
    expect(visualRowIsStale(row, readFixture("a", [{ revision: 1, stale: false }], true), 2)).toBe(
      true,
    );
  });

  it("reads the head's flag out of the history, not the first row of it", () => {
    const read = readFixture("a", [
      { revision: 1, stale: true },
      { revision: 2, stale: false },
    ]);
    expect(visualHeadIsStale(read, 2)).toBe(false);
    expect(visualHeadIsStale(read, 1)).toBe(true);
  });

  it("offers every revision the read named, newest first", () => {
    const read = readFixture("a", [
      { revision: 1, stale: false },
      { revision: 3, stale: false },
      { revision: 2, stale: false },
    ]);
    expect(visualRevisionOptions(read).map((entry) => entry.revision)).toEqual([3, 2, 1]);
    expect(visualRevisionOptions(undefined)).toEqual([]);
  });
});

describe("visualsReadIsAbsence", () => {
  it("hides the section for the `404` — 'no such surface' and 'not your thread' alike", () => {
    expect(visualsReadIsAbsence(problem(404))).toBe(true);
  });

  it("never silences a `422`: a malformed conversation id is our bug, not an empty thread", () => {
    expect(visualsReadIsAbsence(problem(422))).toBe(false);
  });

  it("reports every other refusal as a real failure", () => {
    for (const status of [401, 403, 500, 503]) {
      expect(visualsReadIsAbsence(problem(status))).toBe(false);
    }
    expect(visualsReadIsAbsence(new TypeError("Failed to fetch"))).toBe(false);
  });
});

describe("the reads themselves", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("asks for a revision by number, and for the head by not asking at all", async () => {
    const { fetchMock } = mockFetch([
      { path: "/api/v1/visuals/01987a7a-1111-7000-8000-abcdef012345", body: {} },
    ]);
    const urls = () => fetchMock.mock.calls.map((call: unknown[]) => String(call[0]));
    await fetchVisualRead("01987a7a-1111-7000-8000-abcdef012345", null).catch(() => undefined);
    await fetchVisualRead("01987a7a-1111-7000-8000-abcdef012345", 1).catch(() => undefined);
    expect(urls()[0]).toBe("/api/v1/visuals/01987a7a-1111-7000-8000-abcdef012345");
    expect(urls()[1]).toBe("/api/v1/visuals/01987a7a-1111-7000-8000-abcdef012345?revision=1");
  });

  it("escapes the id it puts in the path", async () => {
    const { fetchMock } = mockFetch([]);
    await fetchVisualRead("a/b", 2).catch(() => undefined);
    expect(String(fetchMock.mock.calls[0]?.[0])).toBe("/api/v1/visuals/a%2Fb?revision=2");
  });
});

describe("the rail's refresh contract", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("polls nothing, because ADR-0097 § 4 rules a background refresh out", () => {
    mockFetch([]);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderMounted(() => useConversationVisuals(conversationId), client);
    const options = client
      .getQueryCache()
      .find({ queryKey: conversationVisualsKey(conversationId) })?.options as Record<
      string,
      unknown
    >;
    // The option is spelled on the query, not inherited from a default: this is
    // the assertion that fails when the line is removed.
    expect(options.refetchInterval).toBe(false);
    expect(options.refetchOnWindowFocus).toBe(true);
  });
});

describe("the live update", () => {
  // The listener itself lives in `useConversationSession.ts`, on the stream the
  // chat already holds, and is proven end-to-end from `ChatThread.test.tsx`. What
  // this file owns is the two halves it is made of: the names the stream must
  // carry, and the cache entries a frame dirties.

  it("asks the stream for both names, or the rail has no live update at all", () => {
    // ADR-0097 § 3's UI obligation, reduced to the one fact that makes it true:
    // an `EventSource` delivers a typed frame only to a stream that named it in
    // its `?types=`, so a § 3 type missing from `M2_EVENT_TYPES` is a rail that
    // silently stops updating — the same trap `api/events.subscribed.test.ts`
    // documents for the transcript fold.
    expect(VISUAL_EVENT_TYPES).toEqual(["visual.created", "visual.revised"]);
    for (const type of VISUAL_EVENT_TYPES) {
      expect(M2_EVENT_TYPES as readonly string[]).toContain(type);
    }
  });

  it("names the document a frame revised, and nothing when its payload carries none", () => {
    expect(
      visualFrameDocumentId(visualFrame("visual.created", "01987a7a-1111-7000-8000-abcdef012345")),
    ).toBe("01987a7a-1111-7000-8000-abcdef012345");
    expect(visualFrameDocumentId(visualFrame("visual.created", undefined))).toBeNull();
    expect(
      visualFrameDocumentId(envelopeFixture({ type: "visual.revised", payload: {} })),
    ).toBeNull();
  });

  it("dirties the rail's list and the open document's read, and nothing else", () => {
    const client = new QueryClient();
    client.setQueryData(conversationVisualsKey(conversationId), { visuals: [] });
    client.setQueryData(visualReadKey("01987a7a-1111-7000-8000-abcdef012345", null), {});
    client.setQueryData(visualReadKey("01987a7a-1111-7000-8000-abcdef012345", 1), {});
    client.setQueryData(visualReadKey("01987a7a-9999-7000-8000-abcdef012345", null), {});

    invalidateConversationVisuals(client, conversationId, "01987a7a-1111-7000-8000-abcdef012345");

    expect(client.getQueryState(conversationVisualsKey(conversationId))?.isInvalidated).toBe(true);
    // Every revision of the document the frame named, because the rail may be
    // holding any of them open and a revision dirties the history too.
    expect(
      client.getQueryState(visualReadKey("01987a7a-1111-7000-8000-abcdef012345", null))
        ?.isInvalidated,
    ).toBe(true);
    expect(
      client.getQueryState(visualReadKey("01987a7a-1111-7000-8000-abcdef012345", 1))?.isInvalidated,
    ).toBe(true);
    // A document the frame did not name stays clean: § 3's payload says what moved.
    expect(
      client.getQueryState(visualReadKey("01987a7a-9999-7000-8000-abcdef012345", null))
        ?.isInvalidated,
    ).toBe(false);
  });

  it("dirties the list alone for a frame that names no document", () => {
    const client = new QueryClient();
    client.setQueryData(conversationVisualsKey(conversationId), { visuals: [] });
    client.setQueryData(visualReadKey("v1", null), {});
    invalidateConversationVisuals(client, conversationId);
    expect(client.getQueryState(conversationVisualsKey(conversationId))?.isInvalidated).toBe(true);
    expect(client.getQueryState(visualReadKey("v1", null))?.isInvalidated).toBe(false);
  });
});

/* ------------------------------------------------------------ test helpers */

/** One `VisualRead` with the history the switcher draws. */
function readFixture(
  id: string,
  revisions: { revision: number; stale: boolean }[],
  revisionStale = false,
) {
  const head = revisions.at(-1);
  return {
    document: {
      id,
      title: "t",
      lens: "graph" as const,
      head_revision: head?.revision ?? 1,
      updated_at: "2026-10-14T18:00:00Z",
    },
    revision: {
      revision: head?.revision ?? 1,
      body: {},
      stale: revisionStale,
      created_at: "2026-10-14T18:00:00Z",
      turn_id: "01987a73-4444-7000-8000-abcdef012345",
    },
    revisions: revisions.map((entry) => ({ ...entry, created_at: "2026-10-14T18:00:00Z" })),
  };
}

function problem(status: number): ApiError {
  return new ApiError(
    { type: "t", title: "No", status, detail: "d" },
    { type: "t", title: "No", status, detail: "d" },
  );
}

function visualFrame(type: string, documentId: string | undefined) {
  return envelopeFixture({
    type,
    conversation_id: conversationId,
    project_id: projectFixture.id,
    payload: {
      document_id: documentId,
      conversation_id: conversationId,
      project_id: projectFixture.id,
      revision: 2,
      lens: "graph",
      title: "Checkout auth flow",
    },
  });
}

/** Render a hook under a `QueryClientProvider` the caller can inspect. */
function renderMounted<T>(hook: () => T, client: QueryClient) {
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return { ...renderHook(hook, { wrapper }), client };
}
