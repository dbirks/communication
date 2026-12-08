// A tool-less mise.toml repository for the environment journeys (lab and
// emulator). Written as a bare repo next to the M4 fixture
// (.harness/m4-fixtures, mounted read-only at /srv/m4/fixtures in every
// worker — the same-path trick e2e/m4/make_fixture_repo.sh documents). Its
// mise.toml has only an [env] table, so mise prepares it with no download:
// no network, no toolchain cache, deterministic.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const FIXTURES = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../.harness/m4-fixtures",
);

/** Builds `<repoName>.git` and returns the URL a worker clones it from. */
export function makeMiseFixture(repoName: string): string {
  const bare = path.join(FIXTURES, `${repoName}.git`);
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
  rmSync(bare, { recursive: true, force: true });
  const seed = mkdtempSync(path.join(tmpdir(), "env-mise-seed-"));
  try {
    git(seed, "init", "-q", "-b", "main");
    writeFileSync(path.join(seed, "mise.toml"), '[env]\nDOGFOOD_E2E = "1"\n');
    writeFileSync(path.join(seed, "README.md"), "Lab fixture: a mise.toml with no tools.\n");
    git(seed, "add", "mise.toml", "README.md");
    git(seed, "commit", "-q", "-m", "env fixture: tool-less mise.toml");
    git(FIXTURES, "clone", "-q", "--bare", seed, bare);
  } finally {
    rmSync(seed, { recursive: true, force: true });
  }
  return `file:///srv/m4/fixtures/${repoName}.git`;
}
