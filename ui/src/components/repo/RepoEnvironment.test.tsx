/**
 * "Environment override" on a repository (ADR-0093) against the fake fetch:
 * the seven honest state labels of the row under the git URL, the
 * maintainer-only `change` dialog, the single PATCH carrying exactly
 * `{ environment_override: <word> }`, the disabled Save when nothing changed,
 * the `400 invalid_environment_override` kept on screen, and Escape closing.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";
import { RepoEnvironment } from "./RepoEnvironment";
import type { Project, Repository } from "../../api/types";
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
  environment_override: "auto",
};

const patchRoute = (body: unknown, status = 200): RouteStub => ({
  path: `/api/v1/projects/${projectFixture.id}/repos/${repository.id}`,
  method: "PATCH",
  status,
  body,
});

function mount(
  project: Project = projectFixture,
  repo: Repository = repository,
  overrides: RouteStub[] = [],
) {
  const { requests } = mockFetch(overrides);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <RepoEnvironment project={project} repository={repo} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

afterEach(cleanup);

describe("RepoEnvironment — the line under the git URL", () => {
  it.each([
    ["auto", "auto (detect)"],
    ["none", "none (base image)"],
    ["mise", "mise.toml"],
    ["tool-versions", ".tool-versions (via mise)"],
    ["flake", "flake.nix"],
    ["devbox", "devbox.json"],
    ["devenv", "devenv.nix"],
  ] as const)("says %s as %s", async (value, label) => {
    mount(projectFixture, { ...repository, environment_override: value });
    expect((await screen.findByTestId("repo-environment-state")).textContent).toBe(
      `environment · ${label}`,
    );
  });

  it("reads a repository without the field as auto (detect)", async () => {
    const { environment_override: _omitted, ...withoutField } = repository;
    mount(projectFixture, withoutField);
    expect((await screen.findByTestId("repo-environment-state")).textContent).toBe(
      "environment · auto (detect)",
    );
  });

  it("keeps `change` from a viewer", async () => {
    mount({ ...projectFixture, my_role: "viewer" });
    await screen.findByTestId("repo-environment-state");
    expect(screen.queryByTestId("repo-environment-change")).toBeNull();
  });
});

describe("RepoEnvironment — the change dialog", () => {
  it("offers the closed vocabulary in order and patches the picked word", async () => {
    const { requests } = mount(projectFixture, repository, [
      patchRoute({ ...repository, environment_override: "flake" }),
    ]);

    fireEvent.click(await screen.findByTestId("repo-environment-change"));
    const select = (await screen.findByTestId("environment-select")) as HTMLSelectElement;
    expect([...select.options].map((option) => option.textContent)).toEqual([
      "Auto — detect from the repository",
      "None — base image only",
      "mise (mise.toml)",
      ".tool-versions (via mise)",
      "Nix flake (flake.nix devShell)",
      "devbox (devbox.json)",
      "devenv (devenv.nix)",
    ]);
    expect(select.value).toBe("auto");

    fireEvent.change(select, { target: { value: "flake" } });
    fireEvent.click(screen.getByTestId("environment-save"));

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
    ).toEqual({ environment_override: "flake" });
    await waitFor(() => expect(screen.queryByTestId("environment-dialog")).toBeNull());
  });

  it("disables Save when the picked value equals the current one", async () => {
    mount(projectFixture, repository);
    fireEvent.click(await screen.findByTestId("repo-environment-change"));
    const select = (await screen.findByTestId("environment-select")) as HTMLSelectElement;
    expect((screen.getByTestId("environment-save") as HTMLButtonElement).disabled).toBe(true);
    // Pick the current value back: still nothing to change.
    fireEvent.change(select, { target: { value: "none" } });
    expect((screen.getByTestId("environment-save") as HTMLButtonElement).disabled).toBe(false);
    fireEvent.change(select, { target: { value: "auto" } });
    const save = screen.getByTestId("environment-save") as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    expect(save.title).toBe("nothing to change — the repository already says this");
  });

  it("keeps the server's 400 invalid_environment_override on screen", async () => {
    mount(projectFixture, repository, [
      patchRoute(
        {
          type: "https://communication.dev/errors/invalid_environment_override",
          title: "Invalid environment override",
          status: 400,
          detail: "invalid_environment_override: not one of the closed vocabulary's words",
        },
        400,
      ),
    ]);

    fireEvent.click(await screen.findByTestId("repo-environment-change"));
    const select = (await screen.findByTestId("environment-select")) as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "flake" } });
    fireEvent.click(screen.getByTestId("environment-save"));

    const error = await screen.findByTestId("environment-error");
    expect(error.textContent).toContain("invalid_environment_override");
    expect(screen.getByTestId("environment-dialog")).toBeTruthy();
  });

  it("closes on Escape", async () => {
    mount();
    fireEvent.click(await screen.findByTestId("repo-environment-change"));
    await screen.findByTestId("environment-select");
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.queryByTestId("environment-dialog")).toBeNull());
  });
});
