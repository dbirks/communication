import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ComponentProps, ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FieldChange, ProposalDiff } from "./proposalDiff";
import { fieldLabel, ProposalReview, wordDiff } from "./ProposalReview";

type ReviewProps = ComponentProps<typeof ProposalReview>;

afterEach(cleanup);

const step = (id: string, kind: string, isScope = false) => ({
  id,
  kind,
  label: id,
  isScope,
});

const addedStep = (id: string, kind: string, fields: FieldChange[] = [], isScope = false) => ({
  ...step(id, kind, isScope),
  fields,
});

const longPromptBefore = "Summarize the change briefly in one short line for the reviewer";
const longPromptAfter = "Summarize the change in one short line for the reviewer and link the run";

function makeDiff(overrides: Partial<ProposalDiff> = {}): ProposalDiff {
  return {
    added: [
      addedStep("fix", "agent.acp", [
        { field: "config.profile", before: undefined, after: "reviewer" },
        { field: "config.prompt", before: undefined, after: longPromptAfter },
      ]),
      addedStep("loop", "scope.repeat", [], true),
    ],
    edited: [
      {
        ...step("pr", "agent.acp"),
        fields: [
          { field: "config.prompt", before: longPromptBefore, after: longPromptAfter },
          { field: "config.maxTurns", before: 3, after: 5 },
          { field: "dependsOn", before: ["fix"], after: ["fix", "loop"] },
        ],
      },
    ],
    removed: [step("legacy", "process.exec")],
    addedEdges: [
      { from: "fix", to: "pr" },
      { from: "pr", to: "loop" },
    ],
    removedEdges: [{ from: "legacy", to: "pr" }],
    count: 4,
    ...overrides,
  };
}

function renderReview(overrides: Partial<ProposalDiff> = {}, props: Partial<ReviewProps> = {}) {
  const handlers = {
    focusedId: null as string | null,
    onFocus: vi.fn(),
    onShowOnCanvas: vi.fn(),
    onClose: vi.fn(),
    sheet: false,
    footer: undefined as ReactNode,
  };
  const result = render(
    <ProposalReview
      diff={makeDiff(overrides)}
      focusedId={handlers.focusedId}
      onFocus={handlers.onFocus}
      onShowOnCanvas={handlers.onShowOnCanvas}
      onClose={handlers.onClose}
      sheet={handlers.sheet}
      footer={handlers.footer}
      {...props}
    />,
  );
  return { ...handlers, container: result.container };
}

describe("wordDiff", () => {
  it("marks the words only one side has", () => {
    const ops = wordDiff("write the fix now", "write the fix then test");
    expect(
      ops
        .filter((o) => o.kind === "del")
        .map((o) => o.text)
        .join(""),
    ).toContain("now");
    expect(
      ops
        .filter((o) => o.kind === "add")
        .map((o) => o.text)
        .join(""),
    ).toContain("test");
    expect(
      ops
        .filter((o) => o.kind === "same")
        .map((o) => o.text)
        .join(""),
    ).toContain("write the fix");
  });
});

describe("ProposalReview", () => {
  it("renders the header count and the counts line", () => {
    renderReview();
    const panel = screen.getByTestId("proposal-review");
    expect(panel.getAttribute("role")).toBe("dialog");
    expect(panel.getAttribute("aria-label")).toBe("Review proposed changes");
    expect(panel.textContent).toContain("REVIEW · 4 PROPOSED CHANGES");
    expect(panel.textContent).toContain("2 added · 1 edited · 1 removed");
  });

  it("says CHANGE for one change and omits zero counts", () => {
    const one = makeDiff({
      added: [],
      edited: [
        { ...step("pr", "agent.acp"), fields: [{ field: "config.maxTurns", before: 3, after: 5 }] },
      ],
      removed: [],
      addedEdges: [],
      count: 1,
    });
    render(
      <ProposalReview
        diff={one}
        focusedId={null}
        onFocus={vi.fn()}
        onShowOnCanvas={vi.fn()}
        onClose={vi.fn()}
      />,
    );
    const panel = screen.getByTestId("proposal-review");
    expect(panel.textContent).toContain("REVIEW · 1 PROPOSED CHANGE");
    expect(panel.textContent).toContain("1 edited");
    expect(panel.textContent).not.toContain("added");
    expect(panel.textContent).not.toContain("removed");
  });

  it("lists rows added, then edited, then removed", () => {
    const { container } = renderReview();
    const ids = Array.from(
      container.querySelectorAll("[data-testid^='proposal-change-']"),
      (node) => node.getAttribute("data-testid"),
    );
    expect(ids).toEqual([
      "proposal-change-fix",
      "proposal-change-loop",
      "proposal-change-pr",
      "proposal-change-legacy",
    ]);
  });

  it("labels wraps and struck-through removals", () => {
    renderReview();
    expect(screen.getByTestId("proposal-change-loop").textContent).toContain(
      "new wrap · scope.repeat",
    );
    expect(screen.getByTestId("proposal-change-pr").textContent).toContain("edited · agent");
    const legacy = screen.getByTestId("proposal-change-legacy");
    expect(legacy.textContent).toContain("removed · command");
    expect(legacy.querySelector(".line-through")).not.toBeNull();
    // A removed change has no way to be shown on the canvas.
    expect(screen.queryByTestId("proposal-show-legacy")).toBeNull();
    expect(screen.getByTestId("proposal-show-fix")).toBeTruthy();
  });

  it("word-diffs a long prompt, marking removed and added words", () => {
    renderReview();
    const row = screen.getByTestId("proposal-change-pr");
    const del = Array.from(row.querySelectorAll('[data-diff="del"]'))
      .map((node) => node.textContent)
      .join("");
    const add = Array.from(row.querySelectorAll('[data-diff="add"]'))
      .map((node) => node.textContent)
      .join("");
    expect(del).toContain("briefly");
    expect(add).toContain("and link the run");
    const delNode = row.querySelector('[data-diff="del"]');
    expect(delNode?.className).toContain("bg-st-failed-tag");
    expect(delNode?.className).toContain("line-through");
    const addNode = row.querySelector('[data-diff="add"]');
    expect(addNode?.className).toContain("underline");
    // The field is named in the reviewer's words, not the engine's key.
    expect(row.textContent).toContain("Prompt");
    expect(row.textContent).not.toContain("Config.");
  });

  it("shows non-string and short values as before → after", () => {
    renderReview();
    const row = screen.getByTestId("proposal-change-pr");
    expect(row.textContent).toContain("3 → 5");
    expect(row.textContent).toContain("fix → fix, loop");
    expect(row.textContent).toContain("Runs after");
  });

  it("names an edited field and its values in words, not JSON", () => {
    renderReview({
      edited: [
        {
          ...step("pr", "process.exec"),
          fields: [{ field: "dependsOn", before: ["read_the_issue"], after: ["check_types"] }],
        },
      ],
    });
    const row = screen.getByTestId("proposal-change-pr");
    expect(row.textContent).toContain("Runs after");
    expect(row.textContent).toContain("read_the_issue → check_types");
    expect(row.textContent).not.toContain("[");
    expect(row.textContent).not.toContain('"');
    expect(row.textContent).toContain("edited · command");
  });

  it("shows what an added step runs", () => {
    renderReview({
      added: [
        addedStep("test", "process.exec", [
          { field: "config.executable", before: undefined, after: "pnpm" },
          { field: "config.args", before: undefined, after: ["test", "--run"] },
        ]),
      ],
    });
    const row = screen.getByTestId("proposal-change-test");
    expect(row.textContent).toContain("new step · command");
    const fields = row.querySelectorAll('[data-testid="review-added-field"]');
    // Review 3, F12: executable and arguments read as one command line.
    expect(fields).toHaveLength(1);
    expect(fields[0].textContent).toContain("Runs");
    expect(fields[0].textContent).toContain("pnpm test --run");
    // No diff marks on an added step's fields.
    expect(row.querySelector(".line-through")).toBeNull();
    expect(row.querySelector('[data-diff="add"]')).toBeNull();
  });

  it("flags a proposed field that is not a setting of the step's kind", () => {
    renderReview({
      added: [
        addedStep("check_types", "process.exec", [
          { field: "config.executable", before: undefined, after: "sh" },
          { field: "config.command", before: undefined, after: ["pnpm", "tsc"] },
        ]),
      ],
    });
    const row = screen.getByTestId("proposal-change-check_types");
    const fields = row.querySelectorAll('[data-testid="review-added-field"]');
    expect(fields[0].textContent).toContain("sh");
    expect(fields[1].textContent).toContain("Command");
    expect(screen.getAllByTestId("review-unknown-field")).toHaveLength(1);
    expect(screen.getByTestId("review-unknown-field").textContent).toContain(
      "Not a setting of a command step",
    );
  });

  it("reads message lists and objects in words", () => {
    renderReview({
      edited: [
        {
          ...step("pr", "model.chat"),
          fields: [
            {
              field: "config.messages",
              before: [{ role: "user", content: "read the issue" }],
              after: [
                { role: "user", content: "read the issue" },
                { role: "user", content: "link the run" },
              ],
            },
            {
              field: "retryPolicy",
              before: { maxAttempts: 2, backoffSeconds: 30 },
              after: { maxAttempts: 3, backoffSeconds: 30 },
            },
          ],
        },
      ],
    });
    const row = screen.getByTestId("proposal-change-pr");
    expect(row.textContent).toContain("Messages");
    expect(row.textContent).toContain("read the issue → read the issue / link the run");
    expect(row.textContent).toContain("Retry policy");
    expect(row.textContent).toContain(
      "maxAttempts: 2 · backoffSeconds: 30 → maxAttempts: 3 · backoffSeconds: 30",
    );
    expect(row.textContent).not.toContain("{");
  });

  it("splits an unmapped key into words", () => {
    expect(fieldLabel("retryPolicy.maxAttempts")).toBe("Retry policy max attempts");
    expect(fieldLabel("config.passWhen")).toBe("Done when");
  });

  it("lists an added row's new connections and no removed edges", () => {
    renderReview();
    expect(screen.getByTestId("proposal-change-fix").textContent).toContain("fix → pr");
    expect(screen.getByTestId("proposal-change-legacy").textContent).not.toContain("legacy → pr");
  });

  it("focuses the ink-bordered row and calls onFocus as it moves down", () => {
    const { onFocus } = renderReview({}, { focusedId: "fix" });
    expect(screen.getByTestId("proposal-change-pr").className).toContain("border-line");
    expect(screen.getByTestId("proposal-change-fix").className).toContain("border-ink");
    fireEvent.keyDown(screen.getByTestId("proposal-change-fix"), { key: "ArrowDown" });
    fireEvent.keyDown(screen.getByTestId("proposal-change-loop"), { key: "ArrowDown" });
    const third = screen.getByTestId("proposal-change-pr");
    expect(third.className).toContain("border-ink");
    expect(document.activeElement).toBe(third);
    expect(onFocus).toHaveBeenCalledTimes(2);
    expect(onFocus).toHaveBeenLastCalledWith("pr");
  });

  it("calls onFocus when a row is clicked", () => {
    const { onFocus } = renderReview({}, { focusedId: "fix" });
    fireEvent.click(screen.getByTestId("proposal-change-pr"));
    expect(onFocus).toHaveBeenCalledWith("pr");
  });

  it("shows the focused change on the canvas with Enter and the icon button", () => {
    const { onShowOnCanvas } = renderReview({}, { focusedId: "loop" });
    fireEvent.keyDown(screen.getByTestId("proposal-change-loop"), { key: "Enter" });
    expect(onShowOnCanvas).toHaveBeenCalledWith("loop");
    fireEvent.click(screen.getByTestId("proposal-show-fix"));
    expect(onShowOnCanvas).toHaveBeenCalledWith("fix");
  });

  it("closes with Escape and with ×", () => {
    const { onClose } = renderReview();
    fireEvent.keyDown(screen.getByTestId("proposal-change-fix"), { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByTestId("proposal-review-close"));
    expect(onClose).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("proposal-review-close").getAttribute("aria-label")).toBe("Close");
  });

  it("says so when the proposal changes nothing", () => {
    renderReview({
      added: [],
      edited: [],
      removed: [],
      addedEdges: [],
      removedEdges: [],
      count: 0,
    });
    const panel = screen.getByTestId("proposal-review");
    expect(panel.textContent).toContain("REVIEW · 0 PROPOSED CHANGES");
    expect(panel.textContent).toContain("Nothing to review: the proposal changes nothing.");
    expect(panel.querySelector("[data-testid^='proposal-change-']")).toBeNull();
  });

  it("is a bottom sheet on phone and carries the footer", () => {
    renderReview({}, { sheet: true, footer: <button type="button">Apply proposal</button> });
    const panel = screen.getByTestId("proposal-review");
    expect(panel.className).toContain("max-h-[60dvh]");
    expect(panel.className).toContain("rounded-t-[14px]");
    expect(panel.className).toContain("inset-x-0");
    expect(panel.getAttribute("aria-modal")).toBe("true");
    expect(screen.getByTestId("proposal-review-footer").textContent).toBe("Apply proposal");
    // A phone has no keyboard: no hint line.
    expect(screen.queryByTestId("proposal-review-hints")).toBeNull();
    expect(panel.textContent).not.toContain("esc close");
  });

  it("is a docked panel on desktop with no footer row", () => {
    renderReview();
    const panel = screen.getByTestId("proposal-review");
    expect(panel.className).toContain("w-[372px]");
    expect(panel.className).toContain("right-4");
    expect(panel.className).toContain("top-[138px]");
    expect(panel.className).toContain("max-h-[calc(100%-222px)]");
    expect(panel.className).not.toContain("bottom-4");
    expect(panel.className).toContain("border-fill-edge");
    expect(panel.getAttribute("aria-modal")).toBeNull();
    expect(screen.queryByTestId("proposal-review-footer")).toBeNull();
    expect(screen.getByTestId("proposal-review-hints").textContent).toContain(
      "↑↓ next change · ↵ show on canvas · esc close",
    );
  });
});
