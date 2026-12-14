import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { NewChatPane } from "./NewChatPane";
import type { AgentProfile, ConversationSummary } from "../../api/types";
import {
  claudeProfile,
  codexProfile,
  conversationFixture,
  conversationSummaryFixture,
  meFixture,
  mockFetch,
  otherUserId,
  projectFixture,
  requestsTo,
  type RouteStub,
} from "../../test/fakes";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function PathDisplay() {
  const { pathname } = useLocation();
  return <div data-testid="location-path">{pathname}</div>;
}

const recentItems: ConversationSummary[] = Array.from({ length: 6 }, (_, i) => ({
  ...conversationSummaryFixture,
  id: `chat-${i + 1}`,
  project_id: projectFixture.id,
  title: `Recent chat ${i + 1}`,
  last_agent_line: `Last line ${i + 1}`,
}));

/**
 * Another member's project orchestrator session (ADR-0095): the project's
 * conversation list carries it among the rows, but it is that project's chats
 * pin — never a chat this pane offers to pick up.
 */
const orchestratorItem: ConversationSummary = {
  ...conversationSummaryFixture,
  id: "orch-1",
  project_id: projectFixture.id,
  title: "Project orchestrator",
  kind: "orchestrator",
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

const repoFixture = (name: string) => ({
  id: `01987a79-aaaa-7000-8000-${name}`,
  project_id: projectFixture.id,
  name,
  git_url: `https://github.com/example/${name}.git`,
  default_branch: "main",
  created_at: "2026-10-14T15:00:00Z",
});

/**
 * A bound folder (ADR-0096 § 3): the kind the server states, the path it carries
 * instead of a branch, and no `default_branch` — a folder has none. Whether this
 * pane may offer it is the deployment's answer, not the row's: ADR-0096 § 3 admits
 * an in-place folder on `communication local` only, so the same fixture has to be
 * offered there and hidden on a team replica, and both cases are tested below.
 */
/** ADR-0096 L-D4's two answers to `GET /auth/providers`, as one read call each. A
 * team deployment answers a bare array (and a client that cannot read the body is
 * read as team, which is why the default here is the array rather than the local
 * object); a `communication local` replica answers the object with `local: true`,
 * and that is the only answer on which a folder row can be bound at all. */
const teamProviders: unknown[] = [];
const localProviders = { providers: [], local: true };

const folderFixture = (name: string, path: string) => ({
  id: `01987a79-f01d-7000-8000-${name}`,
  project_id: projectFixture.id,
  name,
  git_url: `file://${path}`,
  default_branch: "",
  created_at: "2026-10-14T15:00:00Z",
  kind: "local_folder",
  path,
  local_vcs: "none",
  execution_policy: "os_user",
});

/**
 * A profile the local folder arm can run (ADR-0096 § 3): the picker offers a bound
 * folder under this one and refuses to offer it under `claudeProfile`, because the
 * profile's `permission_mode` is the half of the pair the create body cannot change.
 */
const osUserProfile: AgentProfile = {
  ...claudeProfile,
  id: "01987a71-0505-7000-8000-osuser0001",
  permission_mode: "os_user",
};

function renderNewChat(
  scope: string | null,
  items: ConversationSummary[] = recentItems,
  repos: unknown[] = [],
  providers: unknown = teamProviders,
  profiles: unknown[] = [claudeProfile],
) {
  const createdConv = { ...conversationFixture, id: "new-conv-1" };
  const routes: RouteStub[] = [
    { path: "/api/v1/me", body: meFixture },
    { path: "/auth/providers", body: providers },
    { path: "/api/v1/projects", body: { items: [projectFixture] } },
    { path: "/api/v1/agent-profiles", body: { items: profiles } },
    { path: `/api/v1/projects/${projectFixture.id}/repos`, body: { items: repos } },
    { path: "/api/v1/conversations", method: "GET", body: { items, next_cursor: null } },
    { path: `/api/v1/projects/${projectFixture.id}/conversations`, method: "GET", body: { items } },
    {
      path: `/api/v1/projects/${projectFixture.id}/conversations`,
      method: "POST",
      status: 201,
      body: createdConv,
    },
  ];
  const { requests } = mockFetch(routes);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[scope ? `/p/${scope}/chats/new` : "/chats/new"]}>
        <Routes>
          <Route
            path="*"
            element={
              <>
                <NewChatPane scope={scope} />
                <PathDisplay />
              </>
            }
          />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

describe("NewChatPane", () => {
  it("asks for the new chat with the one placeholder sentence, in both scopes", async () => {
    renderNewChat(null, []);
    const allScope = await screen.findByTestId("new-chat-prompt-input");
    expect(allScope.getAttribute("placeholder")).toBe("Ask, plan, or hand off a task…");
    cleanup();

    renderNewChat(projectFixture.id, []);
    const projectScope = await screen.findByTestId("new-chat-prompt-input");
    expect(projectScope.getAttribute("placeholder")).toBe("Ask, plan, or hand off a task…");
  });

  it("creates a conversation with first prompt and navigates to the new chat", async () => {
    const { requests } = renderNewChat(projectFixture.id, []);

    await screen.findByTestId("new-chat-prompt");
    await screen.findByText(claudeProfile.name);
    // In project scope the picker is gone; the project wears a fixed chip.
    expect(screen.queryByTestId("new-chat-project-chip")).toBeNull();

    const input = screen.getByTestId("new-chat-prompt-input");
    fireEvent.change(input, { target: { value: "Investigate flaky test" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));

    await waitFor(() => {
      expect(screen.getByTestId("location-path").textContent).toBe(
        `/p/${projectFixture.id}/chats/new-conv-1`,
      );
    });

    const posts = requestsTo(
      requests,
      `/api/v1/projects/${projectFixture.id}/conversations`,
      "POST",
    );
    expect(posts).toHaveLength(1);
    expect(JSON.parse(posts[0].body!)).toEqual({
      agent_profile_id: claudeProfile.id,
      title: "Investigate flaky test",
      prompt: "Investigate flaky test",
    });
  });

  it("lists the five chats after the first three when there are more than three", async () => {
    renderNewChat(null, recentItems);

    const pickUp = await screen.findByTestId("new-chat-pick-up");
    expect(pickUp.textContent).toContain("OR PICK UP");
    // The first three are already at the top of the left list.
    expect(screen.queryByTestId("new-chat-recent-chat-1")).toBeNull();
    expect(screen.queryByTestId("new-chat-recent-chat-3")).toBeNull();
    expect(screen.getByTestId("new-chat-recent-chat-4").getAttribute("href")).toBe("/chats/chat-4");
    expect(screen.getByTestId("new-chat-recent-chat-6")).toBeTruthy();
    expect(pickUp.querySelectorAll("a")).toHaveLength(3);
  });

  // ADR-0095: a project orchestrator session is that project's chats pin, not
  // a chat to pick up — and the filter runs BEFORE the rank slice, so the
  // session neither reaches the row nor costs a real chat its slot.
  it("drops a project orchestrator out of OR PICK UP before the rank slice", async () => {
    renderNewChat(null, [...recentItems.slice(0, 3), orchestratorItem]);

    const pickUp = await screen.findByTestId("new-chat-pick-up");
    expect(screen.queryByTestId("new-chat-recent-orch-1")).toBeNull();
    expect(screen.queryByText("Project orchestrator")).toBeNull();
    // Three real chats remain, three rows: the slice never shifted past them.
    expect(pickUp.querySelectorAll("a")).toHaveLength(3);
    expect(screen.getByTestId("new-chat-recent-chat-1")).toBeTruthy();
    expect(screen.getByTestId("new-chat-recent-chat-3")).toBeTruthy();
  });

  it("starts at the newest chat on a phone, where no left list is on screen", async () => {
    const original = window.matchMedia;
    window.matchMedia = ((query: string) => ({
      matches: query.includes("768"),
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    })) as unknown as typeof window.matchMedia;
    try {
      renderNewChat(null, recentItems);
      await screen.findByTestId("new-chat-pick-up");
      expect(screen.getByTestId("new-chat-recent-chat-1")).toBeTruthy();
      expect(screen.getByTestId("new-chat-recent-chat-3")).toBeTruthy();
    } finally {
      window.matchMedia = original;
    }
  });

  it("badges a pick-up row whose chat waits on my permission prompt, as the sidebar does", async () => {
    const items = recentItems.slice(0, 2).map((chat, i) => ({
      ...chat,
      control: { ...chat.control, kind: "human" as const, user_id: meFixture.id },
      pending_permission: i === 0,
    }));
    renderNewChat(null, items);
    await screen.findByTestId("new-chat-recent-chat-1");
    await waitFor(() =>
      expect(screen.getByTestId("new-chat-recent-status-chat-1").textContent).toBe("! you"),
    );
    expect(screen.queryByTestId("new-chat-recent-status-chat-2")).toBeNull();
  });

  it("lists every chat when there are three or fewer", async () => {
    renderNewChat(null, recentItems.slice(0, 2));
    await screen.findByTestId("new-chat-recent-chat-1");
    expect(screen.getByTestId("new-chat-recent-chat-2")).toBeTruthy();
    expect(screen.getByTestId("new-chat-pick-up").querySelectorAll("a")).toHaveLength(2);
    cleanup();

    renderNewChat(null, recentItems.slice(0, 3));
    await screen.findByTestId("new-chat-recent-chat-1");
    expect(screen.getByTestId("new-chat-recent-chat-3")).toBeTruthy();
    expect(screen.getByTestId("new-chat-pick-up").querySelectorAll("a")).toHaveLength(3);
  });

  it("caps the list at the next five chats", async () => {
    renderNewChat(
      null,
      Array.from({ length: 10 }, (_, i) => ({
        ...recentItems[0],
        id: `chat-${i + 1}`,
        title: `Recent chat ${i + 1}`,
      })),
    );

    await screen.findByTestId("new-chat-recent-chat-4");
    expect(screen.getByTestId("new-chat-recent-chat-8")).toBeTruthy();
    expect(screen.queryByTestId("new-chat-recent-chat-9")).toBeNull();
    expect(screen.getByTestId("new-chat-pick-up").querySelectorAll("a")).toHaveLength(5);
  });

  it("gives each pick-up row its resume arrow, and the project tag only at All scope", async () => {
    renderNewChat(null, recentItems.slice(0, 3));
    const allScopeRow = await screen.findByTestId("new-chat-recent-chat-1");
    const icon = allScopeRow.querySelector("svg");
    expect(icon).toBeTruthy();
    expect(icon?.getAttribute("class")).toContain("text-accent-edge");
    const tag = screen.getByTestId("new-chat-recent-project-chat-1");
    expect(tag.textContent).toBe(projectFixture.name);
    expect(tag.getAttribute("class")).toContain("font-mono");
    // The project tag sits before the age.
    expect(
      Array.from(allScopeRow.querySelectorAll("span")).indexOf(tag) <
        Array.from(allScopeRow.querySelectorAll("span")).indexOf(
          allScopeRow.querySelector(".text-faint")!,
        ),
    ).toBe(true);
    cleanup();

    renderNewChat(projectFixture.id, recentItems.slice(0, 3));
    const scopedRow = await screen.findByTestId("new-chat-recent-chat-1");
    expect(scopedRow.querySelector("svg")).toBeTruthy();
    expect(screen.queryByTestId("new-chat-recent-project-chat-1")).toBeNull();
    // A scoped row shows no project name at all.
    expect(scopedRow.textContent).not.toContain(projectFixture.name);
  });

  it("centres the block in the pane and caps the box and list at 700px", async () => {
    renderNewChat(projectFixture.id, recentItems.slice(0, 2));

    const body = await screen.findByTestId("new-chat-body");
    // 740 − the 20px side padding on each side = the README's 700px box.
    expect(body.getAttribute("class")).toContain("max-w-[740px]");
    expect(body.getAttribute("class")).toContain("px-[20px]");
    expect(body.getAttribute("class")).toContain("min-h-full");
    expect(body.getAttribute("class")).toContain("justify-center");
    expect(body.getAttribute("class")).toContain("py-[48px]");
    // Phone (below 768px): start at the top with 24px of padding.
    expect(body.getAttribute("class")).toContain("max-md:justify-start");
    expect(body.getAttribute("class")).toContain("max-md:pt-[24px]");

    // The prompt box and the OR PICK UP list are the block's only children.
    await screen.findByTestId("new-chat-pick-up");
    expect(screen.getByTestId("new-chat-prompt").parentElement).toBe(body);
    expect(screen.getByTestId("new-chat-pick-up").parentElement).toBe(body);
  });

  it("shows the project as a fixed chip in a project scope and the picker at All scope", async () => {
    renderNewChat(projectFixture.id, []);
    const chip = await screen.findByTestId("chat-new-project-fixed");
    expect(chip.textContent).toContain(projectFixture.name);
    expect(chip.hasAttribute("disabled")).toBe(true);
    expect(screen.queryByTestId("new-chat-project-menu")).toBeNull();
    fireEvent.click(chip);
    expect(screen.queryByTestId("new-chat-project-menu")).toBeNull();
    cleanup();

    renderNewChat(null, []);
    await screen.findByTestId("new-chat-project-chip");
    expect(screen.queryByTestId("chat-new-project-fixed")).toBeNull();
  });
});

describe("the repository chip", () => {
  const postBody = (requests: ReturnType<typeof requestsTo>) =>
    JSON.parse(
      requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0].body!,
    );

  it("shows the chip for a single repository, preselected, and sends its name", async () => {
    const { requests } = renderNewChat(null, [], [repoFixture("api")]);

    const chip = await screen.findByTestId("new-chat-repo-chip");
    await waitFor(() => expect(chip.textContent).toContain("api"));
    expect(chip.textContent).toContain("api");

    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), {
      target: { value: "Fix the flaky test" },
    });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    expect(postBody(requests).repository).toBe("api");
  });

  it('keeps the menu\'s "Whole project" row and sends no repository with two', async () => {
    const { requests } = renderNewChat(null, [], [repoFixture("api"), repoFixture("web")]);

    const chip = await screen.findByTestId("new-chat-repo-chip");
    await waitFor(() => expect(chip.textContent).toContain("Whole project"));

    fireEvent.click(screen.getByTestId("new-chat-repo-chip"));
    expect(await screen.findByTestId("new-chat-repo-all")).toBeTruthy();

    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), {
      target: { value: "Bump the api client" },
    });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    expect(postBody(requests)).not.toHaveProperty("repository");
  });

  it("shows no chip at all for a project with no repositories", async () => {
    renderNewChat(null, [], []);
    await screen.findByTestId("new-chat-prompt-send");
    expect(screen.queryByTestId("new-chat-repo-chip")).toBeNull();
  });

  // ADR-0096 § 3 (L2-B4b): a bound folder is bindable, on the deployment that can
  // run the turn — so this is the TEAM case, where the row is not offered. A team
  // replica has no folder rows and no worker that could chat one in place, and the
  // read that decides is the same one the Repositories panel asks (`local: false`,
  // which is also what a failed read leaves it on). The folder is never hidden from
  // the project: the panel still lists it with its path.
  it("omits a bound folder from the chip, the menu and the one-repository preselect on a team replica", async () => {
    const { requests } = renderNewChat(
      null,
      [],
      [repoFixture("api"), folderFixture("my-app", "/home/u/app")],
      teamProviders,
    );

    // Exactly one BINDABLE repository, so the rule "one repository is preselected"
    // still fires — the folder does not count toward it and does not defeat it.
    const chip = await screen.findByTestId("new-chat-repo-chip");
    await waitFor(() => expect(chip.textContent).toContain("api"));

    fireEvent.click(chip);
    const menu = await screen.findByTestId("new-chat-repo-menu");
    expect(menu.textContent).not.toContain("my-app");
    expect(screen.queryByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app")).toBeNull();

    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), { target: { value: "Ship it" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    // And the body carries the remote the operator could see, never the folder the
    // server would refuse.
    expect(
      JSON.parse(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0]
          .body!,
      ),
    ).toMatchObject({ repository: "api" });
  });

  it("shows no chip when the project's only repository is a bound folder on a team replica", async () => {
    // The folder row exists and nothing may be bound to it, which is the same shape
    // as "no repositories": a chip whose every row the server will refuse is worse
    // than no chip at all.
    renderNewChat(null, [], [folderFixture("my-app", "/home/u/app")], teamProviders);
    await screen.findByTestId("new-chat-prompt-send");
    expect(screen.queryByTestId("new-chat-repo-chip")).toBeNull();
  });

  // ADR-0096 § 3 (L2-B4b) on the local replica, where the turn really can run: the
  // folder is offered, says what it is, and is what the create body carries. The tag
  // is not decoration — a folder row and a remote row differ in whether the agent
  // edits the directory the operator was already looking at, and a picker that drew
  // them the same would leave that to memory.
  it("offers a bound folder in local mode, tagged, and binds the chat to it", async () => {
    const { requests } = renderNewChat(
      null,
      [],
      [repoFixture("api"), folderFixture("my-app", "/home/u/app")],
      localProviders,
      [osUserProfile],
    );

    // The folder does not count toward ADR-0067's one-repository rule in either
    // direction: the remote is preselected exactly as it was when the folder row was
    // hidden, because the row the person must choose by hand is the one that moves the
    // agent into their directory.
    const chip = await screen.findByTestId("new-chat-repo-chip");
    await waitFor(() => expect(chip.textContent).toContain("api"));

    fireEvent.click(chip);
    const menu = await screen.findByTestId("new-chat-repo-menu");
    const row = await screen.findByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app");
    expect(row.textContent).toContain("my-app");
    const tag = await screen.findByTestId("repo-folder-tag-my-app");
    expect(tag.textContent).toBe("Folder");
    expect(menu.textContent).toContain("api"); // the remote is still there beside it

    fireEvent.click(row);
    await waitFor(() => expect(chip.textContent).toContain("my-app"));
    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), { target: { value: "Fix it" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    // The body names the folder by the row's name — the shape the create route
    // resolves, kind and all, and refuses when the chosen profile is not `os_user`.
    expect(
      JSON.parse(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0]
          .body!,
      ),
    ).toMatchObject({ repository: "my-app" });
  });

  // Finding 11, the half that is not a filter. ADR-0067's one-repository preselect
  // exists to spare a stranger the click; a folder is not a stranger's repository. The
  // directory was bound by a person who chose it, and the turn that runs in it writes
  // there with the operator's own account: picking it for someone is the one default
  // this pane does not get to have, even where it is the only row on offer.
  it("never preselects a folder, even when it is the only repository on offer", async () => {
    const { requests } = renderNewChat(
      null,
      [],
      [folderFixture("my-app", "/home/u/app")],
      localProviders,
      [osUserProfile],
    );
    const chip = await screen.findByTestId("new-chat-repo-chip");
    await waitFor(() => expect(chip.textContent).toContain("Whole project"));
    expect(chip.textContent).not.toContain("my-app");

    // And it is still a row a person may choose by hand.
    fireEvent.click(chip);
    fireEvent.click(await screen.findByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app"));
    await waitFor(() => expect(chip.textContent).toContain("my-app"));
    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), { target: { value: "Fix it" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
  });

  // Finding 11, the gate itself: the row is the pair, and the pair is the profile.
  // `local` says a worker exists that could run the turn; the chosen agent says whether
  // THIS chat is the one it would run. A pane that offered the row under an `ask` agent
  // handed the person a chat that dies on its first turn.
  it("withholds a bound folder while the chosen agent does not run os_user", async () => {
    const { requests } = renderNewChat(
      null,
      [],
      [repoFixture("api"), folderFixture("my-app", "/home/u/app")],
      localProviders,
    );

    const chip = await screen.findByTestId("new-chat-repo-chip");
    // One BINDABLE repository, so ADR-0067's preselect still fires on the remote.
    await waitFor(() => expect(chip.textContent).toContain("api"));

    fireEvent.click(chip);
    const menu = await screen.findByTestId("new-chat-repo-menu");
    expect(screen.queryByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app")).toBeNull();
    // Withheld, not vanished: the project's repository panel lists the folder, so the
    // picker says why it is missing rather than disagreeing with the screen beside it.
    const hint = await screen.findByTestId("new-chat-repo-folder-hint");
    expect(hint.textContent).toContain("my-app");
    expect(hint.textContent).toContain("os_user");
    expect(menu.textContent).toContain("api");

    // The create body carries the remote the operator could see, never the folder the
    // store would refuse.
    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), { target: { value: "Fix it" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    expect(
      JSON.parse(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0]
          .body!,
      ),
    ).toMatchObject({ repository: "api" });
  });

  // The gate reads the profile, so changing the profile changes the row: this is the
  // same pair, seen as a person moves through it.
  it("offers the folder the moment an os_user agent is the chosen one", async () => {
    const { requests } = renderNewChat(
      null,
      [],
      [repoFixture("api"), folderFixture("my-app", "/home/u/app")],
      localProviders,
      [claudeProfile, osUserProfile],
    );
    const chip = await screen.findByTestId("new-chat-repo-chip");
    // The first profile is `ask`, so the folder is not on offer and the remote is.
    await waitFor(() => expect(chip.textContent).toContain("api"));

    fireEvent.click(chip);
    expect(await screen.findByTestId("new-chat-repo-menu")).toBeTruthy();
    expect(screen.queryByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app")).toBeNull();
    fireEvent.keyDown(document, { key: "Escape" });

    fireEvent.click(await screen.findByTestId("new-chat-agent-picker"));
    fireEvent.click(await screen.findByTestId("agent-option-01987a71-0505-7000-8000-osuser0001"));
    await waitFor(() =>
      expect(screen.getByTestId("agent-picker-label").textContent).toContain("Claude Code"),
    );

    fireEvent.click(screen.getByTestId("new-chat-repo-chip"));
    const row = await screen.findByTestId("new-chat-repo-01987a79-f01d-7000-8000-my-app");
    expect(row.textContent).toContain("my-app");

    // And a folder picked by hand is dropped when the agent moves away from it, rather
    // than kept as a scope the next turn cannot run.
    fireEvent.click(row);
    await waitFor(() => expect(chip.textContent).toContain("my-app"));
    fireEvent.click(await screen.findByTestId("new-chat-agent-picker"));
    fireEvent.click(await screen.findByTestId("agent-option-01987a71-2222-7000-8000-abcdef012345"));
    await waitFor(() => expect(chip.textContent).not.toContain("my-app"));
    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), { target: { value: "Fix it" } });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    expect(
      JSON.parse(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0]
          .body!,
      ),
    ).not.toHaveProperty("repository");
  });
});

/** The pane for a project whose default agent is NOT the first profile, with
 * the profile list and both project reads stubbed. */
function renderScopedWithDefault(defaultId: string | null, defaultName: string | null) {
  const scopedProject = {
    ...projectFixture,
    default_agent_profile_id: defaultId,
    default_agent_profile_name: defaultName,
  };
  const routes: RouteStub[] = [
    { path: "/api/v1/me", body: meFixture },
    { path: "/api/v1/projects", body: { items: [scopedProject] } },
    { path: `/api/v1/projects/${projectFixture.id}`, method: "GET", body: scopedProject },
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile, codexProfile] } },
    { path: `/api/v1/projects/${projectFixture.id}/repos`, body: { items: [] } },
    {
      path: `/api/v1/projects/${projectFixture.id}/conversations`,
      method: "GET",
      body: { items: [] },
    },
    {
      path: `/api/v1/projects/${projectFixture.id}/conversations`,
      method: "POST",
      status: 201,
      body: { ...conversationFixture, id: "new-conv-1" },
    },
  ];
  const { requests } = mockFetch(routes);
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[`/p/${projectFixture.id}/chats/new`]}>
        <Routes>
          <Route
            path="*"
            element={
              <>
                <NewChatPane scope={projectFixture.id} />
                <PathDisplay />
              </>
            }
          />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

describe("the agent chip's starting profile (ADR-0086)", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    // The per-project agent memory is this browser's, not the suite's.
    localStorage.clear();
  });

  it("preselects the project's default agent, not the first profile", async () => {
    renderScopedWithDefault(codexProfile.id, codexProfile.name);

    await waitFor(() =>
      expect(screen.getByTestId("new-chat-agent-picker").textContent).toContain(codexProfile.name),
    );
  });

  it("the choice stored for this project wins over the project's default", async () => {
    localStorage.setItem(`communication.home.agent.${projectFixture.id}`, claudeProfile.id);
    renderScopedWithDefault(codexProfile.id, codexProfile.name);

    await waitFor(() =>
      expect(screen.getByTestId("new-chat-agent-picker").textContent).toContain(claudeProfile.name),
    );
  });

  it("a default that is no longer offered falls back to the first profile", async () => {
    renderScopedWithDefault("deleted-profile", "Deleted profile");

    await waitFor(() =>
      expect(screen.getByTestId("new-chat-agent-picker").textContent).toContain(claudeProfile.name),
    );
    expect(screen.getByTestId("new-chat-agent-picker").textContent).not.toContain("Deleted");
  });

  it("starts a chat on the preselected default, and remembers a pick for the project", async () => {
    const { requests } = renderScopedWithDefault(codexProfile.id, codexProfile.name);

    await waitFor(() =>
      expect(screen.getByTestId("new-chat-agent-picker").textContent).toContain(codexProfile.name),
    );
    fireEvent.change(screen.getByTestId("new-chat-prompt-input"), {
      target: { value: "Skim the failing suite" },
    });
    fireEvent.click(screen.getByTestId("new-chat-prompt-send"));

    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST"),
      ).toHaveLength(1),
    );
    expect(
      JSON.parse(
        requestsTo(requests, `/api/v1/projects/${projectFixture.id}/conversations`, "POST")[0]
          .body!,
      ).agent_profile_id,
    ).toBe(codexProfile.id);

    // A pick made here is the same per-project memory the Home box writes.
    fireEvent.click(screen.getByTestId("new-chat-agent-picker"));
    fireEvent.click(await screen.findByTestId(`agent-option-${claudeProfile.id}`));
    expect(localStorage.getItem(`communication.home.agent.${projectFixture.id}`)).toBe(
      claudeProfile.id,
    );
  });
});
