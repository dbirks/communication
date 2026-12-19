// reflow.ts — the page-side half of the 390 reflow checks (fixtures.ts
// `screen()`), per the product owner's decision: there are no 390 design
// renders, so the 390 match is the screen's 1280 content and hierarchy
// reflowed into one column, with (a) no sideways scroll, (b) content parity
// with 1280, (c) no clipped text without an ellipsis, and (d) touch targets
// whose HIT AREA is ≥ 44px tall (docs/design/handoff-app-shell/README.md:
// "Heights 26 / 30 / 36; mobile 44–48"; `findSmallTargets` measures the tap
// area — the box plus the control's own invisible absolute `::after`
// extension, proven by hit test — not the painted box), and (e) no leaf text
// or control paints over another
// (see `findOverlaps`; that one runs at both widths). Every violation is a
// RECORDED defect, never a throw.
//
// The collectors run INSIDE the page via page.evaluate, so each function is
// serialized to source and must be fully self-contained (DOM only, no
// references to this module). The Node-side diff (parity + the allowlist)
// lives here too, next to the data shapes it produces.
//
// EVERY collector measures only what the browser would PAINT for a person.
// Chrome lays a closed `<details>`'s content out and hands it a real
// `getBoundingClientRect` while painting none of it (the `Details` disclosure
// error-details-r6 added in `ui/src/components/Feedback.tsx`), so box-and-
// computed-style arithmetic alone invents defects: pass-1
// (`out/pass-1-20261101113830`) filed 19 of its 20 defects that way — the
// folded `server said: …` line measured on top of the Retry button, at both
// widths, on every `*-server-error` screen (`1b-server-error-1280.png` shows
// the text hidden behind `▸ Details` with nothing overlapping). The question
// is asked the browser's way, `el.checkVisibility({contentVisibilityAuto:
// true, opacityProperty: true, visibilityProperty: true})` — closed-details
// content fails it, and the flags cover the other ways a subtree is laid out
// but not painted (`content-visibility`, group `opacity: 0`, an inherited
// `visibility: hidden`). It does NOT replace the rules c31bd22 added for what
// is painted but unreachable — inert / `aria-hidden` subtrees and the page
// behind an open modal — both still apply.
//
// Because of the self-containment rule the predicate is repeated, verbatim, in
// each collector; `reflow-target.spec.ts` ("what the user cannot see is not
// measured") is the test that keeps the copies honest, one case per collector.

/** Per-width check outcomes on a screen record (true = pass). */
export interface EmuChecks {
  sidescroll: boolean;
  parity: boolean;
  clip: boolean;
  target: boolean;
  overlap: boolean;
}

/** Two MAIN elements that paint over one another. */
export interface OverlapHit {
  /** The first element's label (testid, else `tag.class "text"`). */
  a: string;
  /** The second element's label. */
  b: string;
  /** The largest fragment-pair intersection on each axis in CSS px (both are
   * > the 4px floor). */
  dx: number;
  dy: number;
}

/** One item of the content-parity inventory (headings, tabs, testids). */
export interface ReflowItem {
  /** Stable identity: `testid:<id>`, `heading:<text>` or `tab:<name>`. */
  key: string;
  /** Human-readable form used in the defect detail. */
  label: string;
  /**
   * testids of the item's ANCESTOR elements, outermost first — lets an
   * allowlist entry cover a whole hidden container's subtree (a phone
   * master-detail pane) instead of naming every id under it.
   */
  containers: string[];
}

/** An element whose text is cut off without an ellipsis. */
export interface ClipHit {
  label: string;
  text: string;
}

/** An interactive control whose hit area is shorter than the 44px phone
 * minimum. `height` is the REAL hit-area height: the painted box when that is
 * all there is, or the (probed, reachable) union with the control's own
 * absolutely positioned `::before` / `::after` extension. */
export interface TargetHit {
  name: string;
  height: number;
}

/** One REFLOW_ALLOWLIST entry. */
export interface ReflowAllowEntry {
  /** One-line reason this content may be absent at 390. */
  reason: string;
  /**
   * A testid that MUST be rendered (visible) at 390 for the entry to apply —
   * the hidden content's one-tap path (a back control, the phone sheet that
   * carries the same content). An entry whose reach is missing never
   * excuses anything: the hidden side would be unreachable.
   *
   * On a `*` pattern entry (see `REFLOW_ALLOWLIST`) the reach may end in `*`
   * too: the matched item's remainder substitutes for it, so the entry applies
   * only while THAT item's own counterpart renders — the pair's own `+`, not
   * just any `+`.
   */
  reach: string;
  /** When true, items that sit INSIDE the allowlisted container (at 1280)
   * are covered too — the whole hidden subtree. */
  subtree?: boolean;
}

/**
 * Parity allowlist — container/element testid → entry. Only for content that
 * is INTENTIONALLY collapsed on the phone: a genuine master-detail pane (one
 * tap away behind a visible back control) or a desktop-only affordance with
 * no phone meaning, whose CONTENT is reachable the same way. Every entry
 * names its reach control; the check applies the entry only while that
 * control renders at 390.
 *
 * A key ending in `*` is a PREFIX pattern: it covers every desktop testid with
 * that stem (dynamic ids like `edge-add-label-<from>-<to>` cannot each get an
 * exact entry). Pattern entries match the item's OWN testid — `subtree` is not
 * read for them, so keep them narrow — and a `reach` ending in `*` resolves
 * per item with the matched remainder, so a sibling's control never excuses
 * this item's absence. `reflow-target.spec.ts` (the edge `+` word block) pins
 * that resolution.
 */
export const REFLOW_ALLOWLIST: Record<string, ReflowAllowEntry> = {
  // The assistant's full page (Assistant handoff §1, docs/design/assistant-handoff/
  // HANDOFF.md): "below ~1000px the thread list hides and the thread buttons
  // return to the header" — at 390 the THREADS column (search, rows, new
  // thread) is one tap behind the header's Threads button, which opens the same
  // list as a menu.
  "assistant-page-threads": {
    reason:
      "Assistant handoff §1: below ~1000px the full page's thread list hides and the thread buttons return to the header (Threads opens the same list)",
    reach: "assistant-history",
    subtree: true,
  },
  // Same section: "below ~1240px the right column hides". Its LOOKING AT row is
  // the composer's page-context button (whose menu names the same page), and the
  // thread's changes stay listed by the change chip under the conversation.
  "assistant-page-side": {
    reason:
      "Assistant handoff §1: below ~1240px the full page's right column (Looking at / Changes / Trust) hides; the page-context button's menu shows what it is looking at",
    reach: "assistant-context-button",
    subtree: true,
  },
  "chat-list": {
    reason:
      "phone master-detail: /chats/:id shows the open chat thread; the list is one tap behind the back link",
    reach: "chat-back",
    subtree: true,
  },
  "chat-new-pane": {
    reason:
      "phone master-detail: /chats keeps the chat list at 390; New chat pane opens via New button (/chats/new)",
    reach: "chat-new",
    subtree: true,
  },
  "chat-people": {
    reason:
      "at <1024px ChatHeader hides the secondary participants label; Chat actions menu -> Details opens the participants & agent panel",
    reach: "chat-menu",
  },
  "thread-list-pane": {
    reason:
      "phone master-detail: /threads/:id shows the open thread; the list is one tap behind the '← Threads' back link",
    reach: "threads-back",
    subtree: true,
  },
  // The empty-selection column on `/threads` (ui/src/pages/Threads.tsx): it is
  // `hidden … lg:flex`, so at 390 the page keeps ONLY the list — and the phone
  // path to that column's content is opening a thread, which fills the screen.
  // Same master-detail collapse as `thread-list-pane` above, mirrored: the
  // reach is the list the phone does render (its rows are that one tap).
  "threads-detail-column": {
    reason:
      "phone master-detail: /threads keeps the list column at 390; the empty 'No thread selected' " +
      "column is desktop-only and its content is reached by opening a thread (full-screen)",
    reach: "threads-page",
    subtree: true,
  },
  "workbench-dock-pane": {
    reason: "the node detail reflows below the graph at <1024px as the workbench-dock-panel sheet",
    reach: "workbench-dock-panel",
  },
  "workbench-dock-collapse": {
    reason: "desktop-only affordance (side-dock collapse chevron); the phone sheet replaces it",
    reach: "workbench-dock-panel",
  },
  "workbench-dock-resizer": {
    reason: "desktop-only affordance (drag resizer for the side dock); the phone sheet replaces it",
    reach: "workbench-dock-panel",
  },
  // The chat's side panel (`ui/src/pages/Conversation.tsx`): at desktop
  // widths it is the 280px right column `thread-side-panel-aside`; below
  // `lg` it has no inline copy at all — the header's Details toggle
  // (`chat-details-toggle`, `lg:hidden`) opens the SAME panel as a
  // right-side sheet (`ChatDetailsSheet`), and that sheet is the panel's one
  // place at narrow widths. (The transcript's inline stack copy, the old
  // `thread-side-panel-stack`, is gone — rcn-review14: the sheet was already
  // the one place since e99e5c0, so the stack was redundant and half-hidden
  // under the composer in the 390 captures.) `subtree` covers the panel
  // CONTENT items (`conversation-side-panel` and every `side-panel-*` id)
  // while the sheet is closed — they sit under the aside at 1280 and are one
  // tap from the toggle at 390; when the sheet IS open they render inside it
  // (a dialog, in scope) and need no exemption at all.
  "thread-side-panel-aside": {
    reason:
      "below 1024px the chat side panel leaves the page: the header's Details toggle opens it as a right-side sheet (Conversation.test.tsx pins the sheet's panel content)",
    reach: "chat-details-toggle",
    subtree: true,
  },
  // The repo feed's per-row meta swap (2174d36, ui/src/components/repo/
  // RepoActivity.tsx `RowMetaMobile`): below `sm` the run's workflow-name
  // column (`repo-run-workflow-<id>`) and the chat's agent column
  // (`repo-chat-agent-<id>`) hide (`hidden … sm:block`) and the SAME words
  // reappear under the row's title as `repo-run-meta-<id>` /
  // `repo-chat-meta-<id>` (`block … sm:hidden`) so title and status read in
  // full at 390. Not lost content — a column-to-line swap, one row at a
  // time: the `*` pattern resolves each item's reach against ITS OWN row, so
  // a row that lost the desktop column AND grew no meta line still files.
  // First filed by the local re-run of Actions run 41447122534's server-error
  // journey (screens 2e/2c server-error, 390, 16 items) — the acceptance run
  // itself predates the swap.
  "repo-run-workflow-*": {
    reason:
      "the run row's workflow column moves under the title at phone width (RowMetaMobile); the same row's repo-run-meta-* carries the same words",
    reach: "repo-run-meta-*",
  },
  "repo-chat-agent-*": {
    reason:
      "the chat row's agent column moves under the title at phone width (RowMetaMobile); the same row's repo-chat-meta-* carries the same words",
    reach: "repo-chat-meta-*",
  },
  // The Studio edge "+"'s hover word (`ui/src/components/studio/edges.tsx`):
  // `opacity-0` until the "+" is hovered or keyboard-focused, so the 1280
  // capture can paint `insert step` while the 390 capture never does — touch
  // has no hover. Not lost content: the "+" button itself
  // (`edge-add-<from>-<to>`) renders at 390 and carries the same words as its
  // accessible name ("Insert a step between …"). The pattern resolves per
  // pair: the word is excused only while ITS OWN "+" renders at 390, so a
  // screen that lost both (read-only canvas, regression) still files the
  // defect (pass-1 `out/pass-1-20261101121548`, 1g inspector-edit).
  "edge-add-label-*": {
    reason:
      "the edge + word is a desktop hover/focus label; touch has no hover and the + carries the same words as its accessible name",
    reach: "edge-add-*",
  },
  // Editor interactions 1a: on phone the beside card is a bottom sheet with
  // no caret (BesideCard `sheet`; CONTRACT "Editor, beside card" phone). The
  // caret points at the selection on desktop only; the sheet itself is the
  // phone's form of the same card (emulator #773, editor wrap).
  // Editor interactions on phone: the add bar steps aside while a bottom sheet
  // (here the wrap card) is open, so its buttons are not covered; it returns
  // when the sheet closes (CONTRACT "Editor, beside card placement"; #782).
  "add-bar": {
    reason:
      "phone hides the add bar while the wrap bottom sheet is open; it returns when the sheet closes",
    reach: "wrap-panel",
  },
  "gesture-hint": {
    reason:
      "phone hides the gesture hint with the add bar while the wrap bottom sheet is open (#783); the touch hint returns when the sheet closes",
    reach: "wrap-panel",
  },
  "gesture-hint-close": {
    reason: "the hint's × steps aside with the hint while the wrap bottom sheet is open (#783)",
    reach: "wrap-panel",
  },
  "add-bar-*": {
    reason:
      "phone hides the add bar while the wrap bottom sheet is open; it returns when the sheet closes",
    reach: "wrap-panel",
  },
  "beside-card-caret": {
    reason:
      "phone draws the beside card as a bottom sheet, which has no caret; the card's content renders in the sheet",
    reach: "wrap-panel",
  },
  // The catch-up piece page (8b, ui/src/pages/CatchUpItem.tsx): the shared
  // tour's stop rows are the left pane at `md` and up and the SAME list as
  // the 'This work's tour' SELECT below it — the documented phone reflow, one
  // tap away by the select itself. The pattern excuses a row only while the
  // select renders at 390; a phone that grew neither the pane nor the select
  // still files.
  "catchup-item-stop-*": {
    reason:
      "phone reflow of the piece page's tour list: the stop rows become the 'This work's tour' select below md (CatchUpItem.tsx)",
    reach: "catchup-item-stop-select",
  },
  // The chat's SHOWS rail (ADR-0097 § 2, goal V2, `ui/src/components/threads/ThreadVisuals.tsx`):
  // the opened visual document is the shell's own `ds/Sheet` dialog at EVERY
  // width — the wide `min(1100px, 92vw)` dialog the live visuals run asked for
  // from `md` up (a graph the 22rem drawer cropped does not read there either),
  // and the phone sheet below `md`. `ds/Sheet` portals to `document.body`
  // (deliberately, so no panel's stacking context buries it), which is OUTSIDE
  // the `<main>` every parity inventory reads: the document is painted — the
  // journey asserts it, its testids, its `aria-modal`, its dialog box and its
  // absence of sideways scroll, at both widths — and the landmarks see it
  // (design.ts searches `<main>` OR an open dialog), but the inventory cannot at
  // either width, so a resize alone would file its whole subtree as lost
  // (emulator #844, fingerprint 34713b71a4e138b3, 28 items at rev 1 / 32 at rev 2,
  // every pass of the Acceptance run of 4996cf0). Keyed on the PANEL, not the
  // rail: `shows-rail` would excuse the list and its rows too, and those all
  // render at 390 and need no exemption. The reach is the covering details sheet
  // the dialog stands on — it carries the rail, closing the document gives it
  // back, and a phone with the sheet shut has truly lost the thread's context,
  // so the entry must not apply.
  "thread-visual-document": {
    reason:
      "the opened visual document is the shell's portaled ds/Sheet dialog at every width (wide from md, the phone sheet below it), painted but outside the `<main>` the parity inventory reads (#844); the covering details sheet that carries the rail renders at 390, and visuals.spec.ts asserts the dialog holds the same document at both widths",
    reach: "chat-details-sheet",
    subtree: true,
  },
};

/**
 * The 1280 items that vanished at 390: each must be present (same key) in
 * the 390 inventory or be covered by an allowlist entry whose reach testid
 * renders at 390 (the entry covers its container itself and, with
 * `subtree`, everything inside it; a `*` key covers items whose testid
 * matches the stem AND whose resolved reach testid renders — see
 * `REFLOW_ALLOWLIST`).
 */
export function missingParityItems(desktop: ReflowItem[], phone: ReflowItem[]): ReflowItem[] {
  const present = new Set(phone.map((item) => item.key));
  // An entry applies only while its reach control actually renders at 390.
  const liveContainers = new Set<string>();
  // `*` keys are prefix patterns: their reach can only be resolved per item
  // (the remainder substitutes into the reach), so they stay out of the
  // container set and are asked directly below.
  const patterns: { stem: string; entry: ReflowAllowEntry }[] = [];
  for (const [testid, entry] of Object.entries(REFLOW_ALLOWLIST)) {
    if (testid.endsWith("*")) {
      patterns.push({ stem: testid.slice(0, -1), entry });
      continue;
    }
    if (!present.has("testid:" + entry.reach)) continue;
    liveContainers.add(testid);
    if (entry.subtree) liveContainers.add(testid + ":*");
  }
  const patternCovers = (testid: string): boolean => {
    for (const { stem, entry } of patterns) {
      if (!testid.startsWith(stem)) continue;
      // Resolve the reach against THIS item: `edge-add-*` + `survey-plan`
      // must be the pair's own `+` at 390, not any `+`.
      const reach = entry.reach.endsWith("*")
        ? entry.reach.slice(0, -1) + testid.slice(stem.length)
        : entry.reach;
      if (present.has("testid:" + reach)) return true;
    }
    return false;
  };
  return desktop.filter((item) => {
    if (present.has(item.key)) return false;
    if (item.key.startsWith("testid:")) {
      const testid = item.key.slice("testid:".length);
      if (liveContainers.has(testid)) return false;
      if (patternCovers(testid)) return false;
    }
    for (const container of item.containers) {
      if (liveContainers.has(container + ":*")) return false;
    }
    return true;
  });
}

/**
 * One width's capture, as the parity diff needs it: the inventory PLUS the
 * page-state fingerprint read at the SAME moment. The two belong together —
 * `2e schedule-run-approved` (pass-2 `out/pass-2-20261101125732`, 390×844)
 * filed `390 lost 2 of the 1280 items: run-pause Pause; run-cancel Cancel`
 * by comparing a RUNNING 1280 capture with a DONE 390 capture taken seconds
 * later: the run finished between the widths, and a finished run rightly has
 * no Pause/Cancel. A parity diff may only ever compare two captures of the
 * SAME page state (`judgeParityPair` refuses when the fingerprints differ). */
export interface ParityCapture {
  items: ReflowItem[];
  stateFingerprint: string;
}

/** The parity verdict for one 1280/390 pair. `comparable: false` is NOT a
 * pass and NOT a defect — it is "these captures are different pages"; the
 * caller re-captures the 1280 side (or, failing that, skips the pair and
 * records a note). */
export interface ParityVerdict {
  comparable: boolean;
  /** Always empty when `comparable` is false — nothing may be concluded. */
  missing: ReflowItem[];
}

/**
 * The content-parity diff, guarded by the state fingerprints: the 1280 items
 * that vanished at 390 (see `missingParityItems`) — but only when both
 * captures saw the same page state. A moved state yields no defect list at
 * all, so the RUNNING→DONE flake can never reach `missingParityItems`.
 */
export function judgeParityPair(desktop: ParityCapture, phone: ParityCapture): ParityVerdict {
  if (desktop.stateFingerprint !== phone.stateFingerprint) {
    return { comparable: false, missing: [] };
  }
  return { comparable: true, missing: missingParityItems(desktop.items, phone.items) };
}

/**
 * The page-state fingerprint: a canonical string over the STATUS surfaces a
 * page moves through while a capture pair is being taken. Runs in the page;
 * see the file header for the self-containment rule.
 *
 * Why a fingerprint and not a wait: a run finishing between the 1280 and the
 * 390 capture is the page behaving correctly — parity may not file it, and
 * (per the goal: fix flakes, never retry them) the journeys must not freeze
 * live state to dodge it. The fingerprint says "same page" or "different
 * page", and the caller acts on that.
 *
 * Two shapes, chosen so the string is WIDTH-INDEPENDENT and VOLATILE-FREE:
 *
 * • `testid=text` for the header-level status chips — the words that flip a
 *   whole button set (`run-header-status` goes `● RUNNING` → `✓ DONE` and
 *   takes Pause/Cancel with it). Text is read whether or not the element is
 *   painted, and over the whole document, NOT just painted MAIN content: a
 *   master-detail pane hidden at 390 keeps its DOM text, and the fingerprint
 *   must not change merely because the width did.
 * • `testid#on/off` (presence only) for the verbs/outcome blocks whose very
 *   presence is state — `run-pause`/`run-cancel` disappearing is exactly the
 *   parity item this guards — and whose TEXT is volatile
 *   (`approval-countdown` ticks, `approval-decided-at` says `8m ago`) or
 *   empty, so only presence may be compared. Since the header redesign
 *   (finding 11, RunHeader.tsx) the workbench header shows ONE primary verb
 *   inline (`run-pause` running, `run-retry` failed, `run-review-plan`
 *   waiting) and the rest ride the ⋯ menu — items the ds `Menu` does not
 *   mount until it opens, so on the graph view the primary's presence is the
 *   state signal (`run-cancel`/`run-resume` stay off there and speak on the
 *   Diagnostics tab's `RunActions`, where they are still inline). Joined for
 *   the same reason: a run moving waiting → running → done between the two
 *   widths changes the control set, exactly like the RUNNING → DONE flake
 *   above, and must re-capture rather than file a loss.
 *
 * Deliberately NOT fingerprinted: anything that moves without changing what
 * a person can operate — relative timestamps, node-level progress lines. A
 * false "state moved" costs parity coverage (the pair is re-captured or
 * skipped with a note); the curated surface keeps that cost rare. Since the
 * redesign `run-stream-status` MOVED INTO the fingerprint: it is now silent
 * while the stream is live and only mounts to say "reconnecting", so its
 * flicker changes the parity INVENTORY itself (an item present at 1280 and
 * absent at 390) — an SSE reconnect between the captures must mark the pair
 * incomparable, not file a lost item.
 */
export function collectStateFingerprint(): string {
  const norm = (value: string | null | undefined): string =>
    (value ?? "").replace(/\s+/g, " ").trim();
  const inShell = (el: Element): boolean =>
    el.closest(
      'aside[aria-label="Primary"], [data-testid="sidebar"], [data-testid^="sidebar-"], [data-testid="ask-fab"], [data-testid="project-rail"], [data-testid="top-bar"], [data-testid="scope-sheet"], [data-testid="quick-chat"]',
    ) !== null;
  // The status chips whose WORD flips a control set (ui/src/pages/ProjectRuns.tsx
  // `RunStateChip` as `run-header-status` in RunHeader.tsx/RunInspector.tsx;
  // the thread controller pill in AgentConversationPanel/AttemptDetail; the
  // gate card's step line in ApprovalCard.tsx).
  const TEXT_STATE: RegExp[] = [
    /^run-header-status$/,
    /^turn-status$/,
    /^controller-badge$/,
    /^attempt-controller$/,
    /^approval-node$/,
  ];
  // Presence-only state surfaces (same files + RunInspector.tsx's
  // `RunActions`, ApprovalCard.tsx's decision bar and outcomes, the thread
  // panel's control verbs).
  //
  // `stop-turn` and the breadcrumb pair joined for Actions run 41447122534
  // (journey `thread`, screen threads-1g thread): the pass sends a real turn
  // seconds before `screen()`, and the 1280 capture caught the turn RUNNING
  // (`stop-turn Stop`, the composer's running-copy explainer, the chip reason)
  // while the 390 capture caught it FINISHED — a fingerprint that only knew
  // the controller badge called those two captures ONE page state and filed
  // four items “lost at 390”. `stop-turn` is a danger CONTROL that appears
  // with the turn; `conversation-breadcrumb-repo`/`-unbound` is the repo read
  // landing after the first capture and turning the honest “chats” fallback
  // into a link. All three change what a person can operate, which is exactly
  // this guard's stated bar (file header): the pair now re-captures at the
  // 390 moment instead of diffing two different page states.
  const PRESENCE_STATE: string[] = [
    "run-pause",
    "run-resume",
    "run-cancel",
    "run-retry",
    // The redesigned header's other inline primary (waiting → Review plan) and
    // the stream line that only EXISTS when it is not live — both flip the
    // inventory between widths (see the doc block above).
    "run-review-plan",
    "run-stream-status",
    "run-waiting-for-worker",
    "approval-decided",
    "approval-decide-bar",
    "approval-re-requested",
    "approval-denied-reason",
    "approval-expired-reason",
    "take-control",
    "return-control",
    "stop-turn",
    "conversation-breadcrumb-repo",
    "conversation-breadcrumb-unbound",
  ];
  const entries = new Set<string>();
  for (const el of Array.from(document.querySelectorAll("[data-testid]"))) {
    if (inShell(el)) continue;
    const testid = el.getAttribute("data-testid") ?? "";
    if (TEXT_STATE.some((re) => re.test(testid))) {
      entries.add(`${testid}=${norm(el.textContent)}`);
    }
  }
  for (const testid of PRESENCE_STATE) {
    const on = document.querySelector(`[data-testid="${testid}"]`) !== null;
    entries.add(`${testid}#${on ? "on" : "off"}`);
  }
  return Array.from(entries).sort().join("\n");
}

/**
 * The parity inventory of the page's MAIN content (the app shell — sidebar,
 * phone strip, Ask surfaces — lives outside `<main>` and is excluded).
 * Runs in the page; see the file header for the self-containment rule.
 */
export function collectReflowItems(): ReflowItem[] {
  const main = document.querySelector("main") ?? document.body;
  const norm = (value: string | null | undefined): string =>
    (value ?? "").replace(/\s+/g, " ").trim();
  // "Visible" = the browser paints it for a person: `checkVisibility` (see the
  // file header — a closed `<details>` lays its folded text out with a real box
  // and shows none of it, so inventorying it would also invent a parity loss),
  // a non-zero box, and not display:none / visibility:hidden. Position on/off
  // screen does not matter (a sidebar-scrolled card is shown).
  const rendered = (el: Element): boolean => {
    if (
      !el.checkVisibility({
        contentVisibilityAuto: true,
        opacityProperty: true,
        visibilityProperty: true,
      })
    ) {
      return false;
    }
    const cs = window.getComputedStyle(el);
    if (cs.display === "none" || cs.visibility === "hidden") return false;
    const box = el.getBoundingClientRect();
    return box.width > 0 && box.height > 0;
  };
  // Belt-and-braces shell exclusion (the landmarks from Shell.tsx/Sidebar.tsx).
  const inShell = (el: Element): boolean =>
    el.closest(
      'aside[aria-label="Primary"], [data-testid="sidebar"], [data-testid^="sidebar-"], [data-testid="ask-fab"], [data-testid="project-rail"], [data-testid="top-bar"], [data-testid="scope-sheet"], [data-testid="quick-chat"]',
    ) !== null;
  const items: ReflowItem[] = [];
  const seen = new Set<string>();
  const add = (key: string, label: string, containers: string[]): void => {
    if (seen.has(key)) return;
    seen.add(key);
    items.push({ key, label, containers });
  };
  // A tab's IDENTITY excludes live counts. A running job can add a count badge
  // to a tab BETWEEN the two captures (dbirks/communication#22: the run
  // workbench's Artifacts tab gains `<span …>1</span>` when the publish_plan
  // step succeeds), so its textContent goes "Artifacts" → "Artifacts1" and the
  // key `tab:Artifacts` looks LOST at 390 — a false positive. Drop descendant
  // elements that carry only a number, then normalise what remains; a tab whose
  // whole label is numeric keeps its text so it never disappears entirely.
  const tabIdentity = (el: Element): string => {
    const clone = el.cloneNode(true) as HTMLElement;
    for (const child of Array.from(clone.querySelectorAll("*"))) {
      if (/^\d+$/.test(norm(child.textContent))) child.remove();
    }
    return norm(clone.textContent);
  };
  const nodes = main.querySelectorAll("h1, h2, h3, [role='heading'], [role='tab'], [data-testid]");
  for (const el of Array.from(nodes)) {
    if (inShell(el) || !rendered(el)) continue;
    // Ancestor testids, outermost first (the parity allowlist's subtree key).
    const containers: string[] = [];
    for (let node = el.parentElement; node !== null; node = node.parentElement) {
      const up = node.getAttribute("data-testid");
      if (up) containers.push(up);
    }
    containers.reverse();
    const role = el.getAttribute("role");
    if (/^H[1-3]$/.test(el.tagName) || role === "heading") {
      const text = norm(el.textContent);
      if (text) add(`heading:${text}`, `heading "${text.slice(0, 60)}"`, containers);
    }
    if (role === "tab") {
      const name = norm(el.getAttribute("aria-label")) || tabIdentity(el) || norm(el.textContent);
      if (name) add(`tab:${name}`, `tab "${name.slice(0, 60)}"`, containers);
    }
    const testid = el.getAttribute("data-testid");
    if (testid) {
      const text = norm(el.textContent);
      add("testid:" + testid, text ? `${testid} "${text.slice(0, 40)}"` : testid, containers);
    }
  }
  return items;
}

/**
 * Clipped text in MAIN: overflow-x hidden/clip, content wider than the box,
 * and NO ellipsis (an ellipsis is the design's intended truncation). Only
 * elements carrying direct text count, so pure layout wrappers that clip a
 * properly-ellipsis'd child are not reported. Runs in the page.
 */
export function findClippedText(): ClipHit[] {
  const main = document.querySelector("main") ?? document.body;
  const norm = (value: string | null | undefined): string =>
    (value ?? "").replace(/\s+/g, " ").trim();
  // Painted for a person, and cut short: `checkVisibility` first (see the file
  // header), because text nobody can read — the server line behind a closed
  // `Details` — is not text the reflow "clipped".
  const rendered = (el: Element): boolean => {
    if (
      !el.checkVisibility({
        contentVisibilityAuto: true,
        opacityProperty: true,
        visibilityProperty: true,
      })
    ) {
      return false;
    }
    const cs = window.getComputedStyle(el);
    if (cs.display === "none" || cs.visibility === "hidden") return false;
    const box = el.getBoundingClientRect();
    return box.width > 0 && box.height > 0;
  };
  const inShell = (el: Element): boolean =>
    el.closest(
      'aside[aria-label="Primary"], [data-testid="sidebar"], [data-testid^="sidebar-"], [data-testid="ask-fab"], [data-testid="project-rail"], [data-testid="top-bar"], [data-testid="scope-sheet"], [data-testid="quick-chat"]',
    ) !== null;
  // Visually-hidden text (the `.sr-only` convention: a 1×1 overflow-hidden,
  // clip-path'd box) is screen-reader copy, not visible text the reflow can
  // clip — it never renders, so it cannot be "cut off without an ellipsis".
  const visuallyHidden = (el: Element, cs: CSSStyleDeclaration): boolean =>
    el.closest(".sr-only") !== null || cs.clipPath !== "none";
  // A `-webkit-line-clamp` box (the app-shell phone spec's 2-line clamped
  // summary) draws its OWN ellipsis at the cut — that truncation is the
  // design, so it is intended, not a clip defect. (Its computed
  // text-overflow stays `clip`; the clamp itself renders the ….)
  const lineClamped = (cs: CSSStyleDeclaration): boolean => {
    const clamp = cs.getPropertyValue("-webkit-line-clamp");
    return clamp !== "" && clamp !== "none" && clamp !== "0";
  };
  const hits: ClipHit[] = [];
  for (const el of Array.from(main.querySelectorAll("*"))) {
    if (inShell(el) || !rendered(el)) continue;
    const cs = window.getComputedStyle(el);
    if (visuallyHidden(el, cs)) continue;
    if (cs.overflowX !== "hidden" && cs.overflowX !== "clip") continue;
    if (el.scrollWidth <= el.clientWidth + 1) continue;
    if (cs.textOverflow === "ellipsis") continue;
    if (lineClamped(cs)) continue;
    let own = "";
    for (const node of Array.from(el.childNodes)) {
      if (node.nodeType === 3) own += node.textContent ?? "";
    }
    own = norm(own);
    if (!own) continue;
    const cls = el.classList.length > 0 ? `.${String(el.classList[0])}` : "";
    const label = el.getAttribute("data-testid") ?? `${el.tagName.toLowerCase()}${cls}`;
    hits.push({ label, text: own.slice(0, 40) });
  }
  return hits;
}

/**
 * Overlapping content in MAIN (design pass 6: the canvas caption printed over
 * the last step card and under the zoom/fit group at 390 while the
 * screenshots were the only thing that caught it). Runs in the page.
 *
 * The rule, and the reason for every clause:
 *
 * • candidates are the things a person actually reads or presses — a leaf
 *   element carrying its OWN text, or a control (button/link/input/…). Layout
 *   wrappers are never candidates: they legitimately stack on each other, and
 *   a wrapper collision is reported by the text/controls inside it;
 * • a pair is a defect when some FRAGMENT of one and some fragment of the other
 *   intersect by MORE THAN 4px on BOTH axes — under that it is antialiasing, a
 *   hairline border or an intentional 1–2px optical overlap, not two things
 *   printed over each other;
 * • unless one candidate's whole box contains the other's, or that fragment
 *   pair contains one another (±1px): a label inside its field, a heading
 *   inside its card and a badge inside its tile are the design;
 * • both must be PAINTED: `checkVisibility` says whether the browser draws the
 *   element for a person at all (a closed `<details>` is the case that matters:
 *   Chrome lays its folded text out with a real box, paints nothing of it, and
 *   pass-1 reported that box as a 57×12px collision with the Retry button under
 *   it on every `*-server-error` screen); a zero box,
 *   display:none/visibility:hidden/opacity:0, `.sr-only`/clip-path'd text, and
 *   anything an `overflow: hidden|clip|auto|scroll` ancestor clips away are not
 *   visible, so they cannot collide. The clip walk is what keeps a React Flow
 *   node parked outside its pane — which has a real, large box — from pairing
 *   with another off-pane node;
 * • a text candidate is measured by the boxes that get INKED, and compared
 *   FRAGMENT BY FRAGMENT. When it has one box that box is its layout rect
 *   unioned with the Range rects of its direct text nodes: `getBoundingClientRect`
 *   alone is the box LAYOUT gave the element and misses a `whitespace-nowrap`
 *   line that paints past it (how the canvas caption ran under the − + fit
 *   group at 1280 with clean boxes). A `display: inline` run must NEVER be
 *   collapsed to that union: an inline run has no one box, it breaks at every
 *   line it wraps across, so the union paints a rectangle across BOTH lines and
 *   the two neighbouring wrapped runs of one paragraph then "collide" — the
 *   `span × span` / `code × span` hits the run-gate and 2e screens reported at
 *   1280 and 390 through acceptance pass 32 (351×17px) while every screenshot
 *   showed the plan's inline runs wrapped in clean lines. An inline candidate
 *   is therefore its `getClientRects()` line fragments plus its text Range
 *   rects, and a hit needs one fragment of each side to meet the two-axis rule.
 *   Every fragment is cropped by its own and every ancestor's overflow, as
 *   before, which is also what keeps an honest ellipsis label — the design's
 *   own truncation, owned by the clip check — from claiming to collide with its
 *   neighbour;
 * • SVG is ignored outright (React Flow's edges, its labels and every
 *   decorative icon are SVG; the arrow layer legitimately crosses nodes);
 * • an element inside a control is not a second candidate (the `−` glyph
 *   inside the zoom button is not a collision with the button);
 * • while a modal dialog is open the page behind it is inert background, so
 *   only the dialog's own subtree is measured — otherwise every dialog screen
 *   would report the backdrop crossing the rows underneath it;
 * • the app shell is excluded, exactly as the other checks do.
 *
 * Nothing is allowlisted: a reported pair is a real overlap and gets fixed.
 */
export function findOverlaps(): OverlapHit[] {
  const main = document.querySelector("main") ?? document.body;
  /** Both axes must intersect by more than this many CSS px. */
  const MIN_OVERLAP_PX = 4;
  /** Slack when asking whether one box holds the other. */
  const CONTAIN_SLACK_PX = 1;
  const CONTROL =
    'a[href], button, input, select, textarea, summary, [role="button"], [role="link"], [role="checkbox"], [role="radio"], [role="switch"], [role="tab"], [role="menuitem"], [role="option"], [role="slider"], [contenteditable="true"]';
  const norm = (value: string | null | undefined): string =>
    (value ?? "").replace(/\s+/g, " ").trim();
  const inShell = (el: Element): boolean =>
    el.closest(
      'aside[aria-label="Primary"], [data-testid="sidebar"], [data-testid^="sidebar-"], [data-testid="ask-fab"], [data-testid="project-rail"], [data-testid="top-bar"], [data-testid="scope-sheet"], [data-testid="quick-chat"]',
    ) !== null;
  const isSvg = (el: Element): boolean =>
    el.tagName.toLowerCase() === "svg" || el.closest("svg") !== null;
  // Layered overlays (an open menu, picker, listbox, tooltip or dialog): the
  // ARIA contract says these FLOAT above the page, so a menu crossing the
  // cards under it is the design, not a collision — its own contents are still
  // measured against each other. Two candidates are comparable only when they
  // sit in the same overlay (or both outside every overlay).
  const OVERLAY =
    '[role="dialog"], [role="alertdialog"], [role="menu"], [role="menuitem"], [role="listbox"], [role="tooltip"], [role="grid"], dialog[open], [data-testid^="editor-panel-"], [data-testid="versions-panel"], [data-testid="wrap-panel"], [data-testid="editor-inspector-panel"], [data-testid="studio-validate-drawer"]';
  const overlayRoot = (el: Element): Element | null => {
    let root: Element | null = null;
    for (let node: Element | null = el.parentElement; node !== null; node = node.parentElement) {
      if (node === main) break;
      if (node.matches(OVERLAY)) root = node;
    }
    return root;
  };
  // The open modal (if any): everything outside it is background right now.
  const modal = document.querySelector('[role="dialog"], [role="alertdialog"], dialog[open]');
  const painted = (el: Element): DOMRect | null => {
    // Not painted for the user ⇒ it cannot collide with anything: closed
    // `<details>` content, `content-visibility`, a group `opacity: 0` and an
    // inherited `visibility: hidden` are all the browser's own answer (see the
    // file header), and `opacityProperty` subsumes the element's own `opacity:0`
    // check below.
    if (
      !el.checkVisibility({
        contentVisibilityAuto: true,
        opacityProperty: true,
        visibilityProperty: true,
      })
    ) {
      return null;
    }
    const cs = window.getComputedStyle(el);
    if (cs.display === "none" || cs.visibility === "hidden") return null;
    if (parseFloat(cs.opacity || "1") === 0) return null;
    if (el.closest('[aria-hidden="true"]') !== null) return null;
    // The `.sr-only` convention and any clip-path box: screen-reader copy.
    if (el.closest(".sr-only") !== null || cs.clipPath !== "none") return null;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return null;
    return rect;
  };
  type Box = { l: number; t: number; r: number; b: number };
  type Candidate = {
    el: Element;
    label: string;
    layer: Element | null;
    /** The union of `fragments` — the candidate's whole box (containment rule). */
    full: Box;
    /** The painted fragments, one per line an inline run breaks across. */
    fragments: Box[];
  };
  const union = (a: Box, b: Box): Box => ({
    l: Math.min(a.l, b.l),
    t: Math.min(a.t, b.t),
    r: Math.max(a.r, b.r),
    b: Math.max(a.b, b.b),
  });
  // Every line box an element's OWN text is INKED on — one per line for a
  // wrapped inline run, and for nowrap / absolutely-positioned text the rect
  // where the ink actually goes (that is how the canvas caption's single line
  // ran under the − + fit group at 1280 while its own box stopped short of it).
  // A Range reports the glyphs' real line boxes; `getBoundingClientRect` only
  // ever reports the box LAYOUT gave the element.
  const boxOf = (r: DOMRect): Box => ({ l: r.left, t: r.top, r: r.right, b: r.bottom });
  const textInkRects = (el: Element): Box[] => {
    const range = document.createRange();
    const rects: Box[] = [];
    for (const node of Array.from(el.childNodes)) {
      if (node.nodeType !== 3 || !(node.textContent ?? "").trim()) continue;
      range.selectNode(node);
      for (const r of Array.from(range.getClientRects())) {
        if (r.width <= 0 || r.height <= 0) continue;
        rects.push(boxOf(r));
      }
    }
    return rects;
  };
  // Which elements LAYOUT breaks across lines. `inline` (and `inline-table`) is
  // inline-level AND breakable, so it generates one box per line fragment;
  // `inline-block` / `inline-flex` are inline-level but ATOMIC — they get one
  // box and keep the single-box rule (their whole rect is what paints).
  const breaksAcrossLines = (el: Element): boolean => {
    const display = window.getComputedStyle(el).display;
    return display === "inline" || display === "inline-table";
  };
  // The part of `box` the browser actually paints: the element's own overflow
  // and every clipping/clipping-or-scrolling ancestor crops it, React Flow's
  // pane included. Cropping the element itself is what keeps an honest
  // `text-overflow: ellipsis` label (the design's own truncation, reported by
  // the clip check) from claiming to collide with its neighbour.
  const clipped = (el: Element, box: Box): Box => {
    let { l, t, r, b } = box;
    for (let node: Element | null = el; node !== null; node = node.parentElement) {
      const cs = window.getComputedStyle(node);
      // Only `visible` lets content paint past the box; `hidden`, `clip` and
      // the scrollable axes all crop what they cover.
      const crops = (axis: string): boolean => axis !== "visible";
      if (crops(cs.overflowX) || crops(cs.overflowY)) {
        const edge = node.getBoundingClientRect();
        if (crops(cs.overflowX)) {
          l = Math.max(l, edge.left);
          r = Math.min(r, edge.right);
        }
        if (crops(cs.overflowY)) {
          t = Math.max(t, edge.top);
          b = Math.min(b, edge.bottom);
        }
        if (l >= r || t >= b) return { l: 0, t: 0, r: 0, b: 0 };
      }
      if (node === main) break;
    }
    return { l, t, r, b };
  };
  const ownText = (el: Element): string => {
    let text = "";
    for (const node of Array.from(el.childNodes))
      if (node.nodeType === 3) text += node.textContent ?? "";
    return norm(text);
  };
  const label = (el: Element, text: string): string => {
    const testid = el.getAttribute("data-testid");
    if (testid) return testid;
    const cls = el.classList.length > 0 ? `.${String(el.classList[0])}` : "";
    return `${el.tagName.toLowerCase()}${cls}${text ? ` "${text.slice(0, 28)}"` : ""}`;
  };
  const boxes: Candidate[] = [];
  for (const el of Array.from(main.querySelectorAll("*"))) {
    if (isSvg(el) || inShell(el)) continue;
    if (modal !== null && el.closest('[role="dialog"], [role="alertdialog"], dialog') === null) {
      continue;
    }
    const rect = painted(el);
    if (rect === null) continue;
    const control = el.matches(CONTROL);
    // A LEAF that carries its own text: an element with element children is a
    // wrapper (the meta line of the run header holds its own revision link, so
    // its box legitimately spills around it), and the text inside it is the
    // candidate instead. A control is always a candidate, wrapper or not.
    const text = ownText(el);
    if (!control && (text === "" || el.children.length > 0)) continue;
    // A control's descendants are the control: the `fit` text inside its
    // button is not a second element colliding with the button.
    const owner = el.closest(CONTROL);
    if (owner !== null && owner !== el) continue;
    const layout = boxOf(rect);
    const inkRects = text === "" ? [] : textInkRects(el);
    const raw = breaksAcrossLines(el)
      ? [...Array.from(el.getClientRects()).map(boxOf), ...inkRects]
      : [inkRects.length === 0 ? layout : inkRects.reduce(union, layout)];
    const fragments = raw
      .map((box) => clipped(el, box))
      .filter((box) => box.r - box.l > 0 && box.b - box.t > 0);
    if (fragments.length === 0) continue;
    boxes.push({
      el,
      label: label(el, text),
      layer: overlayRoot(el),
      full: fragments.reduce(union),
      fragments,
    });
  }
  const hits: OverlapHit[] = [];
  const contains = (a: Box, b: Box): boolean =>
    a.l <= b.l + CONTAIN_SLACK_PX &&
    a.t <= b.t + CONTAIN_SLACK_PX &&
    a.r >= b.r - CONTAIN_SLACK_PX &&
    a.b >= b.b - CONTAIN_SLACK_PX;
  for (let i = 0; i < boxes.length; i += 1) {
    for (let j = i + 1; j < boxes.length; j += 1) {
      const a = boxes[i]!;
      const b = boxes[j]!;
      if (a.el.contains(b.el) || b.el.contains(a.el)) continue;
      // A floating overlay only collides with itself.
      if (a.layer !== b.layer) continue;
      // One candidate's whole box holding the other's is the design (a heading
      // inside its card), fragments included: a wrapped run's line fragment that
      // sits wholly inside its neighbour's fragment is the same case at line
      // scale — a badge's own line parked inside a longer line's box.
      if (contains(a.full, b.full) || contains(b.full, a.full)) continue;
      let dx = 0;
      let dy = 0;
      for (const fa of a.fragments) {
        for (const fb of b.fragments) {
          const x = Math.min(fa.r, fb.r) - Math.max(fa.l, fb.l);
          const y = Math.min(fa.b, fb.b) - Math.max(fa.t, fb.t);
          if (x <= MIN_OVERLAP_PX || y <= MIN_OVERLAP_PX) continue;
          if (contains(fa, fb) || contains(fb, fa)) continue;
          if (x * y > dx * dy) {
            dx = x;
            dy = y;
          }
        }
      }
      if (dx <= 0 || dy <= 0) continue;
      hits.push({ a: a.label, b: b.label, dx: Math.round(dx), dy: Math.round(dy) });
    }
  }
  return hits;
}

/**
 * Touch targets in MAIN under 44px: rendered, ENABLED button / [role=button]
 * / [role=tab] / select / input / textarea. Bare <a> links without a role
 * are inline text links, not touch targets. Hidden/checkbox/radio inputs
 * are measured through their <label> box. Runs in the page.
 *
 * What is MEASURED is only what a finger could press. While a modal is open —
 * `[role=dialog][aria-modal=true]` / `[role=alertdialog][aria-modal=true]` (the
 * app's dialogs: `NewWorkflowDialog`, `RunDrawer`, `StepDialog`, …) or a native
 * `<dialog open>` — the backdrop takes every touch and the page behind is
 * marked inert / `aria-hidden`, so a control OUTSIDE that subtree is not a
 * target at all and is skipped (the 1c `new-workflow` screen at 390 reported
 * `Edit:26px, ⋯:26px` for `/workflows` rows parked behind the open dialog:
 * real 26px boxes, and untappable in the sense that the dialog is what answers
 * the touch). An inert or `aria-hidden="true"` subtree is skipped the same way
 * whether or not a modal is open. Controls INSIDE the open dialog are still
 * measured — the dialog is the thing a phone user is operating.
 *
 * What is MEASURED is the hit area, not the painted box (acceptance-36 false
 * positive: the phone workflow rows keep the desktop's 26px `Edit` / `⋯` DRAWN
 * and extend the tappable area to 44px with an invisible absolutely positioned
 * `::after` — `PHONE_HIT` in `ui/src/components/workflows/WorkflowRow.tsx`. A
 * bare `getBoundingClientRect()` called that a 26px target on every screen).
 * So for a short element the effective box is the union of its own rect and the
 * boxes of its own `::before` / `::after`, but only for a pseudo the ELEMENT
 * hosts as its containing block (`position` other than `static`) with
 * `position:absolute` and `content` other than `none`/`normal` — an `absolute`
 * pseudo on a `static` element belongs to some ANCESTOR's padding box, not to
 * this target, and does not lengthen it.
 *
 * The CSS is never taken on faith: the extra band must actually answer to a
 * touch. `document.elementFromPoint` is probed — at the effective box's
 * horizontal centre — `top+2` and `bottom-2`; the element counts as ≥44 only if
 * both probes resolve to the element itself or a descendant of it. A sibling or
 * overlay parked over the extension means the extension is unreachable, so the
 * target keeps its measured (small) height.
 *
 * A probe point outside the viewport is not a verdict either — it is a fact
 * about where the page HAPPENED to be scrolled (row-hit-390: with the journey
 * measuring from the top, the first /workflows row parks its `Edit` / `⋯` at
 * y≈831..857 of a 390×844 viewport, so a genuinely 44px target failed only the
 * bottom probe and was reported at 26 — on a page one flick short of the whole
 * band). So a failed probe on an on-screen element is retried at the
 * element's BEST scroll: the element is centred in everything that scrolls it
 * (the window and each scrollable ancestor), the probes run again, and every
 * scroll position is restored exactly. `block:"center"` is a no-op where
 * nothing scrolls, so an extension parked off the top of a non-scrollable
 * page stays unreachable, and an occlusion that moves with the control (or
 * floats over it at any scroll) still fails the re-probe — the checker
 * follows the scroll a finger can make, never the CSS it hopes for.
 */
export function findSmallTargets(): TargetHit[] {
  const main = document.querySelector("main") ?? document.body;
  const MIN = 44;
  /** How far inside the effective box the probes sit (px). */
  const PROBE_INSET = 2;
  const norm = (value: string | null | undefined): string =>
    (value ?? "").replace(/\s+/g, " ").trim();
  const inShell = (el: Element): boolean =>
    el.closest(
      'aside[aria-label="Primary"], [data-testid="sidebar"], [data-testid^="sidebar-"], [data-testid="ask-fab"], [data-testid="project-rail"], [data-testid="top-bar"], [data-testid="scope-sheet"], [data-testid="quick-chat"]',
    ) !== null;
  /**
   * The modal open RIGHT NOW, if one is: an `aria-modal` dialog/alertdialog or
   * a native `<dialog open>` that actually renders and is not itself hidden.
   * While one is open it owns the screen — its backdrop takes the touch and the
   * page behind is inert/`aria-hidden` — so nothing outside it is a target.
   */
  const openModal: Element | null = (() => {
    for (const el of Array.from(
      document.querySelectorAll(
        '[role="dialog"][aria-modal="true"], [role="alertdialog"][aria-modal="true"], dialog[open]',
      ),
    )) {
      if (
        !el.checkVisibility({
          contentVisibilityAuto: true,
          opacityProperty: true,
          visibilityProperty: true,
        })
      ) {
        continue;
      }
      if (el.closest('[aria-hidden="true"]') !== null) continue;
      return el;
    }
    return null;
  })();
  /** Could a finger press this control at all, as the page stands? */
  const reachableNow = (el: Element): boolean => {
    // Nothing painted, nothing to press — the browser's own answer (see the
    // file header): the server line behind a closed `<details>` keeps a real
    // 26px box for the `Retry`-shaped control next to it, and a finger cannot
    // reach either while the disclosure is shut.
    if (
      !el.checkVisibility({
        contentVisibilityAuto: true,
        opacityProperty: true,
        visibilityProperty: true,
      })
    ) {
      return false;
    }
    // An inert or aria-hidden subtree answers to nothing — the app marks the
    // content behind a dialog one of these two ways (and a closed disclosure
    // can park controls there while they stay painted).
    if (el.closest('[inert], [aria-hidden="true"]') !== null) return false;
    // Outside an open modal the backdrop takes the touch.
    return openModal === null || openModal.contains(el);
  };
  interface Box {
    left: number;
    top: number;
    right: number;
    bottom: number;
  }
  const toBox = (rect: DOMRect): Box => ({
    left: rect.left,
    top: rect.top,
    right: rect.right,
    bottom: rect.bottom,
  });
  const widthOf = (box: Box): number => box.right - box.left;
  const heightOf = (box: Box): number => box.bottom - box.top;
  const union = (a: Box, b: Box): Box => ({
    left: Math.min(a.left, b.left),
    top: Math.min(a.top, b.top),
    right: Math.max(a.right, b.right),
    bottom: Math.max(a.bottom, b.bottom),
  });
  /** A used px value, or null for `auto` / a percentage / anything unresolvable. */
  const px = (value: string | null | undefined): number | null => {
    const text = norm(value);
    if (!/^-?\d+(\.\d+)?px$/.test(text)) return null;
    const num = Number.parseFloat(text);
    return Number.isFinite(num) ? num : null;
  };
  const side = (value: string | null | undefined): number => px(value) ?? 0;
  /**
   * The element's own generated pseudo boxes in viewport coordinates, for the
   * hit-area extension pattern. Empty when the element hosts no such box.
   */
  const pseudoBoxes = (el: Element, rect: Box): Box[] => {
    const host = window.getComputedStyle(el);
    // `static`: the element is not the containing block, so an `absolute`
    // pseudo is positioned against an ancestor and is not this target's area.
    if (host.position === "static") return [];
    const boxes: Box[] = [];
    // The abspos containing block is the element's PADDING box.
    const padLeft = rect.left + side(host.borderLeftWidth);
    const padTop = rect.top + side(host.borderTopWidth);
    const padW = widthOf(rect) - side(host.borderLeftWidth) - side(host.borderRightWidth);
    const padH = heightOf(rect) - side(host.borderTopWidth) - side(host.borderBottomWidth);
    for (const pseudo of ["::before", "::after"]) {
      const cs = window.getComputedStyle(el, pseudo);
      const content = norm(cs.content);
      if (content === "" || content === "none" || content === "normal") continue;
      if (cs.position !== "absolute") continue;
      // A `display:none` / `visibility:hidden` pseudo generates no hit box;
      // `opacity:0` DOES still answer to a touch, so it is not excluded here.
      if (cs.display === "none" || cs.visibility === "hidden") continue;
      const w = px(cs.width);
      const h = px(cs.height);
      const left = px(cs.left);
      const right = px(cs.right);
      const top = px(cs.top);
      const bottom = px(cs.bottom);
      let l: number;
      let r: number;
      if (left !== null) {
        l = padLeft + left;
        r = w !== null ? l + w : padLeft + padW - (right ?? 0);
      } else if (right !== null) {
        r = padLeft + padW - right;
        l = w !== null ? r - w : padLeft;
      } else {
        l = padLeft;
        r = padLeft + (w ?? padW);
      }
      let t: number;
      let b: number;
      if (top !== null) {
        t = padTop + top;
        b = h !== null ? t + h : padTop + padH - (bottom ?? 0);
      } else if (bottom !== null) {
        b = padTop + padH - bottom;
        t = h !== null ? b - h : padTop;
      } else {
        t = padTop;
        b = padTop + (h ?? padH);
      }
      if (r - l <= 0 || b - t <= 0) continue;
      boxes.push({ left: l, top: t, right: r, bottom: b });
    }
    return boxes;
  };
  /**
   * Does a touch at (x,y) land on `box` (or something inside it)? A point
   * outside the viewport is unprovable: it passes only when `box` is off screen
   * too, because then nothing about the row can be checked anyway.
   */
  const probe = (el: Element, rect: Box, x: number, y: number): boolean => {
    const onScreen = x >= 0 && y >= 0 && x <= window.innerWidth && y <= window.innerHeight;
    if (!onScreen) {
      const elementVisible =
        rect.top < window.innerHeight &&
        rect.bottom > 0 &&
        rect.left < window.innerWidth &&
        rect.right > 0;
      return !elementVisible;
    }
    const hit = document.elementFromPoint(x, y);
    return hit !== null && (hit === el || el.contains(hit));
  };
  /** Does any part of `rect` answer to a touch on the screen right now? */
  const rectOnScreen = (rect: Box): boolean =>
    rect.top < window.innerHeight &&
    rect.bottom > 0 &&
    rect.left < window.innerWidth &&
    rect.right > 0;
  /** Do BOTH end probes of `effective`, at the current scroll, land on `el`
   * (or inside it)? */
  const reach = (el: Element, rect: Box, effective: Box): boolean => {
    const cx = (effective.left + effective.right) / 2;
    return (
      probe(el, rect, cx, effective.top + PROBE_INSET) &&
      probe(el, rect, cx, effective.bottom - PROBE_INSET)
    );
  };
  /**
   * Centre `el` vertically in everything that scrolls it — the window and
   * every scrollable ancestor — and hand back a restore that puts every
   * scroll position (both axes) back exactly as found. Used to re-probe an
   * extension at the scroll a finger can actually reach; on a page with
   * nothing to scroll, `scrollIntoView` cannot move the document and the
   * best scroll IS the current one.
   */
  const centreForProbe = (el: Element): (() => void) => {
    interface Spot {
      node: HTMLElement;
      top: number;
      left: number;
    }
    const spots: Spot[] = [];
    for (let a = el.parentElement; a !== null; a = a.parentElement) {
      const acs = window.getComputedStyle(a);
      if (/auto|scroll|overlay/.test(`${acs.overflowY} ${acs.overflowX}`)) {
        spots.push({ node: a as HTMLElement, top: a.scrollTop, left: a.scrollLeft });
      }
    }
    const root = document.scrollingElement as HTMLElement | null;
    if (root !== null && !spots.some((s) => s.node === root)) {
      spots.push({ node: root, top: root.scrollTop, left: root.scrollLeft });
    }
    el.scrollIntoView({ block: "center", inline: "nearest", behavior: "instant" });
    return () => {
      for (const s of spots) {
        s.node.scrollTop = s.top;
        s.node.scrollLeft = s.left;
      }
    };
  };
  const hits: TargetHit[] = [];
  const nodes = main.querySelectorAll(
    'button, [role="button"], [role="tab"], select, input, textarea',
  );
  for (const el of Array.from(nodes)) {
    if (inShell(el) || !reachableNow(el)) continue;
    const cs = window.getComputedStyle(el);
    if (cs.display === "none" || cs.visibility === "hidden") continue;
    const html = el as HTMLElement & { disabled?: boolean; type?: string };
    if (html.disabled === true || el.getAttribute("aria-disabled") === "true") continue;
    let box: Element = el;
    if (el.tagName === "INPUT") {
      const type = (html.type ?? "text").toLowerCase();
      if (type === "hidden" || type === "checkbox" || type === "radio") {
        box = el.closest("label") ?? el;
      }
    }
    let rect = toBox(box.getBoundingClientRect());
    if (widthOf(rect) <= 0 || heightOf(rect) <= 0) continue;
    let measured = heightOf(rect);
    if (measured < MIN) {
      // The hit area the CSS CLAIMS: own rect ∪ own hosting pseudos.
      let effective = pseudoBoxes(box, rect).reduce(union, rect);
      if (heightOf(effective) > measured) {
        // …and the hit area a finger actually GETS, probed through the top
        // and bottom of that extension at the box's horizontal centre. A
        // failure at the CURRENT scroll is retried once at the element's
        // best scroll (centred, then restored): the band a scrollable page
        // can bring on screen belongs to the target; the band a
        // non-scrollable page parks off screen does not.
        let reachable = reach(box, rect, effective);
        if (!reachable && rectOnScreen(rect)) {
          const restore = centreForProbe(box);
          try {
            rect = toBox(box.getBoundingClientRect());
            effective = pseudoBoxes(box, rect).reduce(union, rect);
            reachable = heightOf(effective) > measured && reach(box, rect, effective);
          } finally {
            restore();
          }
        }
        if (reachable) measured = heightOf(effective);
      }
    }
    if (measured >= MIN) continue;
    const name =
      norm(el.getAttribute("aria-label")) ||
      norm(el.getAttribute("title")) ||
      norm(el.getAttribute("placeholder")) ||
      norm(el.textContent) ||
      norm(el.getAttribute("data-testid")) ||
      el.tagName.toLowerCase();
    hits.push({ name: name.slice(0, 40), height: Math.round(measured) });
  }
  return hits;
}
