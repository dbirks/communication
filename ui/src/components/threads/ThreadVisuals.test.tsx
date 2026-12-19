/**
 * The chat's SHOWS rail (ADR-0097 § 2's browser reads, § 3's live invalidation,
 * § 4's reader ergonomics): what the thread drew, in what lens, at which
 * revision, how stale — and what the rail does when any of that moves under it.
 *
 * These tests drive the component through the repo's fetch stub (`mockFetch`),
 * whose url matching strips the query string, so the revision switcher is proven
 * two ways: the stub answers its second call with a different body, and the
 * recorded `fetch` arguments are read for the `?revision=1` the switcher must
 * actually send. Bodies come from `visuals/fixtures` — the validator's own
 * `internal/visuals/testdata` documents — so the graph on screen is a graph the
 * server would accept.
 *
 * Three things are asserted as *options on the live query* rather than as
 * behaviour a default would happen to produce: no refresh interval (ADR-0097 § 4
 * rules a background refresh out), refetch on the window's own focus return, and
 * `placeholderData` keeping the drawn revision while the next one is read.
 */
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { keepPreviousData } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { ThreadVisuals } from "./ThreadVisuals";
import { ChatDetailsSheet } from "../conversation/ChatDetailsSheet";
import { graphFlowDoc } from "../visuals/fixtures";
import { PHONE_MAX_WIDTH_PX } from "../Shell";
import { conversationVisualsKey, visualReadKey } from "../../lib/visuals";
import { mockFetch, conversationId, type FetchMock, type RouteStub } from "../../test/fakes";

const visualId = "01987a7a-1111-7000-8000-abcdef012345";
const otherId = "01987a7a-2222-7000-8000-abcdef012345";
const listPath = `/api/v1/conversations/${conversationId}/visuals`;
const readPath = `/api/v1/visuals/${visualId}`;
const otherReadPath = `/api/v1/visuals/${otherId}`;

/** A minute old, so `formatAge` answers `1m` and never a date-dependent word. */
function age(seconds: number): string {
  return new Date(Date.now() - seconds * 1000).toISOString();
}

const headRow = {
  id: visualId,
  title: "Checkout auth flow",
  lens: "graph" as const,
  head_revision: 2,
  head_stale: false,
  updated_at: age(60),
};

/** The other document the rail lists: one revision, tree lens, an hour old. */
const treeRow = {
  id: otherId,
  title: "Visuals package layout",
  lens: "tree" as const,
  head_revision: 1,
  head_stale: false,
  updated_at: age(3600),
};

function readAt(
  revision: number,
  stale: boolean,
  headRevision = 2,
  body: Record<string, unknown> = graphFlowDoc as unknown as Record<string, unknown>,
): VisualReadBody {
  return {
    document: { ...headRow, head_revision: headRevision },
    revision: {
      revision,
      body,
      stale,
      created_at: age(revision === 1 ? 600 : 60),
      turn_id: "01987a73-4444-7000-8000-abcdef012345",
    },
    revisions: [
      { revision: 1, created_at: age(600), stale: true },
      { revision: headRevision, created_at: age(60), stale },
    ],
  };
}

/** The `VisualRead` shape, typed only where the fixture needs to say so. */
type VisualReadBody = {
  document: {
    id: string;
    title: string;
    lens: "graph" | "tree";
    head_revision: number;
    head_stale: boolean;
    updated_at?: string;
  };
  revision: {
    revision: number;
    body: Record<string, unknown>;
    stale: boolean;
    created_at: string;
    turn_id: string;
  };
  revisions: { revision: number; created_at: string; stale: boolean }[];
};

let lastFetch: FetchMock | null = null;
let lastClient: QueryClient | null = null;

/** Mount the rail behind the repo's fetch stub and a live QueryClient, `wrap`
 * putting it where the app puts it (the plain rail box by default). */
function mountHarness(
  routes: RouteStub[],
  clientOptions = {},
  wrap: (rail: ReactNode) => ReactNode = (rail) => rail,
): QueryClient {
  const { fetchMock } = mockFetch(routes);
  lastFetch = fetchMock;
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    ...clientOptions,
  });
  lastClient = queryClient;
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  render(wrap(<ThreadVisuals conversationId={conversationId} />), { wrapper });
  return queryClient;
}

function harness(routes: RouteStub[], clientOptions = {}): QueryClient {
  return mountHarness(routes, clientOptions);
}

/**
 * The rail inside the ONE surface that carries it below `lg` — the app's own
 * `ChatDetailsSheet`, not a stand-in for it — with the sheet's close path
 * counted. The rail's Escape must give the document back without ever firing it
 * (`ui/src/components/conversation/ChatDetailsSheet.tsx` closes on a window
 * keydown that nothing claimed first, which is the contract under test).
 */
function harnessInSheet(routes: RouteStub[]): { client: QueryClient; closes: () => number } {
  let closes = 0;
  const client = mountHarness(routes, {}, (rail) => (
    <ChatDetailsSheet
      open
      onClose={() => {
        closes += 1;
      }}
    >
      {rail}
    </ChatDetailsSheet>
  ));
  return { client, closes: () => closes };
}

/** The live query options TanStack is holding for one key. */
function liveOptions(key: readonly unknown[]): Record<string, unknown> | undefined {
  const query = lastClient?.getQueryCache().find({ queryKey: key as never });
  return query?.options as Record<string, unknown> | undefined;
}

/** GraphLens reads the frame it was given and TreeLens reveals with motion, and
 * the shell's phone question rides on the same `matchMedia`; jsdom has neither
 * a layout nor a `matchMedia`, so the tests supply both (the same shape
 * `VisualView.test.tsx` installs). The opened document is a dialog at every
 * width now, so the phone answer no longer picks a presentation — `phone=true`
 * just keeps the stub answering the same questions the shell asks there. */
function stubMedia(phone = false): void {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches:
      typeof phone === "boolean" && phone ? query.includes(`${PHONE_MAX_WIDTH_PX}px`) : false,
    media: query,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    onchange: null,
    dispatchEvent: () => false,
  }));
}

function noMotion(): void {
  stubMedia(false);
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  lastClient = null;
});

/** Every url `fetch` was called with, query string included — the recorded
 * `requests` strip it, which is exactly what a query-string assertion needs. */
function fetchCalls(): string[] {
  if (!lastFetch) throw new Error("no fetch stub installed by a harness call");
  return lastFetch.mock.calls.map((call: unknown[]) => String(call[0]));
}

function listCalls(): string[] {
  return fetchCalls().filter((url) => url === listPath);
}

/** The rail's own box — the element the Escape handler is registered on. */
function railBox(): HTMLElement {
  const node = document.getElementById("chat-details-shows");
  if (!(node instanceof HTMLElement)) throw new Error("the rail is not on screen");
  return node;
}

describe("the chat's Shows rail", () => {
  it("lists what the thread drew: title, lens, revision and age", async () => {
    harness([{ path: listPath, body: { visuals: [headRow, treeRow] } }]);

    const list = await screen.findByTestId("thread-visuals");
    // The section names itself in the words the product uses, in the heading
    // style every rail section wears.
    expect(screen.getByTestId("shows-heading").textContent).toBe("Shows");
    expect(list).toBeTruthy();
    const rows = screen.getAllByTestId("thread-visual-row");
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("Checkout auth flow");
    expect(rows[0].textContent).toContain("Graph");
    expect(rows[0].textContent).toContain("rev 2");
    expect(rows[0].textContent).toContain("1m ago");
    expect(rows[1].textContent).toContain("Tree");
    expect(rows[1].textContent).toContain("1h ago");
  });

  it("shows Stale from the list alone without opening the document", async () => {
    harness([{ path: listPath, body: { visuals: [{ ...treeRow, head_stale: true }] } }]);

    const row = await screen.findByTestId("thread-visual-row");
    expect(row.textContent).toContain("Stale");
    expect(screen.queryByTestId("thread-visual-document")).toBeNull();
    expect(fetchCalls().some((url) => url === readPath || url === otherReadPath)).toBe(false);
  });

  it("draws no section at all for a thread that has drawn nothing", async () => {
    harness([{ path: listPath, body: { visuals: [] } }]);

    // The read completes — a refusal would look different — and the rail is gone.
    // Asserting the read happened is the whole point: a component that hid for
    // any reason at all would pass an assertion on the heading alone.
    await waitFor(() => expect(screen.queryByTestId("shows-heading")).toBeNull());
    expect(listCalls()).toHaveLength(1);
    expect(screen.queryByTestId("shows-rail")).toBeNull();
  });

  it("says so when the first read is refused, and reads it again on Retry", async () => {
    harness([
      {
        path: listPath,
        flaky: { failures: 1, status: 503 },
        body: { visuals: [headRow] },
      },
    ]);

    const alert = await screen.findByTestId("shows-rail-error");
    expect(alert.textContent).toContain("not answering");
    fireEvent.click(screen.getByText("Retry"));

    await screen.findByTestId("thread-visuals");
  });

  it("keeps the rows it has when a refresh fails, and says the refresh failed", async () => {
    // `flaky` fails the FIRST calls, so the failure is scripted from the body
    // function instead: the first read is the rows, the second is a transport
    // failure, and the third is the Retry's success.
    harness([
      {
        path: listPath,
        body: (n: number) => {
          if (n === 2) throw new TypeError("Failed to fetch");
          return { visuals: [headRow] };
        },
      },
    ]);

    await screen.findByTestId("thread-visuals");
    expect(listCalls()).toHaveLength(1);

    // The window's own focus signal is what a returning reader fires.
    document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    const note = await screen.findByTestId("shows-rail-note");
    expect(note.textContent).toContain("Couldn't refresh");
    // The rows the cache still holds stay on screen — they were true once.
    expect(screen.getByTestId("thread-visuals")).toBeTruthy();
    expect(screen.getByTestId("thread-visual-row").textContent).toContain("Checkout auth flow");
    // And the Alert a read with no rows behind it would have shown is not there.
    expect(screen.queryByTestId("shows-rail-error")).toBeNull();

    fireEvent.click(within_(note, "Retry"));
    await waitFor(() => expect(listCalls()).toHaveLength(3));
    await waitFor(() => expect(screen.queryByTestId("shows-rail-note")).toBeNull());
  });

  it("opens a document as the wide dialog and draws its graph nodes under the document's own id", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));

    const doc = await screen.findByTestId(`visual-${visualId}`);
    expect(doc.getAttribute("data-lens")).toBe("graph");
    // The lens' own ids carry the document prefix, so two open documents never
    // collide under one `getByTestId`.
    expect(screen.getByTestId(`visual-${visualId}-node-login`).textContent).toContain("Login form");
    expect(screen.getByTestId(`visual-${visualId}-node-state-refresh`).textContent).toBe(
      "proposed",
    );
    // One body read for the row the reader opened — the list never carries one.
    expect(fetchCalls().filter((url) => url === readPath)).toHaveLength(1);
    // At desk width the document is a dialog too, and a graph's dialog is the
    // wide box the live visuals run asked for — the rail column showed one node
    // of five. `min(1100px, 92vw)` across; a graph fills `min(820px, 88vh)`.
    const dialog = screen.getByTestId("thread-visual-dialog");
    expect(dialog.getAttribute("aria-modal")).toBe("true");
    expect(dialog.className).toContain("md:w-[min(1100px,92vw)]");
    expect(dialog.className).toContain("md:h-[min(820px,88vh)]");
    // And the covered list is out of the tab order here as it was only on the
    // phone before: the dialog is the one presentation now.
    expect(railBox().hasAttribute("inert")).toBe(true);
  });

  it("switches revision through the query string and says Revision 1 of 2", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      // The stub cannot see the query string, so the second read of this route
      // is revision 1's body — and the recorded call below proves the switcher
      // asked for it by number.
      { path: readPath, body: (n: number) => readAt(n === 1 ? 2 : 1, true) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    expect(await screen.findByTestId(`visual-${visualId}`)).toBeTruthy();
    expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 2 of 2");

    fireEvent.change(screen.getByLabelText("Revision of this visual"), { target: { value: "1" } });

    await waitFor(() =>
      expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 1 of 2"),
    );
    expect(fetchCalls()).toContain(`${readPath}?revision=1`);
    // The revision on screen is the one named stale, so the marker is its own.
    expect(screen.getByTestId("thread-visual-stale-marker").textContent).toBe(
      "This view may be out of date — the agent changed files after publishing it.",
    );
    // And the row it came from now wears the tag the read gave it — the rail has
    // proof of this document's head, so the tag is not a guess.
    expect(screen.getByTestId("thread-visual-stale").textContent).toBe("Stale");
  });

  it("names the revision once: in the switcher row, never in the document card", async () => {
    // The live run's dialog said "Revision 1 of 1" twice — once beside the
    // select, once as the document card's own meta line. The switcher row keeps
    // the label; the card no longer repeats it (the staleness line below the
    // document is where the other half of the facts is said).
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);

    const dialog = screen.getByTestId("thread-visual-document");
    expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 2 of 2");
    expect(screen.queryByTestId(`visual-${visualId}-meta`)).toBeNull();
    expect(dialog.textContent?.split("Revision 2 of 2").length - 1).toBe(1);
  });

  it("keeps the drawn revision on screen, announced, while the next one is read", async () => {
    noMotion();
    // A fetch stub with one held request: the rail must not blank the document
    // it already drew while the reader's chosen revision is still on the wire.
    let release: ((value: Response) => void) | null = null;
    let readCalls = 0;
    mockFetch([{ path: listPath, body: { visuals: [headRow] } }]);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: unknown) => {
        const path = String(input).split("?")[0];
        if (path === listPath) return json({ visuals: [headRow] });
        if (path === readPath) {
          readCalls += 1;
          if (readCalls === 1) return json(readAt(2, false));
          if (readCalls === 2) {
            return new Promise<Response>((resolve) => {
              release = resolve;
            });
          }
          return json(readAt(1, true));
        }
        return new Response("", { status: 404 });
      }),
    );
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    lastClient = queryClient;
    render(<ThreadVisuals conversationId={conversationId} />, {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);
    // The hold that makes a switch a switch rather than a blank.
    expect(liveOptions(visualReadKey(visualId, null))?.placeholderData).toBe(keepPreviousData);

    fireEvent.change(screen.getByLabelText("Revision of this visual"), { target: { value: "1" } });

    // Mid-flight: the body already drawn is still on screen, the count still
    // names it, and a live region says which revision is coming.
    await waitFor(() => expect(screen.getByTestId("thread-visual-loading")).toBeTruthy());
    expect(screen.getByTestId("thread-visual-loading").getAttribute("aria-live")).toBe("polite");
    expect(screen.getByTestId("thread-visual-loading").getAttribute("role")).toBe("status");
    expect(screen.getByTestId("thread-visual-loading").textContent).toBe("Loading revision 1…");
    expect(screen.getByTestId(`visual-${visualId}`)).toBeTruthy();
    expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 2 of 2");

    await act(async () => {
      release?.(json(readAt(1, true)));
      await Promise.resolve();
    });
    await waitFor(() =>
      expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 1 of 2"),
    );
  });

  it("starts the next document at its head, not at the revision picked for the last one", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow, treeRow] } },
      { path: readPath, body: (n: number) => readAt(n === 1 ? 2 : 1, false) },
      {
        path: otherReadPath,
        body: {
          document: { ...treeRow, updated_at: undefined },
          revision: {
            revision: 1,
            body: {
              schema: "visual-doc/v1",
              lens: "tree",
              title: "x",
              tree: { root: "r", entries: [] },
            },
            stale: false,
            created_at: age(60),
            turn_id: "01987a73-4444-7000-8000-abcdef012345",
          },
          revisions: [{ revision: 1, created_at: age(60), stale: false }],
        },
      },
    ]);

    fireEvent.click(await screen.findAllByTestId("thread-visual-row").then((all) => all[0]));
    await screen.findByTestId(`visual-${visualId}`);
    fireEvent.change(screen.getByLabelText("Revision of this visual"), { target: { value: "1" } });
    await waitFor(() => expect(fetchCalls()).toContain(`${readPath}?revision=1`));

    // The other row, in the order the rail lists it.
    const rows = screen.getAllByTestId("thread-visual-row");
    fireEvent.click(rows[1]);

    await screen.findByTestId(`visual-${otherId}`);
    // The head, asked plainly: the revision picked for the first document never
    // rode over, and the wire's `404` for a revision the history does not hold
    // is therefore never what the rail has to show.
    expect(fetchCalls()).toContain(otherReadPath);
    expect(fetchCalls().some((url) => url.startsWith(`${otherReadPath}?revision=`))).toBe(false);
    expect(screen.queryByTestId("thread-visual-error")).toBeNull();
    expect(screen.getByTestId("thread-visual-count").textContent).toBe("Revision 1 of 1");
  });

  it("refuses a body of another schema version by name, and draws nothing", async () => {
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      {
        path: readPath,
        // A COMPLETE `visual-doc/v2` body: refusing it is the version rule, not
        // a shape this build happens to be missing fields from.
        body: {
          ...readAt(2, false),
          revision: {
            ...readAt(2, false).revision,
            body: { ...graphFlowDoc, schema: "visual-doc/v2" },
          },
        },
      },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    const line = await screen.findByTestId("thread-visual-refused");
    expect(line.textContent).toContain("visual-doc/v2");
    expect(line.textContent).toContain("newer format");
    expect(screen.queryByTestId(`visual-${visualId}`)).toBeNull();
  });

  it("closes the opened document on Escape inside the rail, without closing the sheet behind it", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    const row = await screen.findByTestId("thread-visual-row");
    row.focus();
    fireEvent.click(row);
    await screen.findByTestId(`visual-${visualId}`);

    // The key reaches the rail's own box the way a real keypress from the focused
    // row does (bubbling), and the window listener the details sheet registers
    // still gets the event — with `defaultPrevented` set, which is the only
    // reason it knows to leave the sheet standing.
    const seen: { key: string; prevented: boolean }[] = [];
    const onWindowKey = (event: KeyboardEvent) => {
      seen.push({ key: event.key, prevented: event.defaultPrevented });
    };
    window.addEventListener("keydown", onWindowKey);
    fireEvent.keyDown(row, { key: "Escape" });
    window.removeEventListener("keydown", onWindowKey);

    await waitFor(() => expect(screen.queryByTestId("thread-visual-document")).toBeNull());
    // The rail itself stays: Escape gave back the document, not the chat.
    expect(screen.getByTestId("thread-visuals")).toBeTruthy();
    expect(seen).toEqual([{ key: "Escape", prevented: true }]);
  });

  it("leaves Escape to a menu that owns it", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);

    // A `ds/Menu` panel opened from inside the rail: its own document-level
    // listener closes it on Escape, so the rail must not also close the document.
    const menu = document.createElement("div");
    menu.setAttribute("role", "menu");
    const item = document.createElement("button");
    menu.appendChild(item);
    railBox().appendChild(menu);
    try {
      fireEvent.keyDown(item, { key: "Escape" });
      expect(screen.getByTestId("thread-visual-document")).toBeTruthy();
    } finally {
      menu.remove();
    }
  });

  it("is not disturbed by an Escape pressed outside the rail", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);

    fireEvent.keyDown(window, { key: "Escape" });
    expect(screen.getByTestId("thread-visual-document")).toBeTruthy();
  });

  // rcn/acceptance 4996cf0 (#847): the phone leg of the emulator's Shows journey
  // pressed Escape on the open dialog and the DETAILS SHEET closed with it — the
  // rail was gone, not folded. The reason is the focus, not the sheet: opening the
  // dialog makes the covered list `inert`, a real browser blurs a focused element
  // out of an inert subtree, and `ds/Sheet` then has `body` for the element to
  // return focus to. A keypress from `body` bubbles body → document → window and so
  // never passes the rail's own box, and the sheet's window listener — which
  // respects a `preventDefault` it is handed, correctly — never got one. These three
  // tests are that exact state: the keyboard outside the panel, the sheet standing
  // behind the dialog, and the document the only thing Escape should give back.
  it("gives the document back, not the sheet, when Escape arrives from the inert list's blur", async () => {
    stubMedia(true);
    const sheet = harnessInSheet([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    // The sheet takes focus when it opens, and `fireEvent.click` does not move it
    // the way a mouse-down would: that is the state the browser is really in here,
    // because the row that opened the dialog is blurred by the same commit that
    // makes the list inert.
    const row = await screen.findByTestId("thread-visual-row");
    fireEvent.click(row);
    await screen.findByTestId("thread-visual-dialog");
    expect(railBox().hasAttribute("inert")).toBe(true);

    // The inert blur itself: the keyboard is on `body`, outside every box this rail
    // owns, which is where the keypress that follows has to come from.
    (document.activeElement as HTMLElement | null)?.blur();
    expect(document.activeElement).toBe(document.body);

    fireEvent.keyDown(document.body, { key: "Escape" });

    await waitFor(() => expect(screen.queryByTestId("thread-visual-document")).toBeNull());
    // The sheet was offered the key and declined: the document took it.
    expect(sheet.closes()).toBe(0);
    expect(screen.getByTestId("chat-details-sheet")).toBeTruthy();
    expect(screen.getByTestId("thread-visuals")).toBeTruthy();
    // And the keyboard is back where the reader left it, not on `body`.
    // The dialog's own return of focus aimed at nothing it could reach, so the
    // rail put the keyboard back on the row itself.
    await waitFor(() => expect(document.activeElement).toBe(row));
    expect(railBox().hasAttribute("inert")).toBe(false);
  });

  it("gives the document back when Escape arrives from the dialog's own frame", async () => {
    stubMedia(true);
    const sheet = harnessInSheet([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    await screen.findByTestId("thread-visual-row");
    const row = screen.getAllByTestId("thread-visual-row")[0] as HTMLElement;
    fireEvent.click(row);
    const dialog = await screen.findByTestId("thread-visual-dialog");

    // The dialog portals the panel into its own focusable frame, and the frame is
    // the panel's ANCESTOR: a keypress out of it reaches nothing inside the panel,
    // and nothing inside the rail either.
    dialog.focus();
    expect(document.activeElement).toBe(dialog);
    fireEvent.keyDown(dialog, { key: "Escape" });

    await waitFor(() => expect(screen.queryByTestId("thread-visual-document")).toBeNull());
    expect(sheet.closes()).toBe(0);
    expect(screen.getByTestId("chat-details-sheet")).toBeTruthy();
  });

  it("leaves a control outside the rail its own Escape, at phone width too", async () => {
    stubMedia(true);
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);

    // The composer's send button, focused: Escape belongs to it (or to the sheet
    // behind), and a rail that answered it would be swallowing a key it was never
    // offered.
    const elsewhere = document.createElement("button");
    document.body.appendChild(elsewhere);
    elsewhere.focus();
    try {
      fireEvent.keyDown(elsewhere, { key: "Escape" });
      expect(screen.getByTestId("thread-visual-document")).toBeTruthy();
    } finally {
      elsewhere.remove();
    }
  });

  it("presents the opened document as a dialog and returns focus to its row", async () => {
    stubMedia(true);
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, false) },
    ]);

    const row = await screen.findByTestId("thread-visual-row");
    row.focus();
    fireEvent.click(row);

    const dialog = await screen.findByTestId("thread-visual-dialog");
    expect(dialog.getAttribute("role")).toBe("dialog");
    expect(dialog.getAttribute("aria-modal")).toBe("true");
    expect(dialog.getAttribute("aria-label")).toBe("Checkout auth flow");
    // Focus moved INTO the dialog: the keyboard is where the content is.
    expect(dialog.contains(document.activeElement)).toBe(true);
    // The list behind the covering sheet is inert, so it is not in the tab order.
    expect(railBox().hasAttribute("inert")).toBe(true);

    fireEvent.click(screen.getByTestId("thread-visual-close"));
    await waitFor(() => expect(screen.queryByTestId("thread-visual-dialog")).toBeNull());
    expect(document.activeElement).toBe(row);
    expect(railBox().hasAttribute("inert")).toBe(false);
  });

  it("remembers the Stale answer a read gave after the document closes", async () => {
    noMotion();
    harness([
      { path: listPath, body: { visuals: [headRow] } },
      { path: readPath, body: readAt(2, true) },
    ]);

    fireEvent.click(await screen.findByTestId("thread-visual-row"));
    await screen.findByTestId(`visual-${visualId}`);
    expect(screen.getByTestId("thread-visual-stale").textContent).toBe("Stale");

    fireEvent.click(screen.getByTestId("thread-visual-close"));
    await waitFor(() => expect(screen.queryByTestId("thread-visual-document")).toBeNull());
    // The rail still has the proof it read: the row keeps the tag rather than
    // reverting to looking fresh about a fact the rail itself learned.
    expect(screen.getByTestId("thread-visual-stale").textContent).toBe("Stale");
  });

  it("keeps the rail honest with the journal, not with a timer", async () => {
    // The refresh contract as live query options: no interval (§ 4's "no
    // background refresh"), focus-refetch ON (the option, not TanStack's default,
    // so removing the line is caught), and the previous revision held during a
    // switch rather than the document blanking.
    const client = harness([{ path: listPath, body: { visuals: [headRow] } }]);

    await screen.findByTestId("thread-visuals");
    const options = liveOptions(conversationVisualsKey(conversationId));
    expect(options?.refetchInterval).toBe(false);
    expect(options?.refetchOnWindowFocus).toBe(true);
    expect(
      client.getQueryCache().find({ queryKey: conversationVisualsKey(conversationId) }),
    ).toBeTruthy();
  });

  it("keeps the list fresh while the chat is open: a focus return reads it again", async () => {
    // The client's own default is the OPPOSITE answer, so the refetch below can
    // only come from the rail's own `refetchOnWindowFocus: true` line.
    harness([{ path: listPath, body: { visuals: [headRow] } }], {
      defaultOptions: { queries: { retry: false, gcTime: 0, refetchOnWindowFocus: false } },
    });

    await screen.findByTestId("thread-visuals");
    const before = listCalls().length;
    expect(before).toBe(1);

    // The window's own focus signal under TanStack v5 is `visibilitychange`
    // (`focusManager`'s default listener), which is what a returning reader
    // fires — so that is the frame the test sends.
    document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    await waitFor(() => expect(listCalls().length).toBeGreaterThan(before));
  });
});

/** A JSON response, the way the route stub would have answered. */
function json(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "content-type": "application/json", "x-communication-replica": "replica-a" },
  });
}

/** `within` for a node the caller already holds, without importing half the lib. */
function within_(root: HTMLElement, text: string): HTMLElement {
  const button = Array.from(root.querySelectorAll("button")).find((node) =>
    (node.textContent ?? "").includes(text),
  );
  if (!button) throw new Error(`no ${text} button inside the note`);
  return button;
}
