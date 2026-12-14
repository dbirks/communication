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
 * The wording is the app's one copy string (`api/sandbox.ts`) — the same sentence
 * the profile row and the sandbox panel use — so no screen can soften it into
 * "advanced mode". What the line does NOT claim: any sandbox, any enforcement
 * mode, any boundary. It also claims nothing about the user's working copy: a
 * turn of this step runs in a workspace the worker made, because binding a folder
 * in place is ADR-0096 § 3 and lands in the next step (B4b) — a security notice
 * that described a future layout would be a notice that does not match the record.
 * The sandbox verdict stays where it lives (`TurnSandboxPanel`) and says what the
 * record holds; for this launch the record is empty, because nothing enforced
 * anything.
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

/** One execution-policy line, in the reader's words. The tooltip carries the
 * worker's own journalled sentence, exactly as every other upgraded system line
 * does: the UI's words are the reading line, the wire's words stay reachable. */
export function ExecutionPolicyNote({ item }: { item: TranscriptItem }) {
  if (item.kind !== "system") return null;
  const failed = STATES.failed;
  return (
    <div
      data-testid="execution-policy-note"
      role="status"
      title={item.text}
      className="rounded-[10px] border border-st-failed-pale-edge bg-st-failed-pale-body px-[12px] py-[10px] text-st-failed-pale-fg"
    >
      <div className="flex items-baseline gap-2 text-[12.5px]">
        <span className={`shrink-0 font-mono text-[10.5px] ${failed.tagFg}`}>
          <span aria-hidden="true">{failed.glyph} </span>
          <span className="sr-only">No sandbox. </span>
        </span>
        <span>{EXECUTION_POLICY_COPY}</span>
      </div>
      <p className="m-0 wrap-anywhere pt-[2px] text-[12.5px]">
        The agent ran with your own account&apos;s access to your files — not in a sandbox. This
        agent can use everything your account can.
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
