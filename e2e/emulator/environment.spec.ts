// Dogfood D1 + D3 for the emulator pass: New chat's repository picker starts
// a chat on a repository that declares a mise.toml, and the thread shows the
// prepared environment line (ADR-0093 point 6) at 1280 and 390. The fixture is
// the lab journey's own (tests/envFixture.ts): a tool-less mise.toml, so the
// preparation is real but needs no network.
import { test, expect, apiMutate } from "./fixtures";
import { EMU_ADMIN_STATE, EMU_BASE_URL } from "./env";
import { makeMiseFixture } from "../tests/envFixture";

test.use({ storageState: EMU_ADMIN_STATE });

test("new chat on a mise.toml repository shows the environment line", async ({
  page,
  request,
  emu,
}) => {
  test.setTimeout(360_000);
  const ts = Date.now().toString(36);
  const repoName = `emu-env-${ts}`;
  const gitUrl = makeMiseFixture(repoName);

  const projRes = await apiMutate(page, "POST", `${EMU_BASE_URL}/api/v1/projects`, {
    name: `Emu Env ${ts}`,
  });
  expect(projRes.status()).toBe(201);
  const project = (await projRes.json()) as { id: string };
  const repoRes = await apiMutate(
    page,
    "POST",
    `${EMU_BASE_URL}/api/v1/projects/${project.id}/repos`,
    { name: repoName, git_url: gitUrl, default_branch: "main" },
  );
  expect(repoRes.ok()).toBe(true);

  const profilesRes = await request.get(`${EMU_BASE_URL}/api/v1/agent-profiles`);
  const profiles = ((await profilesRes.json()) as { items?: { id: string }[] }).items ?? [];
  expect(profiles.length).toBeGreaterThan(0);

  // New chat: the repository picker lists the project's repository.
  await page.goto(`${EMU_BASE_URL}/p/${project.id}/chats/new`);
  await expect(page.getByTestId("chat-new-pane")).toBeVisible();
  await page.getByTestId("new-chat-repo-chip").click();
  const menu = page.getByTestId("new-chat-repo-menu");
  await expect(menu).toBeVisible();
  await emu.screen("chats", "new-repo-picker");
  await menu.getByRole("menuitem", { name: repoName }).click();
  await expect(page.getByTestId("new-chat-repo-chip")).toContainText(repoName);

  await page.getByTestId("new-chat-agent-picker").click();
  await page.getByTestId(`agent-option-${profiles[0].id}`).click();
  await page.getByTestId("new-chat-prompt-input").fill("Reply with exactly the word: pong");
  await page.getByTestId("new-chat-prompt-send").click();
  await expect(page).toHaveURL(new RegExp(`/p/${project.id}/chats/[^/]+$`));

  // The environment is prepared before the agent starts; the line lands in
  // the transcript where the card stood.
  const line = page.getByTestId("environment-line");
  await expect(line).toBeVisible({ timeout: 300_000 });
  await expect(line).toContainText("Environment: mise (mise.toml)");
  await expect(page.getByTestId("environment-card")).toHaveCount(0);
  await emu.screen("chats", "environment-line");
});
