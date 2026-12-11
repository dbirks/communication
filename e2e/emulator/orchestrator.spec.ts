// orchestrator.spec.ts — the ADR-0095 project orchestrator, end to end on the
// surfaces a person actually touches: the project's Orchestrator Block on
// Manage → Project Detail (off → on → off), the repository row's
// "Orchestrator answers" picker that only exists once the project names a
// profile, and the orchestrator pin at the top of that project's chats.
//
// The journey never sends a prompt: no agent run is involved, so the proof is
// entirely the settings' round trip through the UI plus the pin's navigation.
// Everything it creates is stamped with the pass timestamp, so passes never
// collide with each other — but nothing is torn down: the API has no project
// delete, so every pass leaves its project, repository and agent profile in the
// lab for good (the profile is never launched, so the leftovers idle).
import { test, expect, apiMutate } from "./fixtures";
import { EMU_ADMIN_STATE, EMU_BASE_URL } from "./env";
import type { Page } from "@playwright/test";

/** The fields of `GET /api/v1/projects/{id}` this journey reads back. */
interface ProjectRead {
  id: string;
  name: string;
  version: number;
  my_role: string;
  orchestrator_profile_id: string | null;
  orchestrator_profile_name: string | null;
}

/** One repository of `GET /api/v1/projects/{id}/repos`. */
interface RepoRead {
  id: string;
  name: string;
  orchestrator_answers?: string;
}

/** The project read, straight from the API (never the page's cache). */
async function readProject(page: Page, projectId: string): Promise<ProjectRead> {
  const res = await page.request.get(`${EMU_BASE_URL}/api/v1/projects/${projectId}`);
  expect(res.status(), `GET /api/v1/projects/${projectId.slice(0, 8)} answers the project`).toBe(
    200,
  );
  return (await res.json()) as ProjectRead;
}

/** The repository read, straight from the API. */
async function readRepo(page: Page, projectId: string, repoId: string): Promise<RepoRead> {
  const res = await page.request.get(`${EMU_BASE_URL}/api/v1/projects/${projectId}/repos`);
  expect(res.status(), "GET /api/v1/projects/{id}/repos answers the repositories").toBe(200);
  const body = (await res.json()) as { items?: RepoRead[] };
  const repo = (body.items ?? []).find((item) => item.id === repoId);
  expect(repo, `the repository ${repoId.slice(0, 8)} is on the project`).toBeTruthy();
  // `toBeTruthy()` is not a narrowing guard, so the type is restated here.
  return repo as RepoRead;
}

/**
 * Whether this project already has an orchestrator conversation, read straight
 * from the list the page itself renders from. The pin's shape is decided by
 * exactly this (ChatList hands OrchestratorPin the `kind: orchestrator` row),
 * so the journey branches on the server's answer instead of on which button the
 * DOM happened to render — a broken POST path can then never hide behind a
 * replay's link.
 */
async function orchestratorConversationExists(page: Page, projectId: string): Promise<boolean> {
  const res = await page.request.get(`${EMU_BASE_URL}/api/v1/projects/${projectId}/conversations`);
  expect(res.status(), "GET /api/v1/projects/{id}/conversations answers").toBe(200);
  const body = (await res.json()) as { items?: { kind?: string }[] };
  return (body.items ?? []).some((item) => item.kind === "orchestrator");
}

/**
 * `POST /api/v1/agent-profiles` with a launcher the registry carries. The
 * registry — not a hardcoded id — names the launcher, because the lab's own
 * `GET /api/v1/launchers` is what says which ones exist here; this journey
 * never launches the profile, so registered-but-untested is honest enough.
 */
async function createAgentProfile(page: Page, name: string): Promise<{ id: string; name: string }> {
  const launchers = await page.request.get(`${EMU_BASE_URL}/api/v1/launchers`);
  expect(launchers.status(), "the lab serves its launcher registry").toBe(200);
  const rows =
    ((await launchers.json()) as { launchers?: { id: string; registered: boolean }[] }).launchers ??
    [];
  const launcherId = (rows.find((row) => row.registered) ?? rows[0])?.id ?? "";
  expect(launcherId, "the launcher registry answers with at least one launcher").toBeTruthy();
  const created = await apiMutate(page, "POST", `${EMU_BASE_URL}/api/v1/agent-profiles`, {
    name,
    launcher_id: launcherId,
  });
  const body = await created.text();
  expect(
    created.status(),
    `POST /api/v1/agent-profiles creates the orchestrator's profile (got ${created.status()}: ${body.slice(0, 200)})`,
  ).toBe(201);
  const profile = JSON.parse(body) as { id: string; name: string };
  expect(profile.id, "the new profile has an id").toMatch(/^[0-9a-f-]{36}$/);
  expect(profile.name, "the new profile carries the name the journey wrote").toBe(name);
  return profile;
}

test.describe("admin project orchestrator journey (ADR-0095)", () => {
  test.use({ storageState: EMU_ADMIN_STATE });

  test("orchestrator off, on, a routine repository, the chats pin, then off", async ({
    page,
    emu,
  }) => {
    // 8 emu.screen() captures (reflow + overlap + clip + target + mock-data at
    // two viewports each), 6 API seeds and 4 navigations: 180s made a slow pass
    // fail on the timeout instead of the assertion that was actually late.
    test.setTimeout(300_000);
    const ts = Date.now().toString(36);
    const projectName = `Emu Orchestrator ${ts}`;
    const repoName = `emu-orch-${ts}`;
    const profileName = `Emu Orchestrator Agent ${ts}`;

    // 1. Seed: a project of its own, one repository, one agent profile — all
    //    through the API, so nothing here depends on a seeded lab project.
    const projectRes = await apiMutate(page, "POST", `${EMU_BASE_URL}/api/v1/projects`, {
      name: projectName,
      description: "emulator ADR-0095 orchestrator journey",
    });
    const projectBody = await projectRes.text();
    expect(
      projectRes.status(),
      `the project is created (got ${projectRes.status()}: ${projectBody.slice(0, 200)})`,
    ).toBe(201);
    const projectId = ((await projectRes.json()) as { id: string }).id;

    const repoRes = await apiMutate(
      page,
      "POST",
      `${EMU_BASE_URL}/api/v1/projects/${projectId}/repos`,
      {
        name: repoName,
        git_url: "file:///tmp/does-not-exist-emu-orch.git",
        default_branch: "main",
      },
    );
    const repoBody = await repoRes.text();
    expect(
      repoRes.status(),
      `the repository is added (got ${repoRes.status()}: ${repoBody.slice(0, 200)})`,
    ).toBe(201);
    const repoId = ((await repoRes.json()) as { id: string }).id;

    const profile = await createAgentProfile(page, profileName);

    // 2. The Orchestrator Block, in its honest off state.
    await page.goto(`${EMU_BASE_URL}/manage/projects/${projectId}`);
    await expect(page.getByTestId("manage-project-detail")).toBeVisible({ timeout: 30_000 });
    const panel = page.getByTestId("orchestrator-panel");
    await expect(panel, "design: the project detail carries an Orchestrator Block").toBeVisible({
      timeout: 30_000,
    });
    await expect(
      page.getByTestId("detail-label-orchestrator"),
      "the block is labelled ORCHESTRATOR",
    ).toContainText("Orchestrator", { timeout: 10_000 });
    await expect(
      page.getByTestId("orchestrator-state"),
      "a fresh project has no orchestrator",
    ).toHaveText("Off", { timeout: 10_000 });
    await expect(page.getByTestId("orchestrator-profile-select")).toHaveValue("");
    await emu.screen("manage", "orchestrator-off");

    // 3. Name the profile through the panel and save: the state sentence is the
    //    server's joined name, so it must print the profile the write carried.
    const select = page.getByTestId("orchestrator-profile-select");
    await expect(select.locator(`option[value="${profile.id}"]`)).toHaveCount(1, {
      timeout: 30_000,
    });
    await select.selectOption({ value: profile.id });
    const save = page.getByTestId("orchestrator-profile-save");
    await expect(save, "a pending pick enables Save").toBeEnabled({ timeout: 10_000 });
    const patched = page.waitForResponse(
      (response) =>
        response.request().method() === "PATCH" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}`,
      { timeout: 30_000 },
    );
    await save.click();
    const patchRes = await patched;
    expect(patchRes.status(), "the project PATCH carrying orchestrator_profile_id lands").toBe(200);
    await expect(page.getByTestId("orchestrator-state")).toHaveText(`Runs on ${profileName}`, {
      timeout: 30_000,
    });
    const onProject = await readProject(page, projectId);
    expect(onProject.orchestrator_profile_id, "the project carries the profile id").toBe(
      profile.id,
    );
    expect(
      onProject.orchestrator_profile_name,
      "the read joins the profile's name (the sentence is never guessed)",
    ).toBe(profileName);
    await emu.screen("manage", "orchestrator-on");

    // 4. The repository row's answer level. The picker exists only now that the
    //    project names a profile; `routine` is picked through the UI and read
    //    back from the server after a reload.
    const answers = page.getByTestId(`orchestrator-answers-${repoName}`);
    await expect(
      answers,
      "ADR-0095: an orchestrator project's repository row offers its answer level",
    ).toBeVisible({ timeout: 30_000 });
    await expect(answers, "the column's default is off").toHaveValue("off");
    const repoPatched = page.waitForResponse(
      (response) =>
        response.request().method() === "PATCH" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}/repos/${repoId}`,
      { timeout: 30_000 },
    );
    await answers.selectOption({ value: "routine" });
    expect((await repoPatched).status(), "the repository PATCH lands").toBe(200);
    await page.reload();
    await expect(answers, "the answer level is the repository's value after a reload").toHaveValue(
      "routine",
      { timeout: 30_000 },
    );
    expect(
      (await readRepo(page, projectId, repoId)).orchestrator_answers,
      "the server stored routine on the repository",
    ).toBe("routine");
    await emu.screen("manage", "orchestrator-answers-routine");

    // A brand-new project has no orchestrator conversation yet, so the pin is
    // the button that opens one (`POST /api/v1/projects/{id}/orchestrator`, the
    // UI's own call, and it navigates on its own answer). A replay that already
    // has the conversation gets the link instead. Which pass this is comes from
    // the server, not from DOM luck (see orchestratorConversationExists).
    const hasConversation = await orchestratorConversationExists(page, projectId);

    // 5. The project's chats: the orchestrator is pinned above the list, and it
    //    opens as a conversation of its own. No prompt is typed. The pin's shape
    //    (open button vs. link) is decided by the conversations list, so wait for
    //    that response before asserting which shape rendered.
    const chatsLoaded = page.waitForResponse(
      (response) =>
        response.request().method() === "GET" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}/conversations`,
      { timeout: 30_000 },
    );
    await page.goto(`${EMU_BASE_URL}/p/${projectId}/chats`);
    await expect(page.getByTestId("chats")).toBeVisible({ timeout: 30_000 });
    await chatsLoaded;
    const pin = page.getByTestId("orchestrator-pin");
    await expect(pin, "ADR-0095: the chats list pins the project orchestrator").toBeVisible({
      timeout: 30_000,
    });
    await expect(pin).toContainText("Project orchestrator");
    await expect(pin).toContainText(profileName);
    await emu.screen("chats", "orchestrator-pin");

    const openButton = page.getByTestId("orchestrator-pin-open");
    const link = page.getByTestId("orchestrator-pin-link");
    if (!hasConversation) {
      await expect(
        openButton,
        "with no orchestrator conversation yet, the pin is the button that opens one",
      ).toBeVisible({ timeout: 30_000 });
      await expect(link, "and not a link").toHaveCount(0);
      const opened = page.waitForResponse(
        (response) =>
          response.request().method() === "POST" &&
          new URL(response.url()).pathname === `/api/v1/projects/${projectId}/orchestrator`,
        { timeout: 30_000 },
      );
      await openButton.click({ timeout: 15_000 });
      const openRes = await opened;
      const conversationId = ((await openRes.json()) as { id: string }).id;
      expect(
        [200, 201],
        `opening the orchestrator answered ${openRes.status()} (201 created / 200 already there)`,
      ).toContain(openRes.status());
      await expect(page, "the pin navigates to the conversation the POST answered with").toHaveURL(
        new RegExp(`/p/${projectId}/chats/${conversationId}$`),
        { timeout: 30_000 },
      );
    } else {
      // The replay branch: the conversation already exists, so no POST may be
      // needed — the link is the pin and the open button must not even render.
      await expect(link, "an existing orchestrator pins as a link").toBeVisible({
        timeout: 30_000,
      });
      await expect(openButton, "an existing orchestrator pin is not the open button").toHaveCount(
        0,
      );
      await link.click({ timeout: 15_000 });
      await expect(page).toHaveURL(new RegExp(`/p/${projectId}/chats/[0-9a-f-]{36}$`), {
        timeout: 30_000,
      });
    }
    await expect(page.getByTestId("chat-thread"), "the thread surface rendered").toBeVisible({
      timeout: 30_000,
    });
    await expect(
      page.getByTestId("chat-title"),
      "the page is the orchestrator's own conversation",
    ).toHaveText("Project orchestrator", { timeout: 30_000 });
    await emu.screen("chats", "orchestrator-thread");

    // Back on the list, the opened conversation is the pin — never an ordinary
    // chat row (ChatList filters `kind: orchestrator` out of its rows). The row
    // count is only meaningful once the conversations query has resolved, so
    // wait for that response first; the project's sole conversation is the
    // filtered orchestrator, so the loaded list prints its empty state.
    const conversationsListed = page.waitForResponse(
      (response) =>
        response.request().method() === "GET" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}/conversations`,
      { timeout: 30_000 },
    );
    await page.goto(`${EMU_BASE_URL}/p/${projectId}/chats`);
    await expect(page.getByTestId("chats")).toBeVisible({ timeout: 30_000 });
    await conversationsListed;
    await expect(
      page.getByTestId("chat-list-empty"),
      "the loaded list shows no ordinary row (the only conversation is the orchestrator's)",
    ).toBeVisible({ timeout: 30_000 });
    await expect(
      link,
      "with a conversation of its own the pin is a link, not the open button",
    ).toBeVisible({ timeout: 30_000 });
    await expect(openButton).toHaveCount(0);
    await expect(
      page.locator('[data-testid^="chat-row-"]'),
      "the orchestrator is pinned above the list, never a row of it",
    ).toHaveCount(0);
    await emu.screen("chats", "orchestrator-pin-link");

    // 6. Off again through the panel — the explicit null — and the pin is gone.
    // The answers picker vanishing is decided by the repositories query, so
    // wait for that response and for the repository's own row to be on screen:
    // the row proves the list loaded, and it renders regardless of the picker.
    const reposListed = page.waitForResponse(
      (response) =>
        response.request().method() === "GET" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}/repos`,
      { timeout: 30_000 },
    );
    await page.goto(`${EMU_BASE_URL}/manage/projects/${projectId}`);
    const offSelect = page.getByTestId("orchestrator-profile-select");
    await expect(offSelect, "the select adopted the server's profile").toHaveValue(profile.id, {
      timeout: 30_000,
    });
    await offSelect.selectOption({ value: "" });
    const offSave = page.getByTestId("orchestrator-profile-save");
    await expect(offSave).toBeEnabled({ timeout: 10_000 });
    const offPatched = page.waitForResponse(
      (response) =>
        response.request().method() === "PATCH" &&
        new URL(response.url()).pathname === `/api/v1/projects/${projectId}`,
      { timeout: 30_000 },
    );
    await offSave.click();
    expect((await offPatched).status(), "the off PATCH (an explicit null) lands").toBe(200);
    await expect(
      page.getByTestId("orchestrator-state"),
      "the project has no orchestrator again",
    ).toHaveText("Off", { timeout: 30_000 });
    await reposListed;
    await expect(
      page.getByTestId(`detail-repo-${repoName}`),
      "the repository row is on screen — its list resolved",
    ).toBeVisible({ timeout: 30_000 });
    await expect(
      page.getByTestId(`orchestrator-answers-${repoName}`),
      "with no orchestrator the repository row stops offering an answer level",
    ).toHaveCount(0);
    const offProject = await readProject(page, projectId);
    expect(offProject.orchestrator_profile_id, "the profile id is null on the server").toBeNull();
    await emu.screen("manage", "orchestrator-off-again");

    // The pin renders from the projects list joined with the conversation list,
    // so count 0 is only meaningful after both resolved: wait for the project
    // list response, then for a settled list surface — the empty state or a row,
    // either of which only renders once the conversations query has loaded.
    const projectsListed = page.waitForResponse(
      (response) =>
        response.request().method() === "GET" &&
        new URL(response.url()).pathname === "/api/v1/projects",
      { timeout: 30_000 },
    );
    await page.goto(`${EMU_BASE_URL}/p/${projectId}/chats`);
    await expect(page.getByTestId("chats")).toBeVisible({ timeout: 30_000 });
    await projectsListed;
    await expect(
      page.getByTestId("chat-list-empty").or(page.locator('[data-testid^="chat-row-"]')).first(),
      "the chat list resolved",
    ).toBeVisible({ timeout: 30_000 });
    await expect(
      page.getByTestId("orchestrator-pin"),
      "the pin is gone once the project has no orchestrator",
    ).toHaveCount(0);
    await emu.screen("chats", "orchestrator-unpinned");
  });
});
