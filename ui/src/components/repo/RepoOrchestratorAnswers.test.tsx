/**
 * "Orchestrator answers" on a repository (ADR-0095) against the fake fetch:
 * the current value rendered in the select, the change firing exactly one
 * PATCH carrying `{ orchestrator_answers: <word> }`, "Saving…" during the
 * request, the `422 invalid_orchestrator_answers` restoring the old value and
 * keeping the server's problem detail under the control, the plain read-only
 * line for a non-maintainer, and the compact (repository-row) labels.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";
import { RepoOrchestratorAnswers } from "./RepoOrchestratorAnswers";
import type { Repository } from "../../api/types";
import { mockFetch, projectFixture, requestsTo, type RouteStub } from "../../test/fakes";

const repository: Repository = {
  id: "01987b22-0002-7000-8000-abcdef012345",
  project_id: projectFixture.id,
  name: "storefront",
  git_url: "https://github.com/northwind/storefront.git",
  default_branch: "main",
  created_at: "2026-07-30T09:00:00Z",
  credential: "none",
  credential_secret_id: null,
  orchestrator_answers: "off",
};

const patchRoute = (body: unknown, status = 200): RouteStub => ({
  path: `/api/v1/projects/${projectFixture.id}/repos/${repository.id}`,
  method: "PATCH",
  status,
  body,
});

function mount(repo: Repository = repository, overrides: RouteStub[] = [], compact = false) {
  const { requests } = mockFetch(overrides);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <RepoOrchestratorAnswers
          projectId={projectFixture.id}
          repository={repo}
          canManage
          compact={compact}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

afterEach(cleanup);

describe("RepoOrchestratorAnswers — the control", () => {
  it("renders the repository's current value and the full option texts", async () => {
    mount();
    const select = (await screen.findByTestId(
      "orchestrator-answers-storefront",
    )) as HTMLSelectElement;
    expect(select.value).toBe("off");
    expect([...select.options].map((option) => option.textContent)).toEqual([
      "Off — never answers",
      "Routine — tests, builds, reads, local git",
      "All prompts",
    ]);
    // Non-compact carries the one-line help text.
    expect(
      screen.getByText("Routine never includes pushes, network access or secrets."),
    ).toBeTruthy();
  });

  it("reads a repository without the field as off", async () => {
    const { orchestrator_answers: _omitted, ...withoutField } = repository;
    mount(withoutField);
    const select = (await screen.findByTestId(
      "orchestrator-answers-storefront",
    )) as HTMLSelectElement;
    expect(select.value).toBe("off");
  });
});

describe("RepoOrchestratorAnswers — the change", () => {
  it("saves on change with exactly { orchestrator_answers: <word> }", async () => {
    const { requests } = mount(repository, [
      patchRoute({ ...repository, orchestrator_answers: "routine" }),
    ]);
    const select = (await screen.findByTestId(
      "orchestrator-answers-storefront",
    )) as HTMLSelectElement;

    fireEvent.change(select, { target: { value: "routine" } });

    await waitFor(() =>
      expect(
        requestsTo(
          requests,
          `/api/v1/projects/${projectFixture.id}/repos/${repository.id}`,
          "PATCH",
        ),
      ).toHaveLength(1),
    );
    expect(
      JSON.parse(
        requestsTo(
          requests,
          `/api/v1/projects/${projectFixture.id}/repos/${repository.id}`,
          "PATCH",
        )[0].body!,
      ),
    ).toEqual({ orchestrator_answers: "routine" });
    // Done: no "Saving…", no error.
    await waitFor(() => expect(screen.queryByTestId("orchestrator-answers-saving")).toBeNull());
    expect(screen.queryByTestId("orchestrator-answers-error")).toBeNull();
  });

  it("restores the old value and keeps the 422 detail when the server refuses", async () => {
    mount(repository, [
      patchRoute(
        {
          type: "https://communication.dev/errors/invalid_orchestrator_answers",
          title: "Invalid orchestrator answers",
          status: 422,
          detail: "invalid_orchestrator_answers: not one of off, routine, all",
        },
        422,
      ),
    ]);
    const select = (await screen.findByTestId(
      "orchestrator-answers-storefront",
    )) as HTMLSelectElement;

    fireEvent.change(select, { target: { value: "all" } });

    const error = await screen.findByTestId("orchestrator-answers-error");
    expect(error.textContent).toContain("invalid_orchestrator_answers");
    expect(error.className).toContain("text-st-failed-tag-fg");
    // The select went back to what the repository (still) says.
    expect(select.value).toBe("off");
  });
});

describe("RepoOrchestratorAnswers — gating and compact", () => {
  it("shows a plain read-only line when canManage is false", async () => {
    const { requests } = mockFetch([]);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <RepoOrchestratorAnswers
            projectId={projectFixture.id}
            repository={repository}
            canManage={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const line = await screen.findByTestId("orchestrator-answers-readonly");
    expect(line.textContent).toBe("Orchestrator answers: Off");
    expect(screen.queryByTestId("orchestrator-answers-storefront")).toBeNull();
    expect(requests).toHaveLength(0);
  });

  it("labels the word Off|Routine|All for the read-only line", async () => {
    const { requests } = mockFetch([]);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter>
          <RepoOrchestratorAnswers
            projectId={projectFixture.id}
            repository={{ ...repository, orchestrator_answers: "routine" }}
            canManage={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect((await screen.findByTestId("orchestrator-answers-readonly")).textContent).toBe(
      "Orchestrator answers: Routine",
    );
    expect(requests).toHaveLength(0);
  });

  it("hides the label visually and shortens the options in compact mode", async () => {
    mount(repository, [], true);
    const label = await screen.findByText("Orchestrator answers");
    expect(label.className).toContain("sr-only");
    const select = screen.getByTestId("orchestrator-answers-storefront") as HTMLSelectElement;
    expect([...select.options].map((option) => option.textContent)).toEqual([
      "Off",
      "Routine",
      "All",
    ]);
    // Compact drops the help text.
    expect(
      screen.queryByText("Routine never includes pushes, network access or secrets."),
    ).toBeNull();
  });
});
