/**
 * OrchestratorPin (ADR-0095) — the project orchestrator pinned above a
 * project's chats. Driven through the real ChatList over the stub fetch:
 * the pin only exists in a single-project scope whose project names an
 * orchestrator profile; an existing `kind: orchestrator` conversation becomes
 * the pin's link and never a normal row; with none yet, the pin is the button
 * that POSTs `/orchestrator` and navigates to the returned conversation.
 */
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ChatList } from "./ChatList";
import type { Conversation, ConversationSummary, Project } from "../../api/types";
import {
  claudeProfile,
  conversationFixture,
  conversationSummaryFixture,
  meFixture,
  mockFetch,
  otherUserId,
  projectFixture,
  type RouteStub,
} from "../../test/fakes";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const orchestratorProject: Project = {
  ...projectFixture,
  id: "proj-1",
  slug: "p1",
  name: "Project One",
  orchestrator_profile_id: claudeProfile.id,
  orchestrator_profile_name: "Claude Code",
};

const plainProject: Project = {
  ...projectFixture,
  id: "proj-1",
  slug: "p1",
  name: "Project One",
};

const plainChat: ConversationSummary = {
  ...conversationSummaryFixture,
  id: "chat-a",
  project_id: "proj-1",
  title: "First chat",
};

const orchestratorChat: ConversationSummary = {
  ...conversationSummaryFixture,
  id: "orch-1",
  project_id: "proj-1",
  title: "Project orchestrator",
  kind: "orchestrator",
};

/** The same project seen by someone who may only read it. */
const viewerOrchestratorProject: Project = {
  ...orchestratorProject,
  my_role: "viewer",
};

/** Another member's orchestrator session — never the reader's pin, never a row. */
const otherOrchestratorChat: ConversationSummary = {
  ...orchestratorChat,
  id: "orch-other",
  created_by: otherUserId,
  created_by_display_name: "Dana Observer",
  control: {
    kind: "human",
    user_id: otherUserId,
    display_name: "Dana Observer",
    previous_user_id: null,
    version: 1,
  },
};

/** The reader's own orchestrator, ARCHIVED: serve's own seek skips archived
 * rows, so the pin must not link it and must keep offering open/create (which
 * starts a fresh session). */
const archivedOrchestratorChat: ConversationSummary = {
  ...orchestratorChat,
  id: "orch-archived",
  status: "archived",
};

/** The route the open button must land on after the POST. */
function Landed() {
  const location = useLocation();
  return <div data-testid="landed">{location.pathname}</div>;
}

function renderChatList({
  scope,
  items,
  project,
  selectedId = "chat-a",
  extraRoutes = [],
}: {
  scope: string | null;
  items: ConversationSummary[];
  project?: Project;
  selectedId?: string;
  extraRoutes?: RouteStub[];
}) {
  const routes: RouteStub[] = [
    { path: "/api/v1/me", body: meFixture },
    { path: "/api/v1/projects", body: { items: [project ?? plainProject] } },
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile] } },
    { path: "/api/v1/conversations", body: { items, next_cursor: null } },
    { path: "/api/v1/projects/proj-1/conversations", body: { items } },
    ...extraRoutes,
  ];
  const { requests } = mockFetch(routes);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[scope ? `/p/${scope}/chats` : "/chats"]}>
        <Routes>
          <Route
            path="/p/:projectId/chats"
            element={<ChatList scope="proj-1" selectedId={selectedId} />}
          />
          <Route path="/chats" element={<ChatList scope={null} />} />
          <Route path="/p/:projectId/chats/:chatId" element={<Landed />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

describe("OrchestratorPin", () => {
  it("stays hidden when the project has no orchestrator profile", async () => {
    renderChatList({ scope: "proj-1", items: [plainChat] });

    await screen.findByTestId("chat-row-chat-a");
    expect(screen.queryByTestId("orchestrator-pin")).toBeNull();
  });

  it("links to the caller's existing orchestrator conversation and keeps it out of the rows", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat, orchestratorChat],
    });

    const pin = await screen.findByTestId("orchestrator-pin");
    expect(pin.textContent).toContain("Project orchestrator");
    expect(pin.textContent).toContain("Claude Code · talks to this project's chats");
    expect(screen.getByTestId("orchestrator-pin-link").getAttribute("href")).toBe(
      "/p/proj-1/chats/orch-1",
    );
    // The orchestrator conversation is never a normal chat row.
    expect(screen.queryByTestId("chat-row-orch-1")).toBeNull();
    expect(screen.getByTestId("chat-row-chat-a")).toBeTruthy();
  });

  it("shows the pin's selected state when the orchestrator conversation is selected", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat, orchestratorChat],
      selectedId: "orch-1",
    });

    const link = await screen.findByTestId("orchestrator-pin-link");
    expect(link.getAttribute("aria-current")).toBe("page");
    expect(link.className).toContain("bg-accent-wash");
  });

  it("shows no pin and filters orchestrator rows in the all-projects scope", async () => {
    renderChatList({
      scope: null,
      project: orchestratorProject,
      items: [plainChat, orchestratorChat],
    });

    await screen.findByTestId("chat-group-proj-1");
    expect(screen.queryByTestId("orchestrator-pin")).toBeNull();
    expect(screen.queryByTestId("chat-row-orch-1")).toBeNull();
    expect(screen.getByTestId("chat-row-chat-a")).toBeTruthy();
  });

  it("opens the orchestrator with a POST and navigates to the new conversation", async () => {
    const created: Conversation = {
      ...conversationFixture,
      id: "orch-new",
      kind: "orchestrator",
    };
    const { requests } = renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat],
      extraRoutes: [
        {
          path: "/api/v1/projects/proj-1/orchestrator",
          method: "POST",
          status: 201,
          body: created,
        },
      ],
    });

    const button = await screen.findByTestId("orchestrator-pin-open");
    expect(button.textContent).toContain("Open the project orchestrator");

    // Hold the POST open until released, so the pending label is observed
    // rather than raced past by the instantly-resolving stub.
    let release: () => void = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const mockedFetch = globalThis.fetch;
    vi.stubGlobal("fetch", async (input: unknown, init?: RequestInit) => {
      const method = (init?.method ?? "GET").toUpperCase();
      if (method === "POST" && String(input).includes("/orchestrator")) {
        await gate;
      }
      return mockedFetch(input as RequestInfo, init);
    });

    fireEvent.click(button);
    await waitFor(() => {
      expect(button.textContent).toContain("Opening…");
    });
    release();

    await screen.findByTestId("landed");
    expect(screen.getByTestId("landed").textContent).toBe("/p/proj-1/chats/orch-new");
    const posted = requests.filter(
      (request) =>
        request.method === "POST" && request.url === "/api/v1/projects/proj-1/orchestrator",
    );
    expect(posted).toHaveLength(1);
    await waitFor(() => {
      expect(
        requests.filter((r) => r.url === "/api/v1/projects/proj-1/conversations").length,
      ).toBeGreaterThanOrEqual(2);
    });
  });

  it("says the project has no orchestrator on a 409 orchestrator_off", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat],
      extraRoutes: [
        {
          path: "/api/v1/projects/proj-1/orchestrator",
          method: "POST",
          status: 409,
          body: {
            type: "https://communication.dev/errors/conflict",
            title: "Conflict",
            status: 409,
            detail: "the project has no orchestrator profile",
            code: "orchestrator_off",
          },
        },
      ],
    });

    fireEvent.click(await screen.findByTestId("orchestrator-pin-open"));
    const error = await screen.findByTestId("orchestrator-pin-error");
    expect(error.textContent).toBe("This project has no orchestrator.");
  });

  it("shows the problem detail for other failures", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat],
      extraRoutes: [
        {
          path: "/api/v1/projects/proj-1/orchestrator",
          method: "POST",
          status: 500,
          body: {
            type: "https://communication.dev/errors/internal",
            title: "Internal Server Error",
            status: 500,
            detail: "the orchestrator store is unavailable",
          },
        },
      ],
    });

    fireEvent.click(await screen.findByTestId("orchestrator-pin-open"));
    const error = await screen.findByTestId("orchestrator-pin-error");
    expect(error.textContent).toBe("the orchestrator store is unavailable");
  });

  // ADR-0095 (twelfth review, second half): "the UI hides the pin from viewers
  // and offers nobody but the creator the controls of an orchestrator".
  it("shows a project viewer no pin and no open/create control at all", async () => {
    renderChatList({
      scope: "proj-1",
      project: viewerOrchestratorProject,
      items: [plainChat, orchestratorChat],
    });

    // The reader's own chats are there; the orchestrator is on no screen.
    await screen.findByTestId("chat-row-chat-a");
    expect(screen.queryByTestId("orchestrator-pin")).toBeNull();
    expect(screen.queryByTestId("orchestrator-pin-open")).toBeNull();
    expect(screen.queryByTestId("orchestrator-pin-link")).toBeNull();
    expect(screen.queryByTestId("chat-row-orch-1")).toBeNull();
  });

  it("never links another member's orchestrator and never resumes it", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat, otherOrchestratorChat],
    });

    // The pin is the reader's own open/create control, never a link onto the
    // other member's session — and that session is no ordinary row either.
    const pin = await screen.findByTestId("orchestrator-pin");
    expect(within(pin).queryByTestId("orchestrator-pin-link")).toBeNull();
    expect(within(pin).getByTestId("orchestrator-pin-open").textContent).toContain(
      "Open the project orchestrator",
    );
    expect(screen.queryByTestId("chat-row-orch-other")).toBeNull();
    expect(screen.getByTestId("chat-row-chat-a")).toBeTruthy();
  });

  it("ignores an archived orchestrator: the pin still offers to open one", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat, archivedOrchestratorChat],
    });

    // Serve's own seek skips archived rows (`status <> 'archived'`), so the
    // archived session is neither the pin's link nor a row: the button stays.
    const pin = await screen.findByTestId("orchestrator-pin");
    expect(within(pin).queryByTestId("orchestrator-pin-link")).toBeNull();
    expect(within(pin).getByTestId("orchestrator-pin-open")).toBeTruthy();
    expect(screen.queryByTestId("chat-row-orch-archived")).toBeNull();
  });

  it("links the live session, not the reader's own archived one", async () => {
    renderChatList({
      scope: "proj-1",
      project: orchestratorProject,
      items: [plainChat, archivedOrchestratorChat, orchestratorChat],
    });

    const link = await screen.findByTestId("orchestrator-pin-link");
    expect(link.getAttribute("href")).toBe("/p/proj-1/chats/orch-1");
  });
});
