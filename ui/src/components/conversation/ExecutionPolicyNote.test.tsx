// ADR-0096 § 2.1 on the chat: a turn that ran as the operator's OS user says so,
// in one line, in the app's one copy string — and the line never claims a sandbox.
// These cover both halves of the render path: the fold's words for the notice kind
// (`api/transcript.ts`), and the transcript's cut that prints the note instead of a
// muted system line (`conversation/ExecutionPolicyNote.tsx`). The third half is the
// one a lie would live in: the per-turn predicate, which is what keeps an OS-user
// turn in a thread's history off the panels of the turns that did not run that way
// (ADR-0068 lets a controller switch a chat's profile between turns).

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { projectTranscript } from "../../api/transcript";

import {
  executionPolicyNoticeForTurn,
  FOLDER_NOTICE_MARKER,
  inPlaceFolderFromNotice,
  hasExecutionPolicyNotice,
  isExecutionPolicyNotice,
  renderItemsWithExecutionPolicy,
} from "./ExecutionPolicyNote";
import { conversationEvent, turnId } from "../../test/fakes";

/**
 * ADR-0096 § 3.4's sentence, read from the one file that carries it rather than copied
 * into this test. `internal/worker/localfolder_test.go` compares the worker's constant
 * against the same bytes, which is what makes the pair a contract instead of two
 * fixtures written on the same day: a worker that rewords the line fails there, and a UI
 * that stops matching it fails here.
 *
 * `node:fs`/`node:path` are reached by a runtime-resolved dynamic import and given local
 * types, because this project's tsconfig sets `types: ["vite/client"]` and `@types/node`
 * is out of the program (the convention `flowModel.test.ts` documents). The dev server
 * will not read a fixture from outside `ui/`, which is why this reads the file directly.
 */
declare const process: { cwd(): string };

interface NodeFs {
  readFileSync: (path: string, encoding: string) => string;
}

interface NodePath {
  resolve: (...parts: string[]) => string;
}

const [folderNoticeFs, folderNoticePath] = await Promise.all([
  import("node:fs" as string) as unknown as Promise<NodeFs>,
  import("node:path" as string) as unknown as Promise<NodePath>,
]);
// vitest runs with the `ui` directory as cwd; the fixture lives at the repo root.
const folderNoticeFormat: string = folderNoticeFs.readFileSync(
  folderNoticePath.resolve(process.cwd(), "../testdata/adr-0096-folder-notice.txt"),
  "utf8",
);

/** The fixture's sentence for one directory, with the worker's `%s` filled. */
function folderNoticeFor(dir: string): string {
  return folderNoticeFormat.trim().replace("%s", dir);
}

it("reads the path out of the worker's own sentence, not out of a copy of it", () => {
  // The assertion that makes the file above load-bearing here: the fixture is a sentence
  // with one hole in it, and the hole is the part this component reads.
  expect(folderNoticeFormat).toContain(FOLDER_NOTICE_MARKER);
  expect(folderNoticeFor("/home/u/app")).toBe(
    "Runs as your OS user — no sandbox. Edits go straight into /home/u/app.",
  );
});

import type { EventEnvelope } from "../../api/types";

afterEach(cleanup);

// The worker's journalled line (turnloop.go's osUserExecutionPolicyNotice). It
// carries no ADR reference: the transcript is read by a person, and the note's
// tooltip shows the worker's sentence, not a pointer into the decision log.
const policyText =
  "Runs as your OS user — no sandbox. This agent can use everything your account can.";

function frames(...pairs: Array<[string, Record<string, unknown>, number?]>): EventEnvelope[] {
  return pairs.map(([type, payload, seq], index) =>
    conversationEvent(type, payload, { global_seq: seq ?? index + 1 }),
  ) as unknown as EventEnvelope[];
}

const systemLines = (items: ReturnType<typeof projectTranscript>["items"]) =>
  items.flatMap((item) =>
    item.kind === "system" ? [{ text: item.text, kind: item.noticeKind, raw: item.raw }] : [],
  );

describe("the execution_policy notice", () => {
  it("folds to the worker's own sentence, with the kind on the item for the surface to cut", () => {
    const transcript = projectTranscript(
      frames([
        "conversation.notice",
        { kind: "execution_policy", text: policyText, turn_id: "01TURNSA" },
      ]),
    );
    expect(systemLines(transcript.items)).toEqual([
      {
        // The full line is kept in the fold: the transcript's cut prints the short
        // label and puts THIS sentence on the note's tooltip, and a reader without
        // the cut still gets the honest whole sentence.
        text: policyText,
        kind: "execution_policy",
        raw: "kind execution_policy",
      },
    ]);
    // And the fold keeps the turn the line describes, because the line is a claim
    // about ONE turn: without it the per-turn predicate could not answer at all.
    const item = transcript.items[0];
    expect(item?.kind === "system" ? item.turnId : "").toBe("01TURNSA");
  });

  it("claims the policy for the turn its notice names, and for no other", () => {
    // The shape of a real thread: turn 1 ran `os_user`, the controller switched the
    // chat (ADR-0068), turn 2 ran on a sandboxed profile. The transcript holds one
    // policy line, and only turn 1's panel may read it.
    const transcript = projectTranscript(
      frames(
        ["conversation.turn.started", { turn_id: "01TURN1A" }, 1],
        [
          "conversation.notice",
          { kind: "execution_policy", text: policyText, turn_id: "01TURN1A" },
          2,
        ],
        ["conversation.message.agent", { text: "first", turn_id: "01TURN1A", final: true }, 3],
        ["conversation.agent.switched", { to_profile_name: "Claude" }, 4],
        ["conversation.turn.started", { turn_id: "01TURN2B" }, 5],
        ["conversation.message.agent", { text: "second", turn_id: "01TURN2B", final: true }, 6],
      ),
    );
    expect(executionPolicyNoticeForTurn(transcript.items, "01TURN1A")).toBe(true);
    expect(executionPolicyNoticeForTurn(transcript.items, "01TURN2B")).toBe(false);
    expect(executionPolicyNoticeForTurn(transcript.items, "")).toBe(false);
  });

  it("refuses to claim a policy a notice without a turn could only be guessed at", () => {
    // A `conversation.notice` always carries `turn_id` (`NoticePayload`), and the
    // predicate treats its absence as "unattributable": claiming the policy for the
    // turn on screen from a line that names no turn is the thread-wide claim under a
    // different name, and the thread-wide claim is the one ADR-0096 § 2.5 forbids.
    const transcript = projectTranscript(
      frames([
        "conversation.notice",
        { kind: "execution_policy", text: policyText, turn_id: null },
        1,
      ]),
    );
    expect(transcript.items[0]?.kind).toBe("system");
    // The fixture's default `turn_id` is the one this conversation's turn carries;
    // null is the unattributable line, and it claims nothing.
    expect(executionPolicyNoticeForTurn(transcript.items, turnId)).toBe(false);
    const item = transcript.items[0];
    expect(item?.kind === "system" ? item.turnId : "not a system line").toBeUndefined();
  });

  it("follows the newest policy line, so a policy switched back is the switch's truth", () => {
    // Turn 1 unsandboxed, turn 2 on a sandboxed profile (no line), turn 3 switched
    // BACK to `os_user`. "the newest line belongs to the shown turn" is the whole
    // rule, and it holds in both directions: turn 2 reads false, turn 3 true.
    const transcript = projectTranscript(
      frames(
        [
          "conversation.notice",
          { kind: "execution_policy", text: policyText, turn_id: "01TURN1A" },
          1,
        ],
        ["conversation.notice", { kind: "workspace", text: "prepared", turn_id: "01TURN2B" }, 2],
        [
          "conversation.notice",
          { kind: "execution_policy", text: policyText, turn_id: "01TURN3C" },
          3,
        ],
      ),
    );
    expect(executionPolicyNoticeForTurn(transcript.items, "01TURN2B")).toBe(false);
    expect(executionPolicyNoticeForTurn(transcript.items, "01TURN3C")).toBe(true);
  });

  it("keeps a kind this build has no words for as the worker's own line", () => {
    const transcript = projectTranscript(
      frames(["conversation.notice", { kind: "made_up_kind", text: "The worker's words." }]),
    );
    const line = transcript.items[0];
    expect(line?.kind === "system" ? line.text : "").toBe("The worker's words.");
  });

  it("cuts exactly the execution-policy items out of a run", () => {
    const transcript = projectTranscript(
      frames(
        ["conversation.notice", { kind: "execution_policy", text: policyText }],
        ["conversation.notice", { kind: "workspace", text: "workspace: clone failed for server" }],
      ),
    );
    expect(transcript.items.filter(isExecutionPolicyNotice)).toHaveLength(1);
    expect(hasExecutionPolicyNotice(transcript.items)).toBe(true);
    expect(
      hasExecutionPolicyNotice(transcript.items.filter((item) => !isExecutionPolicyNotice(item))),
    ).toBe(false);
  });

  // ADR-0096 § 3.4: the same line, worded by a turn that ran IN a directory the
  // operator owns, says where the edits land. The path is the worker's to name and
  // the UI's to print — never to invent, and never to soften.
  it("prints the bound folder the worker's own line named", () => {
    // The sentence is not written here. Both sides of this contract read the one
    // fixture the worker's own test pins against its format string, so the line below
    // is the fixture with its placeholder filled — and if the worker's sentence ever
    // moves, this test stops matching it rather than agreeing with a stale copy.
    const folderText = folderNoticeFor("/home/u/app");
    const transcript = projectTranscript(
      frames(["conversation.notice", { kind: "execution_policy", text: folderText, seq: 3 }]),
    );
    render(<div>{renderItemsWithExecutionPolicy(transcript.items, "k", () => null)}</div>);
    const note = screen.getByTestId("execution-policy-note");
    expect(note.getAttribute("title")).toBe(folderText); // the wire's words stay reachable
    const detail = screen.getByTestId("execution-policy-detail").textContent ?? "";
    expect(detail).toContain("/home/u/app"); // the path the record named, verbatim
    expect(detail).toContain("no checkpoint and no rollback"); // ADR-0096 § 3.4's sentence
    expect(note.textContent).toContain("Runs as your OS user");
    expect(note.textContent).toContain("no sandbox");
    // The banned wording stays banned in this shape too — and so does anything that
    // would promise a checkpoint, a copy or a sandbox the record does not report.
    for (const banned of [
      "permissive-dev",
      "required",
      "verified",
      "isolation=",
      "your repository",
    ]) {
      expect(detail).not.toContain(banned);
    }
  });

  it("reads a folder path out of the sentence and nowhere else", () => {
    // The worker's own sentence, produced by the format internal/worker/localfolder.go
    // writes: parsing it is the only way this component can name a directory.
    expect(inPlaceFolderFromNotice(folderNoticeFor("/a/b"))).toBe("/a/b");
    // The generic line — every turn in a worker-built workspace, and every turn
    // before ADR-0096 § 3 — answers null, and the paragraph stays the generic one.
    expect(inPlaceFolderFromNotice(policyText)).toBeNull();
    // A relative or empty path is not a directory the record named, and printing one
    // would put a hole in the middle of a security notice.
    expect(inPlaceFolderFromNotice("Edits go straight into ./app.")).toBeNull();
    expect(inPlaceFolderFromNotice("Edits go straight into .")).toBeNull();
    expect(inPlaceFolderFromNotice("Edits go straight into")).toBeNull();
    expect(inPlaceFolderFromNotice("")).toBeNull();
  });

  it("renders one note per policy line, and hands the caller nothing but the rest", () => {
    const transcript = projectTranscript(
      frames(
        ["conversation.notice", { kind: "execution_policy", text: policyText, seq: 3 }],
        ["conversation.notice", { kind: "execution_policy", text: policyText, seq: 9 }],
        ["conversation.message.agent", { text: "done", final: true, seq: 10 }],
      ),
    );
    const seen: number[] = [];
    render(
      <div>
        {renderItemsWithExecutionPolicy(transcript.items, "k", (items) => {
          seen.push(items.length);
          return null;
        })}
      </div>,
    );
    // Only the agent's message was left for the caller; both notes were cut out.
    expect(seen).toEqual([1]);
    expect(screen.getAllByTestId("execution-policy-note")).toHaveLength(2);
    for (const note of screen.getAllByTestId("execution-policy-note")) {
      expect(note.textContent).toContain("Runs as your OS user");
      // The tooltip keeps the worker's own journalled sentence, ADR reference included.
      expect(note.getAttribute("title")).toBe(policyText);
    }
    // No wording that would dress the policy up as a mode, a verdict, or a sandbox —
    // and, on the GENERIC line, no claim about the person's own directory either:
    // that sentence is ADR-0096 § 3.4's folder variant, and the worker only writes it
    // when the turn really ran in a bound folder. A notice that described the other
    // shape would be a notice that does not match the record it stands on.
    const text = screen
      .getAllByTestId("execution-policy-note")
      .map((n) => n.textContent)
      .join(" ");
    for (const banned of [
      "permissive-dev",
      "required",
      "verified",
      "sandboxed",
      "isolation=",
      "your directory",
      "your repository",
    ]) {
      expect(text).not.toContain(banned);
    }
  });

  it("prints the line as a standing warning, never as a failed run", () => {
    // The live run of ADR-0096 showed this note drawn in the `failed` set, which
    // reads as "the turn went wrong". The record says the opposite: the turn ran
    // and finished, with the reach the operator chose. So the box is the waiting
    // pale, the glyph is the waiting `!`, and neither the failed bg nor the `×`
    // may appear anywhere on the note (rule 06: the state is a colour AND a glyph
    // AND a word — painting the wrong one of the three says the wrong thing).
    const transcript = projectTranscript(
      frames(["conversation.notice", { kind: "execution_policy", text: policyText, seq: 3 }]),
    );
    render(<div>{renderItemsWithExecutionPolicy(transcript.items, "k", () => null)}</div>);
    const note = screen.getByTestId("execution-policy-note");
    expect(note.className).toContain("border-st-waiting-pale-edge");
    expect(note.className).toContain("bg-st-waiting-pale-body");
    expect(note.className).toContain("text-st-waiting-pale-fg");
    expect(note.className).not.toContain("failed");
    const glyph = note.querySelector('[aria-hidden="true"]');
    expect(glyph?.textContent).toBe("! ");
    expect(note.textContent).not.toContain("\u00d7");
  });

  it("leaves an unaffected run as exactly one call with the identical array", () => {
    const transcript = projectTranscript(
      frames(["conversation.notice", { kind: "workspace", text: "workspace: clone failed" }]),
    );
    let calls = 0;
    render(
      <div>
        {renderItemsWithExecutionPolicy(transcript.items, "k", (items) => {
          calls += 1;
          expect(items).toBe(transcript.items);
          return null;
        })}
      </div>,
    );
    expect(calls).toBe(1);
    expect(screen.queryByTestId("execution-policy-note")).toBeNull();
  });
});
