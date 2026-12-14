/**
 * The `os_user` execution-policy line (ADR-0096 § 2.1: the label, shown on the
 * chat itself).
 *
 * A turn that runs as the operator's own OS user has no sandbox to report, and
 * the ADR requires the label on the chat — so the worker journals ONE
 * `conversation.notice` of kind `execution_policy` for that turn, and this
 * component is what the transcript prints in its place: the muted fold line is
 * honest but reads like any other system note, and a promise about the agent's
 * reach over your files is not a note you should have to notice.
 *
 * The heading is the app's one copy string (`api/sandbox.ts`) — the same sentence
 * the profile row and the sandbox panel use — so no screen can soften it into
 * "advanced mode". What the line does NOT claim: any sandbox, any enforcement
 * mode, any boundary.
 *
 * ADR-0096 § 3.4 gives this line a second shape, and which one prints is the
 * worker's fact rather than the UI's guess. A turn in a workspace the worker built
 * says the generic sentence above. A turn bound to a local folder says where the
 * edits land, in the same sentence — "Edits go straight into <path>" — because for
 * that chat the useful half of "no sandbox" is not the absence of a boundary but
 * the presence of a directory: the agent is editing the files you were already
 * looking at, with no copy and no checkpoint between. The path is read out of the
 * journalled line (`inPlaceFolderFromNotice`), so this component prints a path the
 * record named and never one it inferred; a notice worded the older way, or a
 * server that has no folder arm yet, keeps the generic paragraph, which stays true.
 *
 * The sandbox verdict stays where it lives (`TurnSandboxPanel`) and says what the
 * record holds; for this launch the record is empty, because nothing enforced
 * anything.
 *
 * The tone is the `waiting` (warning) set, not the `failed` set: this line is a
 * standing fact about how the turn ran — one you opted into — and a red panel with
 * an `×` reads as "this turn went wrong", which the record does not say. The
 * waiting pale (the `#f0a93a` family in `ui/src/styles/tokens.css`) with the `!`
 * glyph is the treatment every other warning notice in the app uses
 * (`home/DecisionCallout`, `home/NeedsYouCards`, the transcript's open permission
 * card), and rule 06 still holds: the state arrives as glyph + word + colour, and
 * the words here are the policy itself.
 */
import { Fragment } from "react";
import type { ReactNode } from "react";
import { EXECUTION_POLICY_COPY, EXECUTION_POLICY_KIND } from "../../api/sandbox";
import { STATES } from "../ds/states";
import type { TranscriptItem } from "../../api/transcript";

/** The item this component cuts on: a system notice of the execution-policy kind.
 * Exported for tests. */
export function isExecutionPolicyNotice(item: TranscriptItem): boolean {
  return item.kind === "system" && item.noticeKind === EXECUTION_POLICY_KIND;
}

/** The same fact over a whole run's items — a host that must not render the plain
 * fold line twice asks this. Exported for tests. */
export function hasExecutionPolicyNotice(items: readonly TranscriptItem[]): boolean {
  return items.some(isExecutionPolicyNotice);
}

/**
 * Does the TURN being shown run as the operator's OS user?
 *
 * This is the only form of the question a surface may ask, and the thread-wide
 * one is not a question worth answering: ADR-0096 § 2.5 forbids an unsandboxed
 * run reading as a sandboxed one AND a sandboxed run reading as this, and a
 * conversation's policy is not permanent — the controller switches the chat's
 * agent and profile between turns (ADR-0068), so a thread can hold one
 * `os_user` turn and five sandboxed ones. "Some line in this transcript says
 * so" would therefore print "Runs as your OS user" over a turn that ran with a
 * unit home and materialized secrets.
 *
 * So: walk back to the newest execution-policy notice — the newest line of this
 * kind is the journal's latest word on the policy — and it counts only when it
 * names the turn being shown. A notice whose `turn_id` is absent cannot be
 * attributed to any turn and is not claimed for this one.
 */
export function executionPolicyNoticeForTurn(
  items: readonly TranscriptItem[],
  turnId: string,
): boolean {
  if (!turnId) return false;
  for (let i = items.length - 1; i >= 0; i -= 1) {
    const item = items[i];
    if (isExecutionPolicyNotice(item)) {
      return item.kind === "system" && item.turnId === turnId;
    }
  }
  return false;
}

/**
 * The directory an in-place folder turn named, read out of the worker's own
 * journalled sentence, or null when the line is the generic one.
 *
 * The phrase is the contract, and the contract has ONE TEXT: the sentence the worker
 * journals lives in `testdata/adr-0096-folder-notice.txt`, and both sides of the wire
 * read that file rather than a copy of it — a Go test (`internal/worker`'s
 * TestFolderExecutionPolicyNoticeMatchesTheGoldenFixture) compares the worker's format
 * string against it, and this module's test parses it through the function below. A
 * sentence hand-copied into a browser and hand-copied into a Go file drifts apart in
 * silence, and the silence is a folder chat that shows no path: the parse would keep
 * answering null, the note would keep printing the generic paragraph, and both screens
 * would still look finished.
 *
 * The sentence is the worker's, the path in it is the claim's, and this is the only
 * place the UI learns where a folder chat's edits go. A reader that finds no phrase
 * prints the generic paragraph, which is the true sentence for every turn that did not
 * run in place — including every turn a server before ADR-0096 § 3 ever journalled.
 * Exported for tests.
 */
export const FOLDER_NOTICE_MARKER = "Edits go straight into ";

export function inPlaceFolderFromNotice(text: string): string | null {
  const at = text.indexOf(FOLDER_NOTICE_MARKER);
  if (at < 0) return null;
  const path = text
    .slice(at + FOLDER_NOTICE_MARKER.length)
    .trim()
    .replace(/[.]$/, "");
  // A path the record did not name is no path at all, and an empty one would print
  // the sentence with a hole where the directory belongs.
  return path.startsWith("/") ? path : null;
}

/** One execution-policy line, in the reader's words. The tooltip carries the
 * worker's own journalled sentence, exactly as every other upgraded system line
 * does: the UI's words are the reading line, the wire's words stay reachable. */
export function ExecutionPolicyNote({ item }: { item: TranscriptItem }) {
  if (item.kind !== "system") return null;
  const folder = inPlaceFolderFromNotice(item.text);
  const warn = STATES.waiting;
  return (
    <div
      data-testid="execution-policy-note"
      role="status"
      title={item.text}
      className="rounded-[10px] border border-st-waiting-pale-edge bg-st-waiting-pale-body px-[12px] py-[10px] text-st-waiting-pale-fg"
    >
      <div className="flex items-baseline gap-2 text-[12.5px]">
        <span className={`shrink-0 font-mono text-[10.5px] ${warn.tagFg}`}>
          <span aria-hidden="true">{warn.glyph} </span>
          <span className="sr-only">No sandbox. </span>
        </span>
        <span>{EXECUTION_POLICY_COPY}</span>
      </div>
      <p className="m-0 wrap-anywhere pt-[2px] text-[12.5px]" data-testid="execution-policy-detail">
        {folder ? (
          <>
            The agent ran with your own account&apos;s access to your files — not in a sandbox, and
            not in a copy. Edits go straight into{" "}
            <code className="wrap-anywhere break-all font-mono text-[12px]">{folder}</code>, the
            folder this chat is bound to, with no checkpoint and no rollback of its own.
          </>
        ) : (
          <>
            The agent ran with your own account&apos;s access to your files — not in a sandbox. This
            agent can use everything your account can.
          </>
        )}
      </p>
    </div>
  );
}

/**
 * A run's items with every execution-policy notice cut out and printed in its
 * place — the same shape as `renderItemsWithEnvironment` and
 * `renderSplitAtTurnFailures`, so a conversation with no such note renders the
 * identical tree. Exported for tests: pure, and the whole behaviour of the cut.
 */
export function renderItemsWithExecutionPolicy(
  items: TranscriptItem[],
  keyBase: string,
  renderItems: (items: TranscriptItem[]) => ReactNode,
): ReactNode {
  if (!items.some(isExecutionPolicyNotice)) return renderItems(items);
  const blocks: ReactNode[] = [];
  let run: TranscriptItem[] = [];
  const flush = (index: number) => {
    if (run.length > 0) {
      blocks.push(<Fragment key={`${keyBase}-policyrun-${index}`}>{renderItems(run)}</Fragment>);
      run = [];
    }
  };
  let runIndex = 0;
  let policyIndex = 0;
  for (const item of items) {
    if (isExecutionPolicyNotice(item)) {
      flush(runIndex++);
      blocks.push(
        <ExecutionPolicyNote key={`${keyBase}-policy-${policyIndex++}-${item.id}`} item={item} />,
      );
    } else {
      run.push(item);
    }
  }
  flush(runIndex);
  return <>{blocks}</>;
}
