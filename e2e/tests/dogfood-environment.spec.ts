// Dogfood D3 (ADR-0093 point 6) in the lab: a chat on a repository that
// declares a mise.toml gets the environment prepared before the agent starts,
// and the transcript shows it — the "Preparing environment" card while it is
// cold (when the journey is fast enough to see it) and then the muted line
// "Environment: mise (mise.toml) · … · ready in …".
//
// The fixture is a bare repo written next to the M4 fixture
// (.harness/m4-fixtures, mounted read-only at /srv/m4/fixtures in every
// worker — the same-path trick e2e/m4/make_fixture_repo.sh documents). Its
// mise.toml has only an [env] table: mise prepares it with no download, so
// the journey needs no network and no toolchain cache.
//
// Before b65f511 the chat stream never subscribed to conversation.environment.*
// and this line could not render in a browser at all; the unit tests fed the
// fold directly and never noticed. This journey is the browser-level proof.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test, expect, type Page } from "@playwright/test";
import { AGENT_TURN_TIMEOUT_MS } from "./env.js";
import { gotoApp, signIn } from "./helpers.js";

const ENABLED = process.env.COMMUNICATION_E2E_SHELL === "1";
const STAMP = (process.env.E2E_SHELL_STAMP ?? Date.now().toString(36)).toLowerCase();
const REPO_NAME = `env-mise-${STAMP}`;
const FIXTURES = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../.harness/m4-fixtures",
);
const BARE = path.join(FIXTURES, `${REPO_NAME}.git`);
const PROJECT_SLUG = "m4-exit";
const PROFILE = "m4-implementer";

/** A bare repo whose only declaration is a tool-less mise.toml. */
function makeFixture(): void {
  const git = (cwd: string, ...args: string[]) =>
    execFileSync("git", args, {
      cwd,
      env: {
        ...process.env,
        GIT_CONFIG_COUNT: "2",
        GIT_CONFIG_KEY_0: "user.name",
        GIT_CONFIG_VALUE_0: "communication-lab",
        GIT_CONFIG_KEY_1: "user.email",
        GIT_CONFIG_VALUE_1: "lab@communication.invalid",
        GIT_TERMINAL_PROMPT: "0",
      },
      stdio: "pipe",
    });
  mkdirSync(FIXTURES, { recursive: true });
  rmSync(BARE, { recursive: true, force: true });
  const seed = mkdtempSync(path.join(tmpdir(), "env-mise-seed-"));
  try {
    git(seed, "init", "-q", "-b", "main");
    writeFileSync(path.join(seed, "mise.toml"), '[env]\nDOGFOOD_E2E = "1"\n');
    writeFileSync(path.join(seed, "README.md"), "Lab fixture: a mise.toml with no tools.\n");
    git(seed, "add", "mise.toml", "README.md");
    git(seed, "commit", "-q", "-m", "env fixture: tool-less mise.toml");
    git(FIXTURES, "clone", "-q", "--bare", seed, BARE);
  } finally {
    rmSync(seed, { recursive: true, force: true });
  }
}

async function api(page: Page) {
  const me = (await (await page.request.get("/api/v1/me")).json()) as { csrf_token: string };
  return { headers: { "x-csrf-token": me.csrf_token } };
}

/** Registers the fixture in the M4 project and starts a chat on it. */
async function startChat(page: Page): Promise<string> {
  const { headers } = await api(page);
  const projects = (await (await page.request.get("/api/v1/projects")).json()) as {
    items?: { id: string; slug: string }[];
    projects?: { id: string; slug: string }[];
  };
  const project = (projects.items ?? projects.projects ?? []).find((p) => p.slug === PROJECT_SLUG);
  if (!project) throw new Error(`project ${PROJECT_SLUG} is not seeded`);
  const repo = await page.request.post(`/api/v1/projects/${project.id}/repos`, {
    headers,
    data: {
      name: REPO_NAME,
      git_url: `file:///srv/m4/fixtures/${REPO_NAME}.git`,
      default_branch: "main",
    },
  });
  if (!repo.ok()) throw new Error(`add repo: ${repo.status()} ${await repo.text()}`);
  const profiles = (await (await page.request.get("/api/v1/agent-profiles")).json()) as {
    items: { id: string; name: string }[];
  };
  const profile = profiles.items.find((p) => p.name === PROFILE);
  if (!profile) throw new Error(`profile ${PROFILE} is not seeded`);
  const chat = await page.request.post(`/api/v1/projects/${project.id}/conversations`, {
    headers,
    data: {
      agent_profile_id: profile.id,
      title: `Environment line ${STAMP}`,
      prompt: "Reply with exactly the word: pong",
      repository: REPO_NAME,
    },
  });
  if (!chat.ok()) throw new Error(`start chat: ${chat.status()} ${await chat.text()}`);
  return ((await chat.json()) as { id: string }).id;
}

test.describe("dogfood: environment line in a chat", () => {
  test.skip(!ENABLED, "COMMUNICATION_E2E_SHELL=1 runs the lab-gated shell suites");

  test("a mise.toml repository's chat shows the prepared environment", async ({ page }) => {
    test.setTimeout(AGENT_TURN_TIMEOUT_MS + 120_000);
    makeFixture();
    await signIn(page, "alice");
    const id = await startChat(page);
    await gotoApp(page, `/chats/${id}`);

    const line = page.getByTestId("environment-line");
    await expect(line).toBeVisible({ timeout: AGENT_TURN_TIMEOUT_MS });
    await expect(line).toContainText("Environment: mise (mise.toml)");
    // A cold preparation measures itself; a cached one says so. The first turn
    // of a new chat on a new repository is cold.
    await expect(line).toContainText(/ready in [0-9.]+ s/);
    // While preparing, the card stands in the same place; once prepared it is
    // gone — never both.
    await expect(page.getByTestId("environment-card")).toHaveCount(0);
    console.log(`EVIDENCE dogfood-env-line: ${await line.textContent()}`);

    // The same line at 390: one muted line, no horizontal scroll.
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(line).toBeVisible();
    const sideways = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth,
    );
    expect(sideways, "the environment line must not scroll the page sideways at 390").toBe(false);
  });
});
