/**
 * ChatComposer — queue one follow-up while a turn runs (TODO Dogfood D1).
 *
 * While `turnInProgress` is true the controller's send stores ONE queued
 * follow-up instead of being refused; a second send replaces it. When the
 * turn ends the queued prompt goes through the same path as a normal prompt
 * (agent-mail parsing included). Cancel clears it; an archived chat or a
 * lost controller role hands the text back to the input.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useState } from "react";
import { ChatComposer } from "./ChatComposer";
import type { ConversationSession } from "../conversation/useConversationSession";
import {
  claudeProfile,
  conversationFixture,
  meFixture,
  mockFetch,
  projectFixture,
  repositoryId,
  turnFixture,
  type RouteStub,
} from "../../test/fakes";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function stubMutation(mutate = vi.fn()) {
  return {
    mutate,
    isPending: false,
    isSuccess: false,
    isError: false,
    error: null,
  } as unknown as ConversationSession["sendMessage"];
}

function makeSession(overrides: Partial<ConversationSession> = {}): ConversationSession {
  return {
    conversation: { data: conversationFixture } as ConversationSession["conversation"],
    data: conversationFixture,
    activeTurn: undefined,
    control: conversationFixture.control,
    isController: true,
    roleKnown: true,
    canRequestControl: true,
    othersOrchestrator: false,
    nameOf: () => meFixture.display_name,
    events: [],
    status: "live",
    transcript: { items: [], turns: [] } as unknown as ConversationSession["transcript"],
    turnRows: [],
    described: {
      status: "idle",
      record: null,
      active: null,
    } as unknown as ConversationSession["described"],
    turnInProgress: false,
    prompt: "",
    setPrompt: vi.fn(),
    onSend: vi.fn(),
    onDecide: vi.fn(),
    decidingRequestId: null,
    sendMessage: stubMutation(),
    switchAgent: stubMutation() as unknown as ConversationSession["switchAgent"],
    takeControl: stubMutation() as unknown as ConversationSession["takeControl"],
    returnControl: stubMutation() as unknown as ConversationSession["returnControl"],
    cancelTurn: stubMutation() as unknown as ConversationSession["cancelTurn"],
    decide: stubMutation() as unknown as ConversationSession["decide"],
    ...overrides,
  };
}

// The composer's `turnInProgress` comes from the session; the harness owns a
// local copy so a test can end the turn mid-flight (`end-turn` button).
function renderQueuing(
  session: ConversationSession,
  extraRoutes: RouteStub[] = [],
  projectOverride?: Partial<typeof projectFixture>,
) {
  mockFetch([
    ...extraRoutes,
    { path: "/api/v1/me", body: meFixture },
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile] } },
    {
      path: `/api/v1/projects/${projectFixture.id}`,
      body: { ...projectFixture, ...projectOverride },
    },
    { path: `/api/v1/projects/${projectFixture.id}/repos`, body: { items: [] } },
  ]);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  function Wrapper() {
    const [prompt, setPrompt] = useState(session.prompt);
    const [running, setRunning] = useState(session.turnInProgress);
    const merged = { ...session, prompt, setPrompt, turnInProgress: running };
    return (
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ChatComposer session={merged} onOpenWorkflow={vi.fn()} />
          <button type="button" data-testid="end-turn" onClick={() => setRunning(false)}>
            end turn
          </button>
        </MemoryRouter>
      </QueryClientProvider>
    );
  }

  return render(<Wrapper />);
}

function queueViaEnter(text: string) {
  fireEvent.change(screen.getByTestId("composer-input"), { target: { value: text } });
  fireEvent.keyDown(screen.getByTestId("composer-input"), { key: "Enter" });
}

describe("ChatComposer queue-while-running (TODO Dogfood D1)", () => {
  it("queues the prompt while a turn runs and shows the queued row", () => {
    const sendMutate = vi.fn();
    const session = makeSession({
      turnInProgress: true,
      activeTurn: turnFixture({ status: "running" }),
      sendMessage: stubMutation(sendMutate),
    });
    renderQueuing(session);

    // The footer copy invites queueing instead of refusing.
    const explainer = screen.getByTestId("composer-explainer");
    expect(explainer.textContent).toContain("Send to queue your next prompt, or press Stop.");
    expect(explainer.textContent).not.toContain("refused");
    // Typing stays possible: the textarea is not disabled by the turn and
    // Send stays enabled for queueing.
    const input = screen.getByTestId("composer-input") as HTMLTextAreaElement;
    expect(input.disabled).toBe(false);
    expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(true);

    queueViaEnter("  Check the logs  ");

    const row = screen.getByTestId("composer-queued");
    expect(row.textContent).toContain("Queued — sends when this turn ends");
    expect(screen.getByTestId("composer-queued-text").textContent).toBe("Check the logs");
    // Wraps to three lines instead of truncating to one (phone review).
    const line = screen.getByTestId("composer-queued-text").parentElement!;
    expect(line.className).toContain("line-clamp-3");
    expect(line.className).not.toContain("truncate");
    // The input is cleared and nothing was posted during the turn.
    expect((screen.getByTestId("composer-input") as HTMLTextAreaElement).value).toBe("");
    expect(sendMutate).not.toHaveBeenCalled();
  });

  it("cancel clears the queued row", () => {
    const sendMutate = vi.fn();
    const session = makeSession({
      turnInProgress: true,
      activeTurn: turnFixture({ status: "running" }),
      sendMessage: stubMutation(sendMutate),
    });
    renderQueuing(session);

    queueViaEnter("Check the logs");
    expect(screen.getByTestId("composer-queued")).toBeTruthy();

    fireEvent.click(screen.getByTestId("composer-queued-cancel"));
    expect(screen.queryByTestId("composer-queued")).toBeNull();

    // A cancelled prompt is not sent when the turn ends either.
    fireEvent.click(screen.getByTestId("end-turn"));
    expect(sendMutate).not.toHaveBeenCalled();
  });

  it("sends the queued prompt exactly once when the turn ends", () => {
    const sendMutate = vi.fn();
    const session = makeSession({
      turnInProgress: true,
      activeTurn: turnFixture({ status: "running" }),
      sendMessage: stubMutation(sendMutate),
    });
    renderQueuing(session);

    queueViaEnter("Check the logs");
    expect(sendMutate).not.toHaveBeenCalled();

    fireEvent.click(screen.getByTestId("end-turn"));
    expect(sendMutate).toHaveBeenCalledTimes(1);
    expect(sendMutate.mock.calls[0][0]).toEqual({ prompt: "Check the logs" });
    expect(screen.queryByTestId("composer-queued")).toBeNull();
  });

  it("a second queued prompt replaces the first and says so", () => {
    const sendMutate = vi.fn();
    const session = makeSession({
      turnInProgress: true,
      activeTurn: turnFixture({ status: "running" }),
      sendMessage: stubMutation(sendMutate),
    });
    renderQueuing(session);

    queueViaEnter("first prompt");
    expect(screen.getByTestId("composer-queued-text").textContent).toBe("first prompt");

    queueViaEnter("second prompt");
    const row = screen.getByTestId("composer-queued");
    expect(row.textContent).not.toContain("first prompt");
    expect(screen.getByTestId("composer-queued-text").textContent).toBe("second prompt");
    // The replacement is announced to assistive tech.
    expect(screen.getByTestId("composer-queued-live").textContent).toContain("Replaced");

    fireEvent.click(screen.getByTestId("end-turn"));
    expect(sendMutate).toHaveBeenCalledTimes(1);
    expect(sendMutate.mock.calls[0][0]).toEqual({ prompt: "second prompt" });
  });

  it("keeps the agent-mail path for a queued @repo mention when the turn ends", async () => {
    const sendMutate = vi.fn();
    const session = makeSession({
      data: { ...conversationFixture, repository_name: "communication" },
      turnInProgress: true,
      activeTurn: turnFixture({ status: "running" }),
      sendMessage: stubMutation(sendMutate),
    });
    renderQueuing(
      session,
      [
        {
          path: `/api/v1/projects/${projectFixture.id}/repos`,
          body: {
            items: [
              {
                id: repositoryId,
                name: "communication",
                git_url: "https://github.com/example/communication.git",
                default_branch: "main",
              },
              {
                id: "01987a79-aaaa-7000-8000-abcdef012346",
                name: "ops",
                git_url: "https://github.com/example/ops.git",
                default_branch: "main",
              },
            ],
          },
        },
      ],
      { agent_mail_enabled: true },
    );

    queueViaEnter("@ops please check the deploy");
    expect(screen.getByTestId("composer-queued-text").textContent).toBe(
      "@ops please check the deploy",
    );

    // Wait for the repos read to land (the `# issue` chip only exists once the
    // chat's repository is known to be GitHub-hosted) so the queued send runs
    // against the loaded `otherRepos`.
    await screen.findByTestId("chat-issue-button");
    await waitFor(() => {
      expect(screen.getByTestId("composer-mail-hint")).toBeTruthy();
    });

    fireEvent.click(screen.getByTestId("end-turn"));
    expect(sendMutate).toHaveBeenCalledTimes(1);
    expect(sendMutate.mock.calls[0][0]).toEqual({
      prompt: "please check the deploy",
      mail_to: "ops",
    });
  });
});
