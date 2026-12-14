import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ChatThread } from "./ChatThread";
import type { Conversation, TurnSandbox } from "../../api/types";
import { EXECUTION_POLICY_COPY } from "../../api/sandbox";
import {
  FakeEventSource,
  claudeProfile,
  conversationEvent,
  conversationFixture,
  conversationId,
  envelopeFixture,
  meFixture,
  mockFetch,
  projectFixture,
  turnId,
  turnSandboxFixture,
  type RouteStub,
} from "../../test/fakes";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  FakeEventSource.reset();
});

function renderThread(conversation: Conversation, extra: RouteStub[] = []) {
  const routes: RouteStub[] = [
    ...extra,
    { path: "/api/v1/me", body: meFixture },
    { path: "/api/v1/users", body: { items: [] } },
    { path: "/api/v1/projects", body: { items: [projectFixture] } },
    { path: `/api/v1/projects/${projectFixture.id}`, body: projectFixture },
    { path: `/api/v1/projects/${projectFixture.id}/repos`, body: { items: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/workspaces`, body: { workspaces: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/assignments`, body: { assignments: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/issue-triggers`, body: { issue_triggers: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/runs`, body: { runs: [] } },
    { path: `/api/v1/projects/${projectFixture.id}/artifacts`, body: { artifacts: [] } },
    { path: "/api/v1/pipelines", body: { pipelines: [] } },
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile] } },
    { path: `/api/v1/conversations/${conversation.id}`, body: conversation },
    { path: `/api/v1/conversations/${conversation.id}/assistant-notes`, body: { notes: [] } },
  ];
  mockFetch(routes);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <ChatThread conversationId={conversation.id} scope={projectFixture.id} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("ChatThread Details sheet part-of-run-link", () => {
  it("shows part-of-run-link with ?node=&instance=&attempt= for a run-linked chat", async () => {
    const runLinked: Conversation = {
      ...conversationFixture,
      origin: "run",
      run_link: {
        run_id: "01987b11-2b5b-7e4c-8f20-3d4e5f6a7b8c",
        node_execution_id: "01987b11-0000-7000-8000-000000000011",
        node_instance_key: "/loop/implement",
        node_id: "implement",
        attempt_id: "01987b11-0000-7000-8000-000000000022",
        attempt_number: 2,
        run_title: "Fix flaky test",
      },
    };
    renderThread(runLinked);

    fireEvent.click(await screen.findByTestId("chat-menu"));
    fireEvent.click(await screen.findByTestId("chat-menu-details"));
    const sheet = await screen.findByTestId("chat-details-sheet");
    const link = within(sheet).getByTestId("part-of-run-link");
    expect(link.textContent).toContain("Part of run");
    expect(link.getAttribute("href")).toBe(
      `/runs/01987b11-2b5b-7e4c-8f20-3d4e5f6a7b8c?node=implement&instance=01987b11-0000-7000-8000-000000000011&attempt=2`,
    );
  });

  it("omits part-of-run-link for a manual chat", async () => {
    renderThread({ ...conversationFixture, id: conversationId, origin: "manual", run_link: null });

    fireEvent.click(await screen.findByTestId("chat-menu"));
    fireEvent.click(await screen.findByTestId("chat-menu-details"));
    const sheet = await screen.findByTestId("chat-details-sheet");
    expect(within(sheet).queryByTestId("part-of-run-link")).toBeNull();
  });
});

describe("ChatThread execution-policy wiring (ADR-0096 § 2.1, § 2.5)", () => {
  /** The record a turn with NO `sandbox.*` row gets (`m3api.go`): stage `none`,
   * nothing verified, no enforcement axis, no grants. An `os_user` launch writes
   * exactly this, and so does a `permissive-dev` TEAM worker and a turn that never
   * launched — which is the whole reason the panel may not answer from the shape
   * alone, and why what it does answer is per turn. */
  const emptyRecord: TurnSandbox = {
    ...turnSandboxFixture,
    turn_id: turnId,
    stage: "none",
    backend: "none",
    verified: false,
    enforcement: null,
    workspace_id: null,
    worker_id: null,
    policy_digest: null,
    grants: [],
    denied_what: [],
    child_started: false,
  };

  const withActiveTurn: Conversation = {
    ...conversationFixture,
    id: conversationId,
    active_turn: {
      id: turnId,
      conversation_id: conversationId,
      status: "running",
      submitted_by: meFixture.id,
      created_at: "2026-10-14T18:10:00Z",
    },
  };

  const policyLine =
    "Runs as your OS user — no sandbox. This agent can use everything your account can.";

  /** Frames on the chat's own stream — the way a live turn reaches the fold. */
  function emit(events: Parameters<typeof FakeEventSource.prototype.emit>[0][]) {
    const stream = FakeEventSource.instances.find((source) =>
      source.url.includes(`/api/v1/conversations/${conversationId}/events`),
    );
    if (!stream) throw new Error("the chat opened no conversation stream");
    act(() => {
      for (const event of events) stream.emit(event);
    });
  }

  it("claims the policy on the panel of the turn whose notice says so", async () => {
    renderThread(withActiveTurn, [{ path: `/api/v1/turns/${turnId}/sandbox`, body: emptyRecord }]);
    fireEvent.click(await screen.findByTestId("chat-menu"));
    fireEvent.click(await screen.findByTestId("chat-menu-details"));
    emit([
      conversationEvent("conversation.notice", {
        kind: "execution_policy",
        text: policyLine,
        turn_id: turnId,
      }),
    ]);

    const alert = await screen.findByTestId("sandbox-execution-policy");
    expect(alert.textContent).toContain(EXECUTION_POLICY_COPY);
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain("Runs as your OS user");
  });

  it("keeps the claim off the panel of a later turn that did not run that way", async () => {
    // The thread ADR-0068 makes ordinary: an `os_user` turn, then the controller
    // switches the chat, then a turn on a sandboxed profile. The panel is open on
    // the LATEST turn, whose record is the same empty shape the first turn's was —
    // and printing "Runs as your OS user" over it would be ADR-0096 § 2.5's exact
    // inversion: a sandboxed run labelled with the policy it did not run under.
    const earlierTurn = "01987a7d-1111-7000-8000-000000000001";
    renderThread(withActiveTurn, [{ path: `/api/v1/turns/${turnId}/sandbox`, body: emptyRecord }]);
    fireEvent.click(await screen.findByTestId("chat-menu"));
    fireEvent.click(await screen.findByTestId("chat-menu-details"));
    emit([
      conversationEvent("conversation.notice", {
        kind: "execution_policy",
        text: policyLine,
        turn_id: earlierTurn,
      }),
    ]);

    // The panel rendered the record it was given, and said nothing about OS users.
    await screen.findByTestId("sandbox-verdict-panel");
    expect(screen.queryByTestId("sandbox-execution-policy")).toBeNull();
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain("unknown enforcement");
    expect(screen.getByTestId("sandbox-verdict-panel").textContent).not.toContain(
      "Runs as your OS user",
    );
  });
});

describe("ChatThread Shows section (ADR-0097 § 4)", () => {
  /** The row the conversation's own visuals read returns: a graph the thread drew. */
  const visualRow = {
    id: "01987a7a-1111-7000-8000-abcdef012345",
    title: "Checkout auth flow",
    lens: "graph",
    head_revision: 1,
    updated_at: new Date().toISOString(),
  };

  it("opens the Shows section from the header menu and reads it again on retry", async () => {
    // jsdom measures nothing and implements no scrolling; the spy is how the
    // test sees the menu entry do its one job — move the reader to the section.
    const scrolled: string[] = [];
    const original = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = function scrollIntoView(this: Element) {
      scrolled.push(this.id);
    };

    try {
      renderThread({ ...conversationFixture, id: conversationId }, [
        { path: `/api/v1/conversations/${conversationId}/visuals`, body: { visuals: [visualRow] } },
      ]);

      fireEvent.click(await screen.findByTestId("chat-menu"));
      fireEvent.click(await screen.findByTestId("chat-menu-shows"));
      const sheet = await screen.findByTestId("chat-details-sheet");
      // The entry lands on the section itself, in the same rail slot Artifacts
      // holds, with the rows the thread's read served.
      expect(within(sheet).getByTestId("shows-heading").textContent).toBe("Shows");
      expect(within(sheet).getByTestId("thread-visual-row").textContent).toContain(
        "Checkout auth flow",
      );
      await waitFor(() => expect(scrolled).toContain("chat-details-shows"));
    } finally {
      Element.prototype.scrollIntoView = original;
    }
  });

  it("hides the Shows section, and its menu entry, for a thread that drew nothing", async () => {
    renderThread({ ...conversationFixture, id: conversationId }, [
      { path: `/api/v1/conversations/${conversationId}/visuals`, body: { visuals: [] } },
    ]);

    await screen.findByTestId("chat-header");
    fireEvent.click(screen.getByTestId("chat-menu"));
    expect(await screen.findByTestId("chat-menu-artifacts")).toBeTruthy();
    expect(screen.queryByTestId("chat-menu-shows")).toBeNull();

    fireEvent.click(await screen.findByTestId("chat-menu-details"));
    const sheet = await screen.findByTestId("chat-details-sheet");
    expect(within(sheet).queryByTestId("shows-rail")).toBeNull();
    // Artifacts is still where it was: the new section is additive, not a
    // reshuffle of the rail.
    expect(within(sheet).getByTestId("artifacts-rail")).toBeTruthy();
  });

  it("reads the rail again when the journal says the thread drew something", async () => {
    // ADR-0097 § 3's UI obligation, end to end: the frame an agent's publish
    // appended arrives on the stream the chat already holds, and the rail's own
    // read is the thing that moves — no reload, and no timer, which § 4 forbids.
    const reads: number[] = [];
    renderThread({ ...conversationFixture, id: conversationId }, [
      {
        path: `/api/v1/conversations/${conversationId}/visuals`,
        body: (n: number) => {
          reads.push(n);
          return { visuals: n === 1 ? [] : [visualRow] };
        },
      },
    ]);

    await screen.findByTestId("chat-header");
    expect(reads).toEqual([1]);
    fireEvent.click(screen.getByTestId("chat-menu"));
    // Nothing drawn yet: the entry the frame is about to earn is not there.
    expect(screen.queryByTestId("chat-menu-shows")).toBeNull();
    fireEvent.click(screen.getByTestId("chat-menu-details"));

    // One frame on the chat's own socket — the first `/events` instance, which is
    // `useConversationSession`'s; a second delivery would be the fake's fan-out,
    // not the wire's.
    const session = FakeEventSource.instances.find((source) =>
      source.url.includes(`/api/v1/conversations/${conversationId}/events`),
    );
    if (!session) throw new Error("the chat opened no conversation stream");
    act(() => {
      session.emit(
        envelopeFixture({
          type: "visual.created",
          conversation_id: conversationId,
          project_id: projectFixture.id,
          payload: {
            document_id: visualRow.id,
            conversation_id: conversationId,
            project_id: projectFixture.id,
            revision: 1,
            lens: "graph",
            title: "Checkout auth flow",
          },
        }),
      );
    });

    await waitFor(() => expect(reads.length).toBeGreaterThan(1));
    // One frame, one re-read of the rail (the sheet's own mount may add a read of
    // its own; what matters is that the frame is what moved it, with no timer and
    // no reload). The rail now has a row, so the header's entry exists.
    fireEvent.click(screen.getByTestId("chat-menu"));
    await waitFor(() => expect(screen.getByTestId("chat-menu-shows")).toBeTruthy());
  });
});
