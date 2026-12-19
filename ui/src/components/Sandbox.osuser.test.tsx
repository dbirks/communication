/**
 * ADR-0096 § 2.1/§ 2.5, the panel's half: a turn that ran as the operator's OS
 * user has NO sandbox record — the launch writes no `sandbox.*` row, precisely
 * because there was no chain to record. The panel's ordinary sentence for an empty
 * record ("Ran under unknown enforcement WITHOUT a verified sandbox") describes a
 * unit that never launched, which this one did; when the caller names the policy,
 * the panel must state the policy in the app's one label, as loudly as it flags any
 * other isolation=none launch. And it must still never claim a sandbox — nor may it
 * state the policy over a record that says otherwise, which is the case the last two
 * tests pin.
 */
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TurnSandboxPanel } from "./Sandbox";
import { EXECUTION_POLICY_COPY } from "../api/sandbox";
import { mockFetch, turnSandboxFixture, type RouteStub } from "../test/fakes";
import type { TurnSandbox } from "../api/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const turnId = "01987a7d-0000-7000-8000-abcdef012345";

/** The record the store returns for a turn whose journal holds no sandbox event:
 * stage `none`, nothing verified, no mode, no ids (`internal/store/postgres/m3api.go`). */
const emptyRecord: TurnSandbox = {
  ...turnSandboxFixture,
  turn_id: turnId,
  stage: "none",
  backend: "none",
  verified: false,
  enforcement: null,
  workspace_id: null,
  worker_id: null,
  policy_digest: null,
  grants: [],
  denied_what: [],
  child_started: false,
};

function mount(body: TurnSandbox, osUser: boolean) {
  const routes: RouteStub[] = [{ path: `/api/v1/turns/${turnId}/sandbox`, body }];
  const { fetchMock } = mockFetch(routes);
  vi.stubGlobal("fetch", fetchMock);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <TurnSandboxPanel turnId={turnId} osUser={osUser} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("TurnSandboxPanel under the os_user policy", () => {
  it("states the policy and flags it when the caller names the turn's policy", async () => {
    mount(emptyRecord, true);
    // The policy, said ONCE (the f0d3c52 shape said it three times: the verdict
    // sentence, the inner box's title, and the inner box's body). The header tag
    // carries "! NO SANDBOX"; this one line is the statement; the fact rows are
    // the evidence.
    const line = await screen.findByTestId("sandbox-execution-policy");
    expect(line.textContent).toBe(EXECUTION_POLICY_COPY);
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain("Runs as your OS user");
    const panel = screen.getByTestId("sandbox-verdict-panel");
    expect(panel.textContent?.split(EXECUTION_POLICY_COPY).length - 1).toBe(1);
    // The chip says what is true of this launch, and nothing else: no sandbox —
    // the waiting set's `!` glyph over the tag, uppercased by the chip's own CSS,
    // so the header reads "! NO SANDBOX".
    const chip = screen.getByText("no sandbox").parentElement as HTMLElement;
    expect(chip.textContent).toContain("!");
    expect(chip.className).toContain("bg-st-waiting-tag");
    // …and the panel bar wears the same amber. The live run showed "× NO SANDBOX"
    // on the red failed treatment, which reads "this turn went wrong" — the
    // record does not say that; the person opted into this policy. The chat's own
    // ExecutionPolicyNote wears the waiting set (`!`, the pale amber), and the
    // verdict wears the same one (ADR-0096 § 2.1, the f033619 note).
    const bar = panel.querySelector('[data-ds-bar=""]') as HTMLElement;
    expect(bar?.className).toContain("bg-st-waiting-strong");
    // The one line itself is amber too, never the red of a failure (the tone
    // rides on the verdict sentence that carries it).
    const verdict = screen.getByTestId("sandbox-verdict");
    expect(verdict.className).toContain("text-st-waiting-pale-fg");
    expect(verdict.className).not.toContain("st-failed");
    expect(panel.textContent).not.toContain("×");
    // Never a claim the record does not carry.
    for (const banned of ["permissive-dev", "verified", "sandboxed", "unknown enforcement"]) {
      expect(panel.textContent).not.toContain(banned);
    }
  });

  it("keeps the old sentence when the caller does not name the policy", async () => {
    mount(emptyRecord, false);
    await screen.findByTestId("sandbox-verdict-panel");
    expect(screen.queryByTestId("sandbox-execution-policy")).toBeNull();
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain("unknown enforcement");
  });

  it("does not let the policy overwrite a recorded refusal", async () => {
    mount(
      {
        ...emptyRecord,
        stage: "grant_assert",
        reason: "temp_path_grant",
        backend: "nono",
        workspace_id: "01987a7c-0000-7000-8000-abcdef012345",
      } as TurnSandbox,
      true,
    );
    const alert = await screen.findByTestId("sandbox-verdict-alert");
    expect(alert.textContent).toContain("Nothing ran");
    expect(screen.queryByTestId("sandbox-execution-policy")).toBeNull();
    // A record that REPORTS a failure keeps the red treatment — the amber
    // os_user tone must not have softened this one.
    expect(alert.className).toContain("border-st-failed-strong");
  });

  it("states no policy over a record that reported grants", async () => {
    // The shape that makes the panel's claim a lie: an empty-stage record that
    // nevertheless names grants. Something enforced something for this turn, so the
    // panel has a record to report and the OS-user sentence — whose whole content is
    // that nothing enforced anything — does not belong on it. This is the case the
    // panel used to answer with the alert while its own sentence said "unknown
    // enforcement", because the two halves tested the shape differently; one
    // predicate (`recordReportsNoSandbox`) now decides both, and they cannot come
    // apart (ADR-0096 § 2.5).
    mount({ ...emptyRecord, grants: [{ role: "workspace_repo", access: "rw" }] }, true);
    await screen.findByTestId("sandbox-verdict-panel");
    expect(screen.queryByTestId("sandbox-execution-policy")).toBeNull();
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain("unknown enforcement");
    expect(screen.getByTestId("sandbox-verdict-panel").textContent).not.toContain(
      "Runs as your OS user",
    );
  });

  it("shows the grants it was told about, so the policy sentence never replaces evidence", async () => {
    // The same record, denied the policy sentence: what the panel prints is the
    // ordinary reading of a launch with no verification, grants and all. Claiming
    // the policy here would not just be wrong, it would be wrong in the direction
    // that hides which directories a turn could write.
    mount({ ...emptyRecord, grants: [{ role: "workspace_home", access: "rw" }] }, false);
    await screen.findByTestId("sandbox-verdict-panel");
    expect(screen.getByTestId("sandbox-grants").textContent).toContain("workspace_home");
    expect(screen.getByTestId("sandbox-verdict").textContent).toContain(
      "WITHOUT a verified sandbox",
    );
  });
});
