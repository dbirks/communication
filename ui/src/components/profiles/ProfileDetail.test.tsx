/**
 * The profile detail's APM lock chip and FROM APM PACKAGE panel against the
 * fake fetch. The chip and the panel answer from the agent-profiles list, so
 * the test mounts the detail behind that read (like the agents page does) and
 * walks the lock flow: an unlocked pin in the list, a live lock status, a
 * resolve that finishes while the operator watches.
 */
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import ProfileDetail from "./ProfileDetail";
import { useAgentProfiles } from "../../api/queries";
import type { AgentProfile, AgentProfileVersion, Me, SystemSandbox } from "../../api/types";
import type { Launcher } from "../../lib/profiles";
import { claudeProfile, meFixture, mockFetch, requestsTo, type RouteStub } from "../../test/fakes";

const admin: Me = { ...meFixture, is_org_admin: true };

const unlockedProfile: AgentProfile = {
  ...claudeProfile,
  name: "Claude Code (unlocked skills)",
  apm_package_ref: "mattpocock/skills#v1.3.1",
  apm_target: "claude",
  apm_lock_digest: null,
};

const lockedProfile: AgentProfile = {
  ...unlockedProfile,
  name: "Claude Code (pinned skills)",
  apm_lock_digest: `sha256:${"1a".repeat(32)}`,
  apm_contents: {
    skills: ["ask-matt"],
    instructions: ["README.md"],
    mcp_servers: ["github"],
    truncated: false,
  },
};

const LIST_PATH = "/api/v1/agent-profiles";
const LOCK_PATH = `/api/v1/agent-profiles/${unlockedProfile.id}/apm/lock`;

const cap = (
  name: "acp_session" | "resume" | "permission_prompts" | "nono_required",
  result: "observed" | "not_supported" | "not_tested" = "not_tested",
) => ({
  capability: name,
  result,
  observed_at: result === "observed" ? "2026-10-14T18:00:00Z" : null,
  evidence: result === "observed" ? "docs/compatibility/SANDBOX.md" : null,
});

/** C5 fixture: claude is fully evidenced; the rest are not. */
const launcherFixture: { launchers: Launcher[] } = {
  launchers: [
    {
      id: "claude",
      display_name: "Claude Code",
      registered: true,
      workers_online: 1,
      capabilities: [
        cap("acp_session", "observed"),
        cap("resume", "observed"),
        cap("permission_prompts", "observed"),
        cap("nono_required", "observed"),
      ],
    },
    {
      id: "codex",
      display_name: "Codex",
      registered: true,
      workers_online: 1,
      capabilities: [
        cap("acp_session", "observed"),
        cap("resume", "not_supported"),
        cap("permission_prompts", "observed"),
        cap("nono_required"),
      ],
    },
  ],
};

const sandboxFixture: SystemSandbox = {
  workers: [
    {
      worker_id: "01987a74-5555-7000-8000-abcdef012345",
      backend: "nono",
      backend_version: "0.80.0",
      enforcement: "required",
      verified: true,
    },
  ],
  pinned_backend_version: "0.80.0",
  policy_digest: `sha256:${"cd".repeat(32)}`,
};

/**
 * The agents page wires the list read into the detail; this harness reproduces
 * that edge without mounting the whole page.
 */
function LockFlow({ profile }: { profile: AgentProfile }) {
  const profiles = useAgentProfiles();
  const selected = profiles.data?.items.find((p) => p.id === profile.id) ?? profile;
  return (
    <ProfileDetail
      profile={selected}
      canWrite
      launchers={launcherFixture.launchers}
      sandbox={sandboxFixture}
      apmOpen
      onApmToggle={() => {}}
    />
  );
}

afterEach(cleanup);

/** The version history entries the stale-write tests read back. */
const versionV1: AgentProfileVersion = {
  profile_id: unlockedProfile.id,
  version: 1,
  snapshot: {
    name: "Claude Code (unlocked skills)",
    launcher_id: "claude",
    permission_mode: "ask",
  },
  created_by: admin.id,
  created_at: "2026-10-14T18:00:00Z",
};

const versionV2: AgentProfileVersion = {
  profile_id: unlockedProfile.id,
  version: 2,
  snapshot: {
    name: "Claude Code (unlocked skills)",
    launcher_id: "claude",
    permission_mode: "deny",
    apm_package_ref: "mattpocock/skills#v1.3.1",
    apm_target: "claude",
    apm_lock_digest: `sha256:${"1a".repeat(32)}`,
  },
  created_by: admin.id,
  created_at: "2026-10-14T18:05:00Z",
};

describe("ProfileDetail — APM lock chip and contents", () => {
  it("refetches the agent-profiles list when the lock resolve finishes, then shows the digest and contents", async () => {
    vi.useFakeTimers();
    try {
      const stubs: RouteStub[] = [
        { path: "/api/v1/me", body: admin },
        { path: "/api/v1/users", body: { items: [] } },
        { path: "/api/v1/projects", body: { items: [] } },
        { path: "/api/v1/launchers", body: launcherFixture },
        { path: "/api/v1/system/sandbox", body: sandboxFixture },
        { path: LIST_PATH, method: "GET", body: { items: [unlockedProfile] } },
        {
          path: LOCK_PATH,
          method: "GET",
          body: { request_id: "req-unlocked-1", status: "queued" },
        },
        {
          path: LOCK_PATH,
          method: "POST",
          body: { request_id: "req-unlocked-1", status: "queued" },
        },
        {
          path: `/api/v1/agent-profiles/${unlockedProfile.id}/usage`,
          method: "GET",
          body: { workflow_count: 0, step_count: 0, uses: [], truncated: false },
        },
      ];
      const { requests } = mockFetch(stubs);
      const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
      });
      render(
        <QueryClientProvider client={queryClient}>
          <MemoryRouter initialEntries={[`/profiles/${unlockedProfile.id}`]}>
            <Routes>
              <Route path="/profiles/:id" element={<LockFlow profile={unlockedProfile} />} />
            </Routes>
          </MemoryRouter>
        </QueryClientProvider>,
      );

      // Let the mount's reads land while every clock is fake.
      for (let i = 0; i < 5; i += 1) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(100);
        });
      }
      const detail = screen.getByTestId(`profile-detail-${unlockedProfile.id}`);
      // Unlocked pin: the honest "lock it" prompt, digest "—".
      expect(
        within(detail).getByTestId(`agent-apm-unlocked-${unlockedProfile.id}`).textContent,
      ).toContain("Lock the pin to see its contents");
      expect(within(detail).getByTestId(`agent-apm-digest-${unlockedProfile.id}`).textContent).toBe(
        "—",
      );
      const chip = screen.getByTestId(`profile-apm-lock-status-${unlockedProfile.id}`);
      expect(chip.textContent).toContain("queued");

      // The resolve lands: the status read moves to done, and the profiles
      // list — the read the chip and the panel answer from — must be refetched.
      const lockStub = stubs.find(
        (candidate) =>
          candidate.path === LOCK_PATH &&
          candidate.method === "GET" &&
          (candidate.body as { status?: string } | undefined)?.status === "queued",
      );
      expect(lockStub).toBeDefined();
      lockStub!.body = { request_id: "req-unlocked-1", status: "done", error: null };
      const listStub = stubs.find(
        (candidate) => candidate.path === LIST_PATH && candidate.method === "GET",
      );
      expect(listStub).toBeDefined();
      listStub!.body = { items: [lockedProfile] };

      const listGetsBeforeDone = requestsTo(requests, LIST_PATH, "GET").length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(3000);
      });
      // Flush the invalidated list refetch so the new pin can paint.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      // The agent-profiles list was refetched after the done transition.
      expect(requestsTo(requests, LIST_PATH, "GET").length).toBeGreaterThan(listGetsBeforeDone);

      // The chip now carries the profile's short digest.
      const doneChip = screen.getByTestId(`profile-apm-lock-status-${unlockedProfile.id}`);
      // shortDigest is 12 hex: `sha256:` + 64 hex, sliced to 12.
      expect(doneChip.textContent).toContain(`locked ✓ sha256:1a1a1a1a1a1a`);
      // The panel shows the digest and the skills the resolve reported.
      expect(within(detail).getByTestId(`agent-apm-digest-${unlockedProfile.id}`).textContent).toBe(
        "1a1a1a1a1a1a",
      );
      const contents = within(detail).getByTestId(`agent-apm-contents-${unlockedProfile.id}`);
      expect(contents.textContent).toContain("ask-matt");
      expect(contents.textContent).toContain("MCP SERVERS");
      // The "lock the pin" prompt is gone once the resolve is done.
      expect(within(detail).queryByTestId(`agent-apm-unlocked-${unlockedProfile.id}`)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("ProfileDetail — version glyph and stale writes", () => {
  it("shows the version glyph next to the profile name", async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ProfileDetail
            profile={unlockedProfile}
            canWrite
            launchers={launcherFixture.launchers}
            sandbox={sandboxFixture}
            apmOpen
            onApmToggle={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    const version = await screen.findByTestId("profile-version");
    expect(version.textContent).toContain("v1");
  });

  it("shows the stale-write conflict and the reload action on a 409", async () => {
    const stubs: RouteStub[] = [
      { path: "/api/v1/me", body: admin },
      { path: "/api/v1/projects", body: { items: [] } },
      { path: "/api/v1/launchers", body: launcherFixture },
      { path: "/api/v1/system/sandbox", body: sandboxFixture },
      { path: LIST_PATH, method: "GET", body: { items: [unlockedProfile] } },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}/versions`,
        method: "GET",
        body: { items: [versionV1, versionV2] },
      },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}`,
        method: "PATCH",
        status: 409,
        body: {
          type: "https://communication.dev/errors/conflict",
          title: "Conflict",
          status: 409,
          detail:
            "The agent profile changed since this write was prepared; re-read the version history and retry.",
        },
      },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}/usage`,
        method: "GET",
        body: { workflow_count: 0, step_count: 0, uses: [], truncated: false },
      },
    ];
    const { requests } = mockFetch(stubs);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ProfileDetail
            profile={unlockedProfile}
            canWrite
            launchers={launcherFixture.launchers}
            sandbox={sandboxFixture}
            apmOpen
            onApmToggle={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const save = (await screen.findByTestId(
      `agents-apm-save-${unlockedProfile.id}`,
    )) as HTMLButtonElement;
    expect(save.disabled).toBe(false);
    // Let the version history read land before the write, so the conflict
    // names the version the profile holds now.
    await screen.findByTestId("profile-history-row-v2");
    fireEvent.click(save);

    const stale = await screen.findByTestId(`agent-apm-stale-${unlockedProfile.id}`);
    expect(stale.textContent).toContain(
      "This profile changed since you opened it (now v2) — reload to see the change",
    );
    fireEvent.click(screen.getByTestId(`agent-apm-stale-reload-${unlockedProfile.id}`));
    // The reload re-reads the profile and the version history it invalidates.
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/agent-profiles/${unlockedProfile.id}/versions`, "GET").length,
      ).toBeGreaterThan(1),
    );
  }, 20000);
});

describe("the versioned save re-reads the HISTORY (ADR-0058)", () => {
  it("after a successful PATCH the versions query is invalidated and the panel can land v2", async () => {
    const stubs: RouteStub[] = [
      { path: "/api/v1/me", body: admin },
      { path: "/api/v1/projects", body: { items: [] } },
      { path: "/api/v1/launchers", body: launcherFixture },
      { path: "/api/v1/system/sandbox", body: sandboxFixture },
      { path: LIST_PATH, method: "GET", body: { items: [unlockedProfile] } },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}/versions`,
        method: "GET",
        body: { items: [versionV1] },
      },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}`,
        method: "PATCH",
        body: { ...unlockedProfile, version: 2 },
      },
      {
        path: `/api/v1/agent-profiles/${unlockedProfile.id}/usage`,
        method: "GET",
        body: { workflow_count: 0, step_count: 0, uses: [], truncated: false },
      },
    ];
    const { requests } = mockFetch(stubs);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ProfileDetail
            profile={unlockedProfile}
            canWrite
            launchers={launcherFixture.launchers}
            sandbox={sandboxFixture}
            apmOpen
            onApmToggle={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const save = (await screen.findByTestId(
      `agents-apm-save-${unlockedProfile.id}`,
    )) as HTMLButtonElement;
    // Let the first history read land (v1 only — the save has not happened yet).
    await screen.findByTestId("profile-history-row-v1");
    fireEvent.click(save);
    // The PATCH lands: the save is a NEW version, so the history must be
    // re-read, not left on the pre-save answer.
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/agent-profiles/${unlockedProfile.id}/versions`, "GET").length,
      ).toBeGreaterThan(1),
    );
  }, 20000);
});

describe("ProfileDetail — the permission axis in words (ADR-0069)", () => {
  /** The detail as the agents page renders it: the row plus its evidence reads. */
  function renderDetail(profile: AgentProfile) {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ProfileDetail
            profile={profile}
            canWrite={false}
            launchers={launcherFixture.launchers}
            sandbox={sandboxFixture}
            apmOpen={false}
            onApmToggle={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
  }

  it("says the boundary for the mode a never-asks launcher runs under", () => {
    // The deployed pi profile (created autonomous by the server, ADR-0069's
    // 2026-11-11 amendment): the enum alone told a reader nothing about what
    // keeps the turn safe.
    renderDetail({
      ...claudeProfile,
      id: "01987a71-pi00-7000-8000-abcdef012345",
      name: "Pi Autonomous",
      launcher_id: "pi",
      permission_mode: "autonomous_within_sandbox",
    });
    const label = screen.getByTestId("agent-permission-01987a71-pi00-7000-8000-abcdef012345");
    expect(label.textContent).toBe("permission: autonomous (sandbox is the boundary)");
    // The claim is the sandbox, so the tooltip says who wrote it: nobody did
    // from a request body.
    expect(label.getAttribute("title")).toContain("no verified prompting mode");
  });

  it("prints a prompting launcher's mode unchanged", () => {
    renderDetail({ ...claudeProfile, permission_mode: "ask" });
    expect(screen.getByTestId(`agent-permission-${claudeProfile.id}`).textContent).toBe(
      "permission: ask",
    );
  });
});

describe("ProfileDetail — the visuals opt-in (ADR-0097 § 2, V-enable)", () => {
  /** The detail behind the reads it makes, with the PATCH stubbed per test. */
  function mountVisuals(profile: AgentProfile, patchStub: RouteStub, canWrite: boolean) {
    const stubs: RouteStub[] = [
      { path: "/api/v1/me", body: admin },
      { path: "/api/v1/projects", body: { items: [] } },
      { path: "/api/v1/launchers", body: launcherFixture },
      { path: "/api/v1/system/sandbox", body: sandboxFixture },
      { path: LIST_PATH, method: "GET", body: { items: [profile] } },
      {
        path: `/api/v1/agent-profiles/${profile.id}/versions`,
        method: "GET",
        body: { items: [] },
      },
      {
        path: `/api/v1/agent-profiles/${profile.id}/usage`,
        method: "GET",
        body: { workflow_count: 0, step_count: 0, uses: [], truncated: false },
      },
      patchStub,
    ];
    const { requests } = mockFetch(stubs);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <ProfileDetail
            profile={profile}
            canWrite={canWrite}
            launchers={launcherFixture.launchers}
            sandbox={sandboxFixture}
            apmOpen={false}
            onApmToggle={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    return requests;
  }

  it("names the toggle and its help, and PATCHes only the flag + the version token", async () => {
    const profile: AgentProfile = { ...claudeProfile, visuals_enabled: false };
    const requests = mountVisuals(
      profile,
      {
        path: `/api/v1/agent-profiles/${claudeProfile.id}`,
        method: "PATCH",
        body: { ...profile, visuals_enabled: true, version: 2 },
      },
      true,
    );
    // The label and the ADR's help sentence, in words, not an enum echo.
    const label = await screen.findByTestId(`profile-visuals-label-${claudeProfile.id}`);
    expect(label.textContent).toBe("Can show diagrams");
    expect(screen.getByTestId(`profile-visuals-help-${claudeProfile.id}`).textContent).toBe(
      "Lets this agent publish diagrams and file trees into the chat (Shows).",
    );
    // The switch answers from the flag: off is off.
    const toggle = screen.getByTestId(`profile-visuals-toggle-${claudeProfile.id}`);
    expect((toggle as HTMLInputElement).checked).toBe(false);
    fireEvent.click(toggle);
    // The write carries ONLY the flag and the CAS token — not the pin, not the
    // model: a body carrying `visuals_enabled` alone must not touch the APM
    // triple, and the store relies on exactly that shape.
    await waitFor(() =>
      expect(
        requestsTo(requests, `/api/v1/agent-profiles/${claudeProfile.id}`, "PATCH").length,
      ).toBe(1),
    );
    const body = JSON.parse(
      requestsTo(requests, `/api/v1/agent-profiles/${claudeProfile.id}`, "PATCH")[0].body ?? "{}",
    );
    expect(body).toEqual({ visuals_enabled: true, version: 1 });
  });

  it("shows an opted-in profile's switch on", async () => {
    mountVisuals(
      { ...claudeProfile, visuals_enabled: true },
      { path: `/api/v1/agent-profiles/${claudeProfile.id}`, method: "PATCH", body: claudeProfile },
      true,
    );
    const toggle = await screen.findByTestId(`profile-visuals-toggle-${claudeProfile.id}`);
    expect((toggle as HTMLInputElement).checked).toBe(true);
  });

  it("renders the state as words, not a control, for a caller without the library role", async () => {
    mountVisuals(
      { ...claudeProfile, visuals_enabled: true },
      { path: `/api/v1/agent-profiles/${claudeProfile.id}`, method: "PATCH", body: claudeProfile },
      false,
    );
    const line = await screen.findByTestId(`profile-visuals-readonly-${claudeProfile.id}`);
    expect(line.textContent).toBe("on — read-only for you");
    expect(screen.queryByTestId(`profile-visuals-toggle-${claudeProfile.id}`)).toBeNull();
  });

  it("surfaces the server's refusal inline instead of flickering the switch", async () => {
    const profile: AgentProfile = { ...claudeProfile, visuals_enabled: false };
    mountVisuals(
      profile,
      {
        path: `/api/v1/agent-profiles/${claudeProfile.id}`,
        method: "PATCH",
        status: 403,
        body: {
          type: "about:blank",
          title: "Forbidden",
          status: 403,
          detail: "Editing an agent profile requires the organization's library role.",
        },
      },
      true,
    );
    const toggle = await screen.findByTestId(`profile-visuals-toggle-${claudeProfile.id}`);
    fireEvent.click(toggle);
    const problem = await screen.findByTestId(`profile-visuals-problem-${claudeProfile.id}`);
    expect(problem.textContent).toContain("Forbidden");
  });
});
