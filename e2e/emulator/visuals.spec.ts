// visuals.spec.ts — the chat's SHOWS rail in a real browser, at both design
// widths (ADR-0097 § 2's rail, § 4's reader ergonomics).
//
// What this proves and what it cannot. The rail is the only place in the app that
// draws an agent's picture, and both of its lenses make one claim each that no
// jsdom test can make: a *proposed* edge is dashed, and a tree's implied parent
// folders appear above the files they were only named by. Those claims are layout
// claims, so they are checked here, where dagre has run and CSS exists. The
// emulator's own checks run with them — `emu.screen("chats", "thread")` asserts no
// sideways scroll at 1280×900 and 390×844, the phone reflow checks (parity,
// clipping, touch targets) and the made-up-data guard.
//
// What the lab cannot do is draw a picture on demand: a visual document exists only
// because an agent published one inside a live turn (ADR-0097 § 1's lease), so the
// rail's two reads are answered from `fixtures-visuals.ts` — the validator's own
// `internal/visuals/testdata` documents — while the page itself, its routes, its
// React tree and its stylesheet are the application's. The chat is real: created
// through the New chat pane exactly as `thread-control.spec.ts` creates one, so the
// conversation id in the URL is one the server issued.
//
// One screen in the pass carries a `REFLOW_ALLOWLIST` entry, and this journey is
// why: at EVERY width the opened document is a `ds/Sheet`, which portals to
// `document.body` — painted, and outside the `<main>` the parity inventory
// measures (from `md` up it is the wide dialog the V-ui-polish run asked for; a
// graph the 22rem drawer cropped does not read at any width). The exemption says
// so (reflow.ts, `thread-visual-document`); the journey pays for it at both widths
// — the desktop leg measures the dialog's box and its fitted nodes, and the phone
// leg walks the dialog's own contents — so "same content, different container" is
// proven here rather than assumed. `reflow-portal-parity.spec.ts` (the no-lab
// `reflow` project) judges the exemption's EDGES: what it covers, what it does
// not, and that it goes inert when its reach control is off the screen.
import { test, expect, apiMutate } from "./fixtures";
import { EMU_ADMIN_STATE, EMU_BASE_URL } from "./env";
import { GRAPH_ID, TREE_ID, visualRead, visualsList } from "./fixtures-visuals";

test.use({ storageState: EMU_ADMIN_STATE });

const GRAPH_ROW = `[data-testid="thread-visual-row"]:has-text("Checkout auth flow")`;
const TREE_ROW = `[data-testid="thread-visual-row"]:has-text("Visuals package layout")`;

/** A conversation id as the server issues one (`api/openapi.yaml`: `format: uuid`). */
const UUID = "[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}";

/**
 * The rail's list read, whatever conversation it is made for.
 *
 * Matched by the request's own path rather than by an id the journey read out of
 * the address bar, because the address bar lies at this exact moment: the pane is
 * at `/p/<project>/chats/new` when the send is clicked, `new` is a legal last
 * segment of the very same shape (`ui/src/pages/Chats.tsx:26` reserves it for the
 * pane itself), and the first read the rail makes is for the uuid the POST
 * returned. Capture the segment before the navigation lands and you intercept
 * `/conversations/new/visuals` — a URL no client will ever request — while the
 * real read goes to the real server, answers `404`, and `hasShows`
 * (`ui/src/components/chats/ChatThread.tsx:102`) is false forever. The id is still
 * asserted below, so a journey that never reached a real thread fails there
 * instead of at a missing menu entry five seconds later.
 */
const RAIL_READ = new RegExp(`/api/v1/conversations/[^/?]+/visuals(\\?[^/]*)?$`);

/** No sideways scroll, at the width the page currently is. Asserted here as well
 * as inside `emu.screen`, because a rail that pushed the page wider than the frame
 * is a defect the journey should stop on rather than only record. */
async function expectNoSidewaysScroll(page: import("@playwright/test").Page): Promise<void> {
  const box = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    clientWidth: document.documentElement.clientWidth,
  }));
  expect(
    box.scrollWidth,
    `the page is ${box.scrollWidth}px wide in a ${box.clientWidth}px frame`,
  ).toBeLessThanOrEqual(box.clientWidth);
}

test.describe("the chat's Shows rail (ADR-0097 § 2, § 4)", () => {
  test("draws both lenses, switches revision, and opens as a dialog at every width", async ({
    page,
    request,
    emu,
  }) => {
    test.setTimeout(120_000);
    const ts = Date.now().toString(36);

    // ---- a real chat, created the way a person creates one
    const projRes = await apiMutate(page, "POST", `${EMU_BASE_URL}/api/v1/projects`, {
      name: `Emu Shows ${ts}`,
    });
    expect(projRes.status()).toBe(201);
    const project = (await projRes.json()) as { id: string };

    const profilesRes = await request.get(`${EMU_BASE_URL}/api/v1/agent-profiles`);
    expect(profilesRes.ok()).toBe(true);
    const profiles = ((await profilesRes.json()) as { items?: { id: string }[] }).items ?? [];
    expect(profiles.length).toBeGreaterThan(0);

    await page.goto(`${EMU_BASE_URL}/p/${project.id}/chats/new`);
    await expect(page.getByTestId("chat-new-pane")).toBeVisible();
    await page.getByTestId("new-chat-agent-picker").click();
    await page.getByTestId(`agent-option-${profiles[0].id}`).click();
    await page.getByTestId("new-chat-prompt-input").fill(`Shows rail probe ${ts}`);
    await page.getByTestId("new-chat-prompt-send").click();
    // The uuid, not any segment: `/chats/new` satisfies a looser pattern and is
    // where the page already is, so the assertion would pass without the pane ever
    // having created a thread.
    await expect(page).toHaveURL(new RegExp(`/p/${project.id}/chats/${UUID}$`));
    const chatId = new URL(page.url()).pathname.split("/").pop() as string;
    expect(chatId, "the New chat pane navigated to a thread the server issued").toMatch(
      new RegExp(`^${UUID}$`),
    );
    await expect(page.getByTestId("chat-thread")).toBeVisible();

    // ---- the two reads the rail makes. A thread that never drew anything would
    // answer them honestly with `{"visuals":[]}` and a `404`; this journey is
    // about the rail's rendering, so it answers them with the validator's own
    // documents instead.
    const railReadIds: string[] = [];
    await page.route(RAIL_READ, (route) => {
      // `/api/v1/conversations/{id}/visuals`: the id is the segment before `visuals`.
      railReadIds.push(new URL(route.request().url()).pathname.split("/").at(-2) ?? "");
      void route.fulfill({ json: visualsList() });
    });
    await page.route(/\/api\/v1\/visuals\/[^/?]+(\?[^/]*)?$/, (route) => {
      const id = new URL(route.request().url()).pathname.split("/").pop() ?? "";
      if (id !== GRAPH_ID && id !== TREE_ID) {
        void route.fallback();
        return;
      }
      void route.fulfill({ json: visualRead(id, route.request().url()) });
    });

    // ---- the rail appears in the details sheet, with its menu entry
    await page.reload();
    await expect(page.getByTestId("chat-thread")).toBeVisible();
    // The rail's own read, answered here, for THIS conversation. Asserted before
    // the menu, because "the fixture never reached the app" and "the app draws no
    // fixture" are different failures and only this line tells them apart.
    await expect.poll(() => railReadIds.includes(chatId), { timeout: 10_000 }).toBe(true);
    await page.getByTestId("chat-menu").click();
    await expect(page.getByTestId("chat-menu-shows")).toBeVisible();
    await page.getByTestId("chat-menu-shows").click();

    const rail = page.getByTestId("thread-visuals");
    await expect(rail).toBeVisible();
    await expect(page.locator(GRAPH_ROW)).toBeVisible();
    await expect(page.locator(TREE_ROW)).toBeVisible();
    // The row names its lens and its head revision in words a reader uses.
    await expect(page.locator(GRAPH_ROW)).toContainText("Graph");
    await expect(page.locator(GRAPH_ROW)).toContainText("rev 2");
    await expectNoSidewaysScroll(page);
    await emu.screen("chats", "thread");

    // ---- the graph: dagre has laid it out, and the proposal is dashed.
    // At 1280 the opened document is the wide dialog: `min(1100px, 92vw)` ×
    // `min(820px, 88vh)` — 1100 × 792 at this viewport. The run this spec
    // follows up on opened the document inside the rail's own column, where a
    // five-node graph showed one node and a "fit" reading 84% of a cropped
    // frame; sizing is now the dialog's, and the fit is computed against it.
    await page.locator(GRAPH_ROW).click();
    const boxOf = async (testid: string) =>
      page.getByTestId(`visual-${GRAPH_ID}-node-${testid}`).boundingBox();
    const desktopDialog = page.getByTestId("thread-visual-dialog");
    await expect(desktopDialog).toBeVisible();
    await expect(desktopDialog).toHaveAttribute("aria-modal", "true");
    // The covered list steps out of the tab order while the dialog is up — at
    // this width too, which it did not before.
    await expect(page.getByTestId("shows-rail")).toHaveJSProperty("inert", true);
    const dialogBox = await desktopDialog.boundingBox();
    expect(dialogBox, "the visual dialog renders at 1280").not.toBeNull();
    expect(Math.round(dialogBox!.width)).toBe(1100);
    expect(Math.round(dialogBox!.height)).toBe(792);
    const frame = page.getByTestId(`visual-${GRAPH_ID}`);
    await expect(frame).toBeVisible();
    await expect(page.getByTestId(`visual-${GRAPH_ID}-node-login`)).toBeVisible();
    await expect(page.getByTestId(`visual-${GRAPH_ID}-node-token`)).toBeVisible();
    // "fit" means ALL nodes: every node card sits inside the drawing frame, not
    // off its edge. (The floor `MIN_READABLE_SCALE` keeps words readable when a
    // frame is genuinely too small — the dialog is what makes this frame big
    // enough for the floor never to bite.)
    const frameBox = await page.getByTestId(`visual-${GRAPH_ID}-graph`).boundingBox();
    expect(frameBox).not.toBeNull();
    for (const node of ["login", "token", "refresh"]) {
      const box = await boxOf(node);
      expect(box, `node ${node} is drawn`).not.toBeNull();
      expect(box!.x, `node ${node} sits inside the frame's left edge`).toBeGreaterThanOrEqual(
        frameBox!.x - 1,
      );
      expect(
        box!.x + box!.width,
        `node ${node} sits inside the frame's right edge`,
      ).toBeLessThanOrEqual(frameBox!.x + frameBox!.width + 1);
      expect(box!.y, `node ${node} sits inside the frame's top edge`).toBeGreaterThanOrEqual(
        frameBox!.y - 1,
      );
      expect(
        box!.y + box!.height,
        `node ${node} sits inside the frame's bottom edge`,
      ).toBeLessThanOrEqual(frameBox!.y + frameBox!.height + 1);
    }
    // Two nodes in one group sit at different coordinates: the layout ran, the
    // renderer did not stack them.
    const login = await boxOf("login");
    const token = await boxOf("token");
    expect(login, "the graph frame lays its nodes out").not.toBeNull();
    expect(token).not.toBeNull();
    expect(
      Math.abs((login as { x: number }).x - (token as { x: number }).x),
      "an LR layout puts the token service to the right of the login form",
    ).toBeGreaterThan(40);
    // § 4's claim, in pixels: a proposed edge carries a dash pattern.
    const dashed = page.locator(`[data-testid="visual-${GRAPH_ID}-edge-token-refresh"] polyline`);
    await expect(dashed).toHaveAttribute("stroke-dasharray", /\d/);
    await expect(
      page.locator(`[data-testid="visual-${GRAPH_ID}-edge-login-token"] polyline`),
      "an existing edge is the one that is not dashed",
    ).not.toHaveAttribute("stroke-dasharray", /\d/);
    await expectNoSidewaysScroll(page);
    await emu.screen("chats", "thread");

    // ---- the revision switcher reads the older body, and says what it is
    await expect(page.getByTestId("thread-visual-count")).toHaveText("Revision 2 of 2");
    await page.getByLabel("Revision of this visual").selectOption("1");
    await expect(page.getByTestId("thread-visual-count")).toHaveText("Revision 1 of 2");
    // The flag § 4 computes on the read, in the reader's words.
    await expect(page.getByTestId("thread-visual-stale-marker")).toContainText("out of date");
    // And the older revision really is the older picture: no proposal on it.
    await expect(page.getByTestId(`visual-${GRAPH_ID}-node-refresh`)).toHaveCount(0);
    await expectNoSidewaysScroll(page);
    await emu.screen("chats", "thread");

    // ---- the tree: implied folders appear above the files that named them.
    // Opened the same way as the graph — the rail closes the dialog with the
    // Back button and opens the next document in a new one.
    await page.getByTestId("thread-visual-close").click();
    await page.locator(TREE_ROW).click();
    const tree = page.getByTestId(`visual-${TREE_ID}`);
    await expect(tree).toBeVisible();
    await expect(
      page.getByTestId(`visual-${TREE_ID}-entry-internal/visuals/validate.go`),
    ).toBeVisible();
    // `internal` is nowhere in the served entries; it is implied by the paths
    // under it, and the lens must show it for the list to nest.
    await expect(
      page
        .getByTestId(`visual-${TREE_ID}-entry-internal`)
        .locator(`[data-testid="visual-${TREE_ID}-entry-implied-internal"]`),
      "an implied directory says it is implied",
    ).toBeVisible();
    await expectNoSidewaysScroll(page);
    // Back to the graph for the phone leg — and the tree document is closed
    // first, so the leg below starts its own document from the list. The graph
    // row is the one the desktop dialog was drawn for; the tree keeps only the
    // words a dialog swap costs nothing to re-read.
    await page.getByTestId("thread-visual-close").click();
    await page.locator(GRAPH_ROW).click();

    // ---- phone: the same document is the phone sheet, and Escape gives the
    // list back. An open document stays open across the resize — the dialog
    // travels with it, re-anchored as the shell's bottom sheet.
    await page.setViewportSize({ width: 390, height: 844 });
    const dialog = page.getByTestId("thread-visual-dialog");
    const sheet = page.getByTestId("chat-details-sheet");
    await expect(dialog).toBeVisible();
    const phoneBox = await dialog.boundingBox();
    expect(phoneBox).not.toBeNull();
    // Full width of the 390 frame, no sideways overflow, and shorter than the
    // frame: the sheet, not the 1100px desktop box.
    expect(phoneBox!.width).toBeGreaterThanOrEqual(388);
    expect(phoneBox!.width).toBeLessThanOrEqual(390);
    expect(phoneBox!.height).toBeLessThan(844);
    await expectNoSidewaysScroll(page);
    // At 390 the details sheet is an overlay, and it is the rail's one place;
    // it stands behind the dialog. (Unconditional, because a phone that cannot
    // reach its Shows rail has lost the feature.)
    await expect(sheet).toBeVisible();
    // The exemption this screen carries in `REFLOW_ALLOWLIST` (see reflow.ts)
    // states WHY the parity inventory cannot see the opened document at ANY
    // width: it paints inside the shell's `ds/Sheet`, which portals to
    // `document.body` and so stands outside the `<main>` the inventory reads.
    // The journey pays for that entry instead of trusting it — the same panel,
    // the same controls and the same drawn graph are inside the dialog at 390.
    // That is content parity, asked of the one container the checker is blind to.
    for (const part of [
      "thread-visual-document",
      "thread-visual-close",
      "thread-visual-count",
      `visual-${GRAPH_ID}`,
      `visual-${GRAPH_ID}-node-login`,
      `visual-${GRAPH_ID}-node-token`,
    ]) {
      await expect(dialog.getByTestId(part), `the phone dialog carries ${part}`).toBeVisible();
    }
    await expectNoSidewaysScroll(page);
    await emu.screen("chats", "thread");
    // `emu.screen` hands the page back at 1280×900 with the document still open;
    // the phone leg presses Escape as the phone keyboard would, so the frame
    // goes back to 390 first — and the dialog has to have come with it (an open
    // document stays open across a resize, in whichever sheet that width
    // draws).
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(dialog).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(dialog).toHaveCount(0);
    // Escape closed the document, not the chat: the sheet stands, the rail is
    // still on screen inside it, and it is no longer inert.
    await expect(sheet).toBeVisible();
    await expect(rail).toBeVisible();
    await expect(rail).toBeEnabled();
  });
});
