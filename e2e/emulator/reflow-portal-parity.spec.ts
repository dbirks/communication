// reflow-portal-parity.spec.ts — what the parity inventory does when a phone
// presents content in a portaled dialog (emulator #844, the chat's SHOWS rail).
//
// `collectReflowItems` measures MAIN content, and `ds/Sheet` portals to
// `document.body`. Those two facts meet on one screen: the chat's rail draws an
// opened visual document static inside the section from `md` up, and as the
// shell's dialog below it, so the SAME page state has an inventory at 1280 that
// does not exist at 390 — the document is painted at 390 (the journey asserts
// it, its `aria-modal`, its testids and its sideways scroll; the design
// landmarks see it too, since design.ts searches `<main>` OR an open dialog),
// and parity files all 28–32 of its items as lost. This fixture proves the
// mechanism rather than arguing about it, then judges the one
// `REFLOW_ALLOWLIST` entry that answers it: that it covers the opened
// document's subtree, that it covers nothing else, and that it goes inert
// entirely when its reach control is off the screen.
//
// Runs in the `reflow` project: `page.setContent` markup, no lab and no sign-in.
//   pnpm --dir e2e exec playwright test -c emulator/playwright.config.ts --project=reflow
import { expect, test } from "./fixtures.js";
import {
  REFLOW_ALLOWLIST,
  collectReflowItems,
  missingParityItems,
  type ReflowItem,
} from "./reflow.js";

const SHELL = `<!doctype html><meta charset=utf8><style>
  .fixed{position:fixed;inset:0;background:#fff}
  .sheet{position:absolute;top:0;right:0;width:352px;height:600px;background:#fff;overflow-y:auto}
  .box{display:block;width:300px;height:24px;background:#eee}
</style>`;

/** The rail exactly as `ThreadVisuals` draws it, with the opened document where
 * each width puts it. */
const RAIL = `
  <div id="chat-details-shows" data-testid="shows-rail">
    <h3 data-testid="shows-heading" class="box">Shows</h3>
    <ul data-testid="thread-visuals">
      <li><button data-testid="thread-visual-row" data-visual-id="a" class="box">
        Checkout auth flow
      </button></li>
    </ul>
    %DOC%
  </div>`;

const DOCUMENT = `
  <div data-testid="thread-visual-document" class="box">
    <button data-testid="thread-visual-close" class="box">Back</button>
    <span data-testid="thread-visual-count" class="box">Revision 2 of 2</span>
    <div data-testid="visual-a" class="box">graph</div>
  </div>`;

const sheetMarkup = (inner: string): string =>
  `<div data-testid="chat-details-overlay"><section role="dialog" aria-modal="true"
     data-testid="chat-details-sheet" class="sheet">${inner}</section></div>`;

/** 1280: the document is static in the section, inside `<main>`. */
const desktop = (): string =>
  `${SHELL}<body><main><div data-testid="chat-thread">${sheetMarkup(
    RAIL.replace("%DOC%", DOCUMENT),
  )}</div></main></body>`;

/** 390: the same open document, in the shell's dialog, portaled out of `<main>`. */
const phone = (): string =>
  `${SHELL}<body><main><div data-testid="chat-thread">${sheetMarkup(
    RAIL.replace("%DOC%", ""),
  )}</div></main>
   <div class="fixed" data-testid="thread-visual-backdrop">
     <div role="dialog" aria-modal="true" tabindex="-1" data-testid="thread-visual-dialog" class="box">
       ${DOCUMENT}
     </div>
   </div></body>`;

/** The rail with its sheet shut: the document has no container on the page at all. */
const sheetClosed = (): string =>
  `${SHELL}<body><main><div data-testid="chat-thread"><div data-testid="chat-details-overlay">
   ${RAIL.replace("%DOC%", "")}</div></div></main></body>`;

const inventory = (page: import("@playwright/test").Page): Promise<ReflowItem[]> =>
  page.evaluate(new Function(`return (${collectReflowItems.toString()})`)() as never);

const keys = (items: ReflowItem[]): string[] => items.map((item) => item.key).sort();

/** One parity pair: the desktop capture, then the same page state as one width
 * draws it, and what the checker made of the two. */
async function pair(
  page: import("@playwright/test").Page,
  phoneMarkup: string,
): Promise<{ desk: ReflowItem[]; lost: string[] }> {
  await page.setContent(desktop());
  const desk = await inventory(page);
  await page.setContent(phoneMarkup);
  return { desk, lost: keys(missingParityItems(desk, await inventory(page))) };
}

test.describe("a portaled phone dialog and the parity inventory (#844)", () => {
  test("(i1) the inventory sees the document inline at desktop and not at all when it is portaled", async ({
    page,
  }) => {
    await page.setContent(desktop());
    const desk = keys(await inventory(page));
    await page.setContent(phone());
    const phoneKeys = keys(await inventory(page));

    expect(desk).toContain("testid:thread-visual-document");
    expect(phoneKeys).not.toContain("testid:thread-visual-document");
    // Only the portaled subtree goes unseen. The rail, its rows and the covering
    // sheet are all still in the phone inventory — which is why the exemption is
    // keyed on the document and not on the section.
    for (const key of [
      "testid:shows-rail",
      "testid:thread-visuals",
      "testid:thread-visual-row",
      "testid:chat-details-sheet",
    ]) {
      expect(phoneKeys, key).toContain(key);
    }
  });

  test("(i2) the entry covers the opened document's subtree, and nothing outside it", async ({
    page,
  }) => {
    const { lost } = await pair(page, phone());
    // The pair that filed 28–32 items in CI now files none.
    expect(lost).toEqual([]);

    // Take the entry away and what comes back is exactly the document's own
    // subtree: the exemption is not silently covering a wider area.
    const entry = REFLOW_ALLOWLIST["thread-visual-document"];
    delete (REFLOW_ALLOWLIST as Record<string, unknown>)["thread-visual-document"];
    const without = (await pair(page, phone())).lost;
    REFLOW_ALLOWLIST["thread-visual-document"] = entry;
    expect(without).toEqual([
      "testid:thread-visual-close",
      "testid:thread-visual-count",
      "testid:thread-visual-document",
      "testid:visual-a",
    ]);
  });

  test("(i3) with the reach control off the screen the entry excuses nothing", async ({ page }) => {
    // A phone that has closed the covering sheet has truly lost the thread's
    // context, so the pair must file — the reach rule is what keeps an exemption
    // from becoming a blind spot.
    const { lost } = await pair(page, sheetClosed());
    expect(lost).toContain("testid:thread-visual-document");
    expect(lost).toContain("testid:chat-details-sheet");
  });
});
