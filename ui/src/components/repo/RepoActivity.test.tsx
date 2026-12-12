/**
 * The repo feed's chat rows and the chat's SCOPE (rcn-2e works-in-moved,
 * round 9): a feed row names the chat by its title, state and AGENT
 * profile — never by a repository. A whole-project chat carried into the
 * feed by the server's own `?repository=` filter is not renamed after the
 * page's repository, and no workspace fallback exists in this component
 * for a repo crumb to name.
 */
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";
import { buildActivityRows, RepoActivity } from "./RepoActivity";
import { conversationFixture, conversationSummaryFixture, projectFixture } from "../../test/fakes";
import { testidOf } from "../../lib/format";
import type { ConversationSummary } from "../../api/types";

afterEach(cleanup);

function renderFeed(rows: ReturnType<typeof buildActivityRows>) {
  render(
    <MemoryRouter>
      <RepoActivity
        rows={rows}
        nameFor={() => null}
        profileNameFor={() => "Claude Code"}
        meId={null}
        repositoryName="web"
        projectId={projectFixture.id}
        runsPending={false}
        runsError={null}
        onRetryRuns={() => {}}
        retryingRuns={false}
        chatsPending={false}
        chatsError={null}
        onRetryChats={() => {}}
        retryingChats={false}
      />
    </MemoryRouter>,
  );
}

describe("the repo feed's chat rows never name the chat's repository", () => {
  it("a chat with no repository answers as title · state · agent — no repo crumb anywhere on the row", () => {
    const chat: ConversationSummary = {
      ...conversationFixture,
      title: "Move the billing service",
      repository_id: null,
      repository_name: null,
    };
    renderFeed(buildActivityRows([], [chat]));
    const row = screen.getByTestId(`repo-chat-row-${testidOf(chat.id)}`);
    expect(row.textContent).toContain("Move the billing service");
    expect(row.textContent).toContain("Claude Code");
    // No repository crumb: the page's own repository and any workspace
    // checkout are not the chat's scope, and the row prints neither.
    expect(row.textContent).not.toContain("web");
    expect(row.textContent).not.toContain("server");
  });

  it("a chat the wire answers with a repository still rows as title · state · agent", () => {
    const chat: ConversationSummary = {
      ...conversationFixture,
      title: "Fix the flaky checkout",
      repository_id: "01987a79-aaaa-7000-8000-abcdef033333",
      repository_name: "server",
    };
    renderFeed(buildActivityRows([], [chat]));
    const row = screen.getByTestId(`repo-chat-row-${testidOf(chat.id)}`);
    expect(row.textContent).toContain("Fix the flaky checkout");
    // The row's fourth cell is the agent, and the wire's repository name
    // never rides a feed row — the repository it answers is the PAGE's,
    // printed once in the page header, not on every chat.
    expect(row.textContent).toContain("Claude Code");
    expect(row.textContent).not.toContain("server");
    expect(row.textContent).not.toContain("web");
  });

  it("a run-origin chat still stored with the raw id title rows in words, not raw ids (round-16)", () => {
    // The legacy server naming (`run 01a1a992 /plan attempt 1`) with the row's
    // own run_link beside it: the feed renders the same worded form the
    // threads pane says, from the link's node key and run id.
    const chat: ConversationSummary = {
      ...conversationSummaryFixture,
      title: "run 01a1a992 /build_until_verified[1]/code_review attempt 1",
      origin: "run",
      run_link: {
        run_id: "01a1a992-8822-7000-8000-abcdef000000",
        node_execution_id: "01987a80-aaaa-7000-8000-abcdef000001",
        node_instance_key: "/build_until_verified[1]/code_review",
        node_id: "code_review",
        attempt_id: "01987a80-bbbb-7000-8000-abcdef000002",
        attempt_number: 1,
      },
    };
    renderFeed(buildActivityRows([], [chat]));
    const row = screen.getByTestId(`repo-chat-row-${testidOf(chat.id)}`);
    expect(row.textContent).toContain("Code review · run #01a1");
    expect(row.textContent).not.toContain(chat.title);
  });
});

/**
 * ADR-0095: the repo page's ACTIVITY feed reads the same repository-scoped
 * conversation list as the lane cards, and that list carries the project's
 * orchestrator session. The orchestrator is the chats pin (ChatList), never an
 * ordinary THREAD row in the feed — the same one-line filter RepoLanes applies.
 */
describe("the repo feed carries no orchestrator session (ADR-0095)", () => {
  const chat: ConversationSummary = {
    ...conversationSummaryFixture,
    id: "01a19c03-0000-7000-8000-0000000000d3",
    title: "Move the billing service",
    updated_at: "2026-10-14T18:05:00Z",
  };
  const orchestrator: ConversationSummary = {
    ...conversationSummaryFixture,
    id: "01a19c04-0000-7000-8000-0000000000d4",
    title: "Project orchestrator",
    kind: "orchestrator",
    updated_at: "2026-10-14T18:10:00Z",
  };

  it("buildActivityRows drops the orchestrator conversation and keeps the real thread", () => {
    const rows = buildActivityRows([], [orchestrator, chat]);
    expect(rows.map((row) => row.conversation?.id)).toEqual([chat.id]);
  });

  it("draws no THREAD row for an orchestrator session", () => {
    renderFeed(buildActivityRows([], [orchestrator, chat]));
    expect(screen.queryByTestId(`repo-chat-row-${testidOf(orchestrator.id)}`)).toBeNull();
    expect(screen.getByTestId(`repo-chat-row-${testidOf(chat.id)}`)).toBeTruthy();
  });

  it("an orchestrator-only repository answers with the empty state, not a lone pin row", () => {
    renderFeed(buildActivityRows([], [orchestrator]));
    expect(screen.getByTestId("repo-activity-empty")).toBeTruthy();
    expect(screen.queryByTestId(`repo-chat-row-${testidOf(orchestrator.id)}`)).toBeNull();
  });
});
