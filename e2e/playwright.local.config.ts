// ADR-0096 Verification: the local-profile project, deliberately separate from
// `playwright.config.ts` so CI never collects it.
//
// CI runs `pnpm --dir e2e exec playwright test` (`.github/workflows/acceptance.yml`,
// `ci.yml`), which loads `playwright.config.ts`; that config carries
// `testIgnore: /local-profile\.spec\.ts/`, so the suite below is not discovered
// there. Nothing in `.github/` references this file. The suite is ALSO gated on
// `COMMUNICATION_E2E_LOCAL=1` inside the spec, so a bare invocation of this
// config skips loudly rather than pretending to have run.
//
// What running it needs, and why no CI job has it:
//   COMMS_BIN                 a release-built `communication` binary
//   COMMS_PI_API_KEY_FILE     pi's model credential, by file (compose.m4-llm.yml's
//                             channel); the value is never printed or logged
//   pi + pi-acp on PATH       the launcher pair (`communication doctor --agents`)
//   network                   the ~40 MB embedded PostgreSQL bundle, first run
//
//   COMMS_PI_BIN / COMMS_PI_ACP_BIN / COMMS_PI_BASE_URL / COMMS_PI_MODEL
//     override the pair and the endpoint; defaults are the lab's.
//
// Run:
//   COMMS_BIN=$HOME/.cache/.../communication \
//   COMMS_PI_API_KEY_FILE=$HOME/.cache/.../llm-api-key \
//   COMMUNICATION_E2E_LOCAL=1 \
//   pnpm --dir e2e exec playwright test -c playwright.local.config.ts
import { defineConfig, devices } from "@playwright/test";

export default defineConfig({
  testDir: "./tests",
  testMatch: /local-profile\.spec\.ts/,
  fullyParallel: false,
  workers: 1,
  retries: 0,
  forbidOnly: !!process.env.CI,
  timeout: 20 * 60_000,
  expect: { timeout: 15_000 },
  outputDir: "test-results-local",
  reporter: [["list"]],
  use: {
    ...devices["Desktop Chrome"],
    screenshot: "only-on-failure",
    trace: "retain-on-failure",
    video: "off",
  },
});
