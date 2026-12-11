/**
 * The project's ORCHESTRATOR panel (ADR-0095) against the fake fetch: the
 * state line the project read carries (Off, or "Runs on <joined name>"), the
 * maintainer's select + Save whose PATCH names `orchestrator_profile_id` (the
 * explicit `null` for Off) plus the project's `version`, the "Saving…" pending
 * state, the lost-CAS sentence, and the read-only view for everyone else.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";
import { OrchestratorPanel } from "./OrchestratorPanel";
import {
  claudeProfile,
  codexProfile,
  mockFetch,
  projectFixture,
  requestsTo,
  type RouteStub,
} from "../../test/fakes";
import type { Project } from "../../api/types";

const projectPath = `/api/v1/projects/${projectFixture.id}`;

function project(overrides: Partial<Project> = {}): Project {
  return { ...projectFixture, ...overrides };
}

const patchRoute = (body: unknown, status = 200): RouteStub => ({
  path: projectPath,
  method: "PATCH",
  status,
  body,
});

function mount(current: Project, extra: RouteStub[] = []) {
  const { requests } = mockFetch([
    { path: "/api/v1/agent-profiles", body: { items: [claudeProfile, codexProfile] } },
    ...extra,
  ]);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <OrchestratorPanel project={current} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

function saveButton(): HTMLButtonElement {
  return screen.getByTestId("orchestrator-profile-save") as HTMLButtonElement;
}

/** The select once the agent-profiles read has answered and its options exist. */
async function selectWithProfiles(): Promise<HTMLSelectElement> {
  const select = (await screen.findByTestId("orchestrator-profile-select")) as HTMLSelectElement;
  await waitFor(() =>
    expect([...select.options].some((option) => option.value === codexProfile.id)).toBe(true),
  );
  return select;
}

afterEach(cleanup);

describe("OrchestratorPanel — the state line", () => {
  it("reads Off when the project names no orchestrator", async () => {
    mount(project());
    expect((await screen.findByTestId("orchestrator-state")).textContent).toBe("Off");
    // The panel carries its own title and copy, and the select starts on Off
    // with Save disabled until something changes.
    expect(screen.getByTestId("orchestrator-panel")).toBeTruthy();
    expect(screen.getByText(/An agent you talk to about the whole project\./)).toBeTruthy();
    const select = await selectWithProfiles();
    expect(select.value).toBe("");
    expect(saveButton().disabled).toBe(true);
  });

  it("reads the joined profile name when it runs on one", async () => {
    mount(
      project({
        orchestrator_profile_id: claudeProfile.id,
        orchestrator_profile_name: claudeProfile.name,
      }),
    );
    expect((await screen.findByTestId("orchestrator-state")).textContent).toBe(
      `Runs on ${claudeProfile.name}`,
    );
    const select = await selectWithProfiles();
    expect(select.value).toBe(claudeProfile.id);
    // No change yet: Save stays disabled.
    expect(saveButton().disabled).toBe(true);
  });
});

describe("OrchestratorPanel — the write", () => {
  it("saves the picked profile with the project's version", async () => {
    const saved = project({
      version: 2,
      orchestrator_profile_id: codexProfile.id,
      orchestrator_profile_name: codexProfile.name,
    });
    const { requests } = mount(project(), [patchRoute(saved)]);

    fireEvent.change(await selectWithProfiles(), { target: { value: codexProfile.id } });
    // The change unlocks Save.
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());

    await waitFor(() => expect(requestsTo(requests, projectPath, "PATCH")).toHaveLength(1));
    expect(JSON.parse(requestsTo(requests, projectPath, "PATCH")[0].body!)).toEqual({
      orchestrator_profile_id: codexProfile.id,
      version: projectFixture.version,
    });
    // Done: no error, no leftover alert.
    await waitFor(() => expect(screen.queryByTestId("orchestrator-error")).toBeNull());
    expect(screen.queryByTestId("orchestrator-stale")).toBeNull();
  });

  it("choosing Off PATCHes the explicit null", async () => {
    const cleared = project({ version: 2, orchestrator_profile_id: null });
    const { requests } = mount(
      project({
        orchestrator_profile_id: claudeProfile.id,
        orchestrator_profile_name: claudeProfile.name,
      }),
      [patchRoute(cleared)],
    );

    const select = await selectWithProfiles();
    fireEvent.change(select, { target: { value: "" } });
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());

    await waitFor(() => expect(requestsTo(requests, projectPath, "PATCH")).toHaveLength(1));
    expect(JSON.parse(requestsTo(requests, projectPath, "PATCH")[0].body!)).toEqual({
      orchestrator_profile_id: null,
      version: projectFixture.version,
    });
  });

  it("a lost CAS says someone changed the project, and writes nothing further", async () => {
    const { requests } = mount(project(), [patchRoute(undefined, 409)]);

    fireEvent.change(await selectWithProfiles(), { target: { value: codexProfile.id } });
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());

    const alert = await screen.findByTestId("orchestrator-stale");
    expect(alert.textContent).toBe("Someone changed this project; reload and try again.");
    // The problem banner is reserved for the OTHER refusals.
    expect(screen.queryByTestId("orchestrator-error")).toBeNull();
    expect(requestsTo(requests, projectPath, "PATCH")).toHaveLength(1);
  });

  it("a refused profile keeps the server's problem in the banner", async () => {
    mount(project(), [
      patchRoute(
        {
          type: "https://communication.dev/errors/invalid-agent-profile",
          title: "Invalid Agent Profile",
          status: 400,
          detail:
            "orchestrator_profile_id must name an agent profile of this project's organization, or null to turn the orchestrator off.",
          code: "invalid_agent_profile",
        },
        400,
      ),
    ]);

    fireEvent.change(await selectWithProfiles(), { target: { value: codexProfile.id } });
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());

    const banner = await screen.findByTestId("orchestrator-error");
    expect(banner.textContent).toContain("Couldn't save the project orchestrator.");
    expect(screen.queryByTestId("orchestrator-stale")).toBeNull();
  });
});

describe("OrchestratorPanel — gating", () => {
  it("a non-maintainer sees the state but no select", async () => {
    mount(
      project({
        my_role: "viewer",
        orchestrator_profile_id: claudeProfile.id,
        orchestrator_profile_name: claudeProfile.name,
      }),
    );
    expect((await screen.findByTestId("orchestrator-state")).textContent).toBe(
      `Runs on ${claudeProfile.name}`,
    );
    expect(screen.queryByTestId("orchestrator-profile-select")).toBeNull();
    expect(screen.queryByTestId("orchestrator-profile-save")).toBeNull();
    expect(screen.getByTestId("orchestrator-locked").textContent).toBe(
      "Only project maintainers can change this.",
    );
  });
});
