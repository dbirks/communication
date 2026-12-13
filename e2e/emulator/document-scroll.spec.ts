// document-scroll.spec.ts — regression for the Manage scroll bug: the app
// shell owns the viewport (`h-dvh overflow-hidden`, Shell.tsx) and each screen
// scrolls inside its own pane, so the DOCUMENT must never grow past the window.
// The bug (2026-12-12): /manage/runners measured 1956px of document at 1280×800
// and 2995px at 390×844. The offender was CapabilityMatrix's
// `<caption className="sr-only">` (ui/src/components/ops/CapabilityMatrix.tsx):
// sr-only text is `position: absolute`, and the panes it sat in — the Manage
// content pane (`[data-testid=manage-content]`) and the six sibling panes — were
// `overflow-auto` but not positioned, so the caption's box resolved to the
// initial containing block and stretched the document; a wheel over the sub-nav
// then scrolled the whole page. The caption renders ONLY when the
// `GET /api/v1/launchers` read succeeds, so this spec waits for
// `[data-testid=capability-matrix-table]` on /manage/runners before measuring —
// otherwise it measures a page the offender never touched and goes green over a
// re-broken pane. The fix is `relative` on every scroll pane. This spec proves
// the document fits the window on Home and on every Manage section, at both the
// desk and the phone width, that `<main>` itself does not scroll on Manage
// routes, and that a wheel over the Manage sub-nav leaves the window at scrollY
// 0 and `<main>` at scrollTop 0.
import { readFileSync } from "node:fs";
import path from "node:path";
import { test, expect } from "./fixtures";
import { EMU_ADMIN_STATE, EMU_BASE_URL, EMU_REPO_ROOT } from "./env";
import type { Page } from "@playwright/test";

test.use({ storageState: EMU_ADMIN_STATE });

/** The two widths the emulator captures at (README: desk + phone). */
const VIEWPORTS = [
  { width: 1280, height: 800 },
  { width: 390, height: 844 },
] as const;

/**
 * The Manage sections, read from their single source of truth — `MANAGE_SECTIONS`
 * in ui/src/lib/routes.ts — so a seventh destination is covered the day it lands
 * instead of quietly escaping this regression. A source shape the parser does not
 * recognise throws at load (a loud harness failure, never a silently short list).
 */
function manageSections(): string[] {
  const source = readFileSync(path.join(EMU_REPO_ROOT, "ui", "src", "lib", "routes.ts"), "utf8");
  const block = /export const MANAGE_SECTIONS = \[([\s\S]*?)\]/.exec(source);
  if (!block) {
    throw new Error(
      "document-scroll.spec.ts: no `export const MANAGE_SECTIONS = [` in ui/src/lib/routes.ts",
    );
  }
  const sections = [...block[1].matchAll(/"([a-z-]+)"/g)].map((m) => m[1]);
  if (sections.length === 0) {
    throw new Error("document-scroll.spec.ts: MANAGE_SECTIONS parsed empty");
  }
  return sections;
}

/** Home plus every Manage section, each with the testid that proves its content
 * rendered: the section roots carry `manage-<section>` (ui/src/pages/manage/*).
 * `ready` is a second gate a route needs before it may be measured: runners
 * carries the offender (the sr-only caption of `[data-testid=capability-matrix-
 * table]`), which exists only once the launchers read has landed. */
const ROUTES: readonly { path: string; testid: string; ready?: string }[] = [
  { path: "/", testid: "home-all" },
  ...manageSections().map((section) => ({
    path: `/manage/${section}`,
    testid: `manage-${section}`,
    ...(section === "runners" ? { ready: "capability-matrix-table" } : {}),
  })),
];

interface Metrics {
  scrollHeight: number;
  innerHeight: number;
  scrollY: number;
  mainScrollTop: number;
  mainScrollHeight: number;
  mainClientHeight: number;
}

/**
 * Window and shell numbers in one read. The shell's scroll pane is `<main>`
 * (`ui/src/components/Shell.tsx`); a page with no `<main>` has lost the whole
 * scrolling contract, so the evaluation throws and every assertion below
 * reports that loudly instead of measuring nothing.
 */
async function metrics(page: Page): Promise<Metrics> {
  return page.evaluate(() => {
    const main = document.querySelector("main");
    if (!main) {
      throw new Error("the shell renders no <main> — the scrolling contract is gone");
    }
    return {
      scrollHeight: document.documentElement.scrollHeight,
      innerHeight: window.innerHeight,
      scrollY: window.scrollY,
      mainScrollTop: main.scrollTop,
      mainScrollHeight: main.scrollHeight,
      mainClientHeight: main.clientHeight,
    };
  });
}

const label = (route: string, viewport: { width: number; height: number }): string =>
  `${route} at ${viewport.width}x${viewport.height}`;

/**
 * Let the page stop growing, the way fixtures.ts settles before a capture: the
 * app keeps an SSE stream open, so network idle is best-effort and capped; fonts
 * are awaited. Without this a screen measured before its rows land could pass
 * while the same screen at 1956px would not.
 */
async function settle(page: Page): Promise<void> {
  await page.waitForLoadState("networkidle", { timeout: 5_000 }).catch(() => {});
  await page.evaluate(() => document.fonts?.ready.catch(() => undefined)).catch(() => {});
  await page.waitForTimeout(250);
}

/**
 * The document must fit the window (±1px of rounding) AFTER it stopped growing:
 * a screen that measures short before its rows land proves nothing, so the poll
 * returns true only when the height is the same as the previous read AND inside
 * the budget. The intervals are passed explicitly as [250, 500, 1000]: the
 * Playwright default starts at 100ms, and two reads a tenth of a second apart
 * can straddle nothing and still agree, which would make the stability gate
 * decorative. On a Manage route `<main>` must also fit its own box — the screen
 * owns its panes there, so a `<main>` that scrolls is the same bug one level up.
 * The thrown message carries the route, the viewport and BOTH numbers — on a
 * poll timeout Playwright prints the last thrown error, so a red run reads
 * `/manage/runners at 1280x800: … scrollHeight is 1956px but the window is 800px`.
 */
async function expectDocumentFits(
  page: Page,
  route: string,
  viewport: { width: number; height: number },
): Promise<void> {
  const ownsItsPanes = route !== "/"; // every Manage screen scrolls its own pane
  let previousHeight = -1;
  await expect
    .poll(
      async () => {
        const m = await metrics(page);
        if (m.scrollHeight > m.innerHeight + 1) {
          throw new Error(
            `${label(route, viewport)}: the document scrolls — documentElement.scrollHeight is ` +
              `${m.scrollHeight}px but the window is ${m.innerHeight}px (budget ` +
              `${m.innerHeight + 1}px; overflow ${m.scrollHeight - m.innerHeight}px)`,
          );
        }
        if (ownsItsPanes && m.mainScrollHeight > m.mainClientHeight + 1) {
          throw new Error(
            `${label(route, viewport)}: <main> itself scrolls — main.scrollHeight is ` +
              `${m.mainScrollHeight}px but main.clientHeight is ${m.mainClientHeight}px ` +
              `(budget ${m.mainClientHeight + 1}px; overflow ` +
              `${m.mainScrollHeight - m.mainClientHeight}px). On a Manage route the content ` +
              "pane owns the scroll, so the shell's <main> must never grow past its box.",
          );
        }
        const stable = m.scrollHeight === previousHeight;
        previousHeight = m.scrollHeight;
        return stable;
      },
      { timeout: 15_000, intervals: [250, 500, 1000] },
    )
    .toBe(true);
}

test.describe("the document never scrolls", () => {
  for (const viewport of VIEWPORTS) {
    test(`Home and every Manage section fit the window at ${viewport.width}x${viewport.height}`, async ({
      page,
    }) => {
      await page.setViewportSize(viewport);
      for (const route of ROUTES) {
        await page.goto(`${EMU_BASE_URL}${route.path}`);
        if (route.path !== "/") {
          await expect(page.getByTestId("manage")).toBeVisible();
        }
        await expect(page.getByTestId(route.testid)).toBeVisible();
        if (route.ready !== undefined) {
          await expect(page.getByTestId(route.ready)).toBeVisible();
        }
        await settle(page);
        await expectDocumentFits(page, route.path, viewport);
      }
    });
  }

  for (const viewport of VIEWPORTS) {
    test(`a wheel over the Manage sub-nav leaves the window put at ${viewport.width}x${viewport.height}`, async ({
      page,
    }) => {
      const route = "/manage/runners";
      await page.setViewportSize(viewport);
      await page.goto(`${EMU_BASE_URL}${route}`);
      await expect(page.getByTestId("manage")).toBeVisible();
      await expect(page.getByTestId("manage-runners")).toBeVisible();
      // The offender must actually be on the page before this leg means
      // anything: the sr-only caption lives inside the capability matrix, which
      // renders only after the launchers read succeeds.
      await expect(page.getByTestId("capability-matrix-table")).toBeVisible();
      await settle(page);
      await expectDocumentFits(page, route, viewport);

      const nav = page.getByTestId("manage-nav");
      await nav.hover();
      await page.mouse.wheel(0, 600);
      await page.waitForTimeout(300); // a smooth scroll needs a beat to land

      // A wheel over the sub-nav may scroll that nav (or the content pane) but
      // must never move the window — nor `<main>`, one level up: the fix rides
      // on that element, and a shell that scrolls under the wheel is the same
      // bug with window.scrollY still reading 0.
      await expect
        .poll(
          async () => {
            const m = await metrics(page);
            if (m.scrollY !== 0 || m.mainScrollTop !== 0) {
              throw new Error(
                `${label(route, viewport)}: a wheel over the Manage sub-nav moved the ` +
                  `page — window.scrollY is ${m.scrollY}px and <main>.scrollTop is ` +
                  `${m.mainScrollTop}px (both must stay 0; the wheel may move the ` +
                  `sub-nav or the content pane only); documentElement.scrollHeight is ` +
                  `${m.scrollHeight}px against a ${m.innerHeight}px window`,
              );
            }
            return true;
          },
          { timeout: 5_000, intervals: [250, 500, 1000] },
        )
        .toBe(true);
    });
  }
});
