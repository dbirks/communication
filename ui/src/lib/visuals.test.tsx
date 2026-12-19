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
import { cleanup, fireEvent, render, renderHook, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import {
  VISUAL_EVENT_TYPES,
  conversationVisualsKey,
  fetchConversationVisuals,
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
import {
  FakeEventSource,
  claudeProfile,
  conversationFixture,
  conversationId,
  conversationSummaryFixture,
  envelopeFixture,
  meFixture,
  mockFetch,
  projectFixture,
  type RouteStub,
} from "../test/fakes";
import type { Conversation, ConversationSummary, Repository } from "../api/types";
import Chats from "../pages/Chats";
import {
  GRAPH_BODY,
  GRAPH_BODY_REVISION_1,
  GRAPH_ID,
  TREE_BODY,
  TREE_ID,
  visualRead,
  visualsList,
} from "../components/visuals/wireFixtures";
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
    const row = {
      id: "a",
      title: "t",
      lens: "graph",
      head_revision: 2,
      head_stale: false,
      updated_at: "x",
    } as const;
    expect(visualRowIsStale(row, undefined, 2)).toBe(false);
    // Another document's read is not an answer about this row.
    expect(visualRowIsStale(row, readFixture("b", [{ revision: 2, stale: true }]), 2)).toBe(false);
    expect(visualRowIsStale(row, readFixture("a", [{ revision: 2, stale: true }]), 2)).toBe(true);
    // A head missing from the history falls back to the flag on the body returned.
    expect(visualRowIsStale(row, readFixture("a", [{ revision: 1, stale: false }], true), 2)).toBe(
      true,
    );
  });

  it("tags a row Stale from the list's head_stale alone, with no read", () => {
    const row = {
      id: "a",
      title: "t",
      lens: "tree",
      head_revision: 1,
      head_stale: true,
      updated_at: "x",
    } as const;
    expect(visualRowIsStale(row, undefined)).toBe(true);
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

describe("the emulator's wire fixtures through the app's own reads", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("serves the emulator's own list fixture to the emulator's own path — the rail has rows", async () => {
    // `e2e/emulator/visuals.spec.ts` answers the rail's list read from
    // `fixtures-visuals.ts` and then asserts the menu entry is there. Acceptance
    // ran the journey and the entry was missing, so the pair "that body, through
    // that fetcher, at that path" is pinned here, where it costs 30ms instead of a
    // full emulator pass: if the body ever stops parsing into rows, or the path the
    // app asks for ever stops being the path the journey intercepts, this is the
    // line that says so.
    mockFetch([{ path: `/api/v1/conversations/${conversationId}/visuals`, body: visualsList() }]);
    const list = await fetchConversationVisuals(conversationId);
    const rows = visualRows(list);
    expect(rows).toHaveLength(2);
    expect(rows.map((row) => row.id)).toEqual([GRAPH_ID, TREE_ID]);
    // Every row names a lens a lens component can actually draw, so a rail that
    // renders rows never renders an empty frame beside them.
    for (const body of [GRAPH_BODY, GRAPH_BODY_REVISION_1, TREE_BODY]) {
      expect(visualDocFrom(body)?.title).toBe(body.title);
    }
  });

  it("answers the rail's menu entry when that body is served, and no entry when the mock is keyed on the wrong conversation", async () => {
    // The journey's failure had nothing to do with the body: it intercepted
    // `/conversations/new/visuals`. `new` is a legal last segment of a thread URL
    // (`pages/Chats.tsx:26` reserves it for the New chat pane), so a URL assertion
    // loose enough to accept it is satisfied by the page the pane was already on,
    // and the id captured from it is that literal. Real server, `404`,
    // `hasShows` false (`ChatThread.tsx:102`), no menu entry — silently, forever.
    // Both halves are asserted here: the entry exists when the read is answered for
    // the conversation the thread names, and does not when it is answered for `new`.
    const conversation: Conversation = { ...conversationFixture, id: conversationId };
    const items: ConversationSummary[] = [conversationSummaryFixture];
    const stubs = (visualsPath: string): RouteStub[] => [
      ...threadRoutes(conversation, items, [
        { path: `/api/v1/visuals/${GRAPH_ID}`, body: visualRead(GRAPH_ID, "https://x/visuals") },
        { path: `/api/v1/visuals/${TREE_ID}`, body: visualRead(TREE_ID, "https://x/visuals") },
      ]),
      { path: visualsPath, body: visualsList() },
    ];
    // The suite's `afterEach` unstubs globals, which includes the EventSource the
    // setup file installs, and an open thread holds a conversation stream.
    vi.stubGlobal("EventSource", FakeEventSource);

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    mockFetch(stubs(`/api/v1/conversations/${conversationId}/visuals`));
    renderThread(client);
    await screen.findByTestId("chat-thread");
    fireEvent.click(await screen.findByTestId("chat-menu"));
    expect(await screen.findByTestId("chat-menu-shows")).toBeTruthy();
    // The section itself, with the two rows the fixture names.
    fireEvent.click(screen.getByTestId("chat-menu-shows"));
    await screen.findByTestId("thread-visuals");
    expect(screen.getAllByTestId("thread-visual-row")).toHaveLength(2);
    // Opening a row pays the second read and draws the body it answers with — the
    // journey's next three assertions, and the reason the fixture's `GRAPH_BODY` is
    // exercised here rather than only in the Go validator's own tests.
    fireEvent.click(screen.getAllByTestId("thread-visual-row")[0]);
    await screen.findByTestId(`visual-${GRAPH_ID}`);
    expect(screen.getByTestId("thread-visual-count").textContent).toContain("Revision 2 of 2");

    cleanup();
    FakeEventSource.reset();
    vi.stubGlobal("EventSource", FakeEventSource);

    const wrongClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    const { requests } = mockFetch(stubs("/api/v1/conversations/new/visuals"));
    renderThread(wrongClient);
    await screen.findByTestId("chat-thread");
    fireEvent.click(await screen.findByTestId("chat-menu"));
    expect(screen.queryByTestId("chat-menu-shows")).toBeNull();
    // And the reason it is missing is the key the mock went under: the app asked
    // for the uuid, never for `new`.
    expect(requests.map((request) => request.url)).toContain(
      `/api/v1/conversations/${conversationId}/visuals`,
    );
    cleanup();
    FakeEventSource.reset();
  });

  it("is a body the closed schemas accept — every schema forbids an unknown member", () => {
    // `api/openapi.yaml` closes all four shapes: VisualList :18443,
    // VisualDocument :18464, VisualRevision :18505, VisualRead :18555 (whose
    // `revisions[]` rows are an inline closed object). A fixture that carries a
    // member the schema does not name is a wire the app tolerates and a contract
    // test fails, and it teaches the next fixture author that the closedness is
    // decorative. It is not: `VisualRow.stale` in particular is a member the rail
    // reads if it arrives and may not assume (`visuals.ts`'s module comment).
    expect(keysOf(visualsList())).toEqual(["visuals"]);
    for (const row of visualsList().visuals) {
      expect(keysOf(row)).toEqual([
        "head_revision",
        "head_stale",
        "id",
        "lens",
        "title",
        "updated_at",
      ]);
    }
    for (const id of [GRAPH_ID, TREE_ID]) {
      const read = visualRead(id, `https://example.invalid/api/v1/visuals/${id}`) as Record<
        string,
        unknown
      >;
      expect(keysOf(read)).toEqual(["document", "revision", "revisions"]);
      expect(keysOf(read.document)).toEqual([
        "head_revision",
        "head_stale",
        "id",
        "lens",
        "title",
        "updated_at",
      ]);
      expect(keysOf(read.revision)).toEqual(["body", "created_at", "revision", "stale", "turn_id"]);
      for (const entry of read.revisions as Record<string, unknown>[]) {
        expect(keysOf(entry)).toEqual(["created_at", "revision", "stale"]);
      }
    }
  });
});

/** Sorted own keys of a JSON object, for the closed-schema assertion above. */
function keysOf(value: unknown): string[] {
  return Object.keys(value as Record<string, unknown>).sort();
}

const webRepo: Repository = {
  id: "01987a79-aaaa-7000-8000-abcdef044444",
  project_id: projectFixture.id,
  name: "web",
  git_url: "https://git.example/web.git",
  default_branch: "main",
  created_at: "2026-10-14T18:00:00Z",
  credential: "none",
};

/** Everything an open thread reads besides the rail itself. */
function threadRoutes(
  conversation: Conversation,
  items: ConversationSummary[],
  extra: RouteStub[] = [],
): RouteStub[] {
  return [
    ...extra,
    { path: "/api/v1/me", body: meFixture },
    { path: "/api/v1/users", body: { items: [] } },
    { path: "/api/v1/projects", body: { items: [projectFixture] } },
    { path: `/api/v1/projects/${projectFixture.id}`, body: projectFixture },
    { path: `/api/v1/projects/${projectFixture.id}/repos`, body: { items: [webRepo] } },
    { path: `/api/v1/projects/${projectFixture.id}/workspaces`, body: { workspaces: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/assignments`, body: { assignments: [] } },
    {
      path: `/api/v1/projects/${projectFixture.id}/issue-triggers`,
      body: { issue_triggers: [] },
    },
    { path: `/api/v1/projects/${projectFixture.id}/runs`, body: { runs: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/artifacts`, body: { artifacts: [] } },
    { path: "/api/v1/pipelines", body: { pipelines: [] } },
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile] } },
    { path: "/api/v1/conversations", body: { items, next_cursor: null } },
    { path: `/api/v1/conversations/${conversation.id}`, method: "GET", body: conversation },
    { path: `/api/v1/conversations/${conversation.id}/assistant-notes`, body: { notes: [] } },
  ];
}

/** The real route → page → ChatThread → ChatHeader path, at one open chat. */
function renderThread(client: QueryClient) {
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`/chats/${conversationId}`]}>
        <Routes>
          <Route path="/chats/:conversationId?" element={<Chats />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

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
      head_stale: head?.stale ?? false,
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
