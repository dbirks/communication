/**
 * REPOSITORIES with ADR-0096 § 3 in it: what a bound folder looks like in the list,
 * and the one verb that can create one.
 *
 * The three things under test are the three claims the panel makes:
 *  - `+ folder` exists on a `communication local` replica and nowhere else (a
 *    control that could only ever answer `422 local_folder_refused` is not an
 *    affordance, and a team deployment must never be led to think it can bind a
 *    directory of somebody else's server);
 *  - the form posts a path and the one execution policy, never a file picker, and
 *    prints the server's own refusal when the path is not bindable — the reason
 *    lives on the server because only the server can stat it;
 *  - a folder row says Folder and shows the path, and a git row is left exactly as
 *    it was, remote and branch and all.
 */
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";
import { Repositories, folderPath, folderVcsText, isLocalFolder } from "./Repositories";
import { mockFetch, projectFixture, requestsTo, type RouteStub } from "../../test/fakes";
import type { Repository } from "../../api/types";

const projectPath = `/api/v1/projects/${projectFixture.id}`;
const reposPath = `${projectPath}/repos`;

const localProviders: RouteStub = { path: "/auth/providers", body: { providers: [], local: true } };
const emptyList: RouteStub = { path: reposPath, body: { items: [] } };
const noAssignments: RouteStub = { path: `${projectPath}/assignments`, body: { assignments: [] } };
const noWorkspaces: RouteStub = { path: `${projectPath}/workspaces`, body: { workspaces: [] } };

function gitRepo(overrides: Partial<Repository> = {}): Repository {
  return {
    id: "01987a80-0000-7000-8000-abcdef012345",
    project_id: projectFixture.id,
    name: "backend",
    git_url: "https://github.com/example/backend.git",
    default_branch: "main",
    created_at: "2026-10-14T18:00:00Z",
    credential: "none",
    credential_secret_id: null,
    environment_override: "auto",
    orchestrator_answers: "off",
    kind: "git",
    path: null,
    local_vcs: null,
    execution_policy: null,
    ...overrides,
  };
}

function folderRepo(overrides: Partial<Repository> = {}): Repository {
  return gitRepo({
    id: "01987a81-0000-7000-8000-abcdef012346",
    name: "app",
    git_url: "file:///home/you/code/my app",
    kind: "local_folder",
    path: "/home/you/code/my app",
    local_vcs: "git",
    execution_policy: "os_user",
    ...overrides,
  });
}

/**
 * `routes` come FIRST: the mock answers the first stub that matches, so a test's own
 * stub always wins over the defaults below — which is what makes the team-mode case
 * (a `/auth/providers` that answers a bare array) and the POST refusals testable
 * without the local-mode default replying first.
 */
function mount(routes: RouteStub[], repo?: Repository) {
  const { requests } = mockFetch([
    ...routes,
    repo ? { path: reposPath, body: { items: [repo] } } : emptyList,
    noAssignments,
    noWorkspaces,
    localProviders,
  ]);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <Repositories project={projectFixture} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { requests };
}

afterEach(cleanup);

describe("Repositories — the folder verb follows the deployment", () => {
  it("offers + folder on a communication local server", async () => {
    mount([]);
    expect(await screen.findByTestId("repo-add-folder-toggle")).toBeTruthy();
    // The git verb is still there: the folder kind is an addition to this panel,
    // not a replacement for it.
    expect(screen.getByTestId("repo-add-toggle")).toBeTruthy();
  });

  it("offers no folder verb at all on a team server", async () => {
    mount([{ path: "/auth/providers", body: [] }]);
    await screen.findByTestId("repo-add-toggle");
    expect(screen.queryByTestId("repo-add-folder-toggle")).toBeNull();
    expect(screen.queryByTestId("repo-add-folder-empty")).toBeNull();
  });

  it("offers it in the empty state too, where it is the only honest action", async () => {
    mount([]);
    expect(await screen.findByTestId("repo-add-folder-empty")).toBeTruthy();
  });
});

describe("AddFolderDialog — a path, a policy, and the server's own words", () => {
  it("posts the path with the one execution policy, and no file picker exists", async () => {
    const created = folderRepo();
    const { requests } = mount([
      { path: reposPath, method: "POST", status: 201, body: created },
      { path: reposPath, body: { items: [created] } },
    ]);

    fireEvent.click(await screen.findByTestId("repo-add-folder-toggle"));
    const dialog = await screen.findByTestId("add-folder-dialog");

    // Never a file input (ADR-0096 § 3: the product does not upload folder
    // contents), and never a branch or URL field: a folder has no remote.
    expect(dialog.querySelector('input[type="file"]')).toBeNull();
    const inputs = [...dialog.querySelectorAll("input")];
    expect(inputs).toHaveLength(2);
    expect(inputs.some((i) => i.getAttribute("list") || i.placeholder.includes("github"))).toBe(
      false,
    );

    fireEvent.change(within(dialog).getByTestId("folder-path"), {
      target: { value: "/home/you/code/my app" },
    });
    fireEvent.click(within(dialog).getByTestId("folder-submit"));

    await waitFor(() => expect(requestsTo(requests, reposPath, "POST")).toHaveLength(1));
    expect(JSON.parse(requestsTo(requests, reposPath, "POST")[0].body ?? "{}")).toEqual({
      kind: "local_folder",
      path: "/home/you/code/my app",
      execution_policy: "os_user",
    });
    await waitFor(() => expect(screen.queryByTestId("add-folder-dialog")).toBeNull());
  });

  it("keeps the submit inert until there is a path to send", async () => {
    mount([]);
    fireEvent.click(await screen.findByTestId("repo-add-folder-toggle"));
    const dialog = await screen.findByTestId("add-folder-dialog");
    expect((within(dialog).getByTestId("folder-submit") as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(within(dialog).getByTestId("folder-path"), { target: { value: "   " } });
    expect((within(dialog).getByTestId("folder-submit") as HTMLButtonElement).disabled).toBe(true);
  });

  it("prints the server's refusal inline, in the server's words", async () => {
    mount([
      {
        path: reposPath,
        method: "POST",
        status: 422,
        body: {
          type: "https://communication.dev/errors/folder_is_home",
          title: "Folder Not Bindable",
          status: 422,
          detail: "a bound folder may not be your home directory (/home/you)",
          code: "folder_is_home",
        },
      },
    ]);
    fireEvent.click(await screen.findByTestId("repo-add-folder-toggle"));
    const dialog = await screen.findByTestId("add-folder-dialog");
    fireEvent.change(within(dialog).getByTestId("folder-path"), { target: { value: "/home/you" } });
    fireEvent.click(within(dialog).getByTestId("folder-submit"));

    const error = await screen.findByTestId("folder-add-error");
    // The form keeps the fields and quotes the reason: "Folder Not Bindable: …home
    // directory…" is the sentence that tells the person which directory to name
    // instead.
    expect(error.textContent).toContain("a bound folder may not be your home directory");
    expect(screen.getByTestId("add-folder-dialog")).toBeTruthy();
    expect(
      within(screen.getByTestId("add-folder-dialog"))
        .getByTestId("folder-path")
        .getAttribute("value"),
    ).toBe("/home/you");
  });

  it("names the folder rule, not a name clash, on a 409", async () => {
    mount([
      {
        path: reposPath,
        method: "POST",
        status: 409,
        body: {
          type: "https://communication.dev/errors/conflict",
          title: "Conflict",
          status: 409,
          detail: "This project already binds that folder.",
        },
      },
    ]);
    fireEvent.click(await screen.findByTestId("repo-add-folder-toggle"));
    const dialog = await screen.findByTestId("add-folder-dialog");
    fireEvent.change(within(dialog).getByTestId("folder-path"), {
      target: { value: "/home/you/code/app" },
    });
    fireEvent.click(within(dialog).getByTestId("folder-submit"));

    expect(await screen.findByTestId("folder-add-conflict")).toBeTruthy();
  });

  it("states what binding a folder means, in the same breath as the field", async () => {
    mount([]);
    fireEvent.click(await screen.findByTestId("repo-add-folder-toggle"));
    const dialog = await screen.findByTestId("add-folder-dialog");
    const policy = within(dialog).getByTestId("folder-policy-line").textContent ?? "";
    // ADR-0096 § 2.1's label and § 3.4's consequence, both present, so the person
    // opts in knowing which of the two kinds of folder they are describing.
    expect(policy).toContain("Runs as your OS user");
    expect(policy).toContain("no checkpoint and no rollback");
    const intro = dialog.textContent ?? "";
    expect(intro).toContain("nothing is uploaded");
    expect(intro).toContain("clean");
  });
});

describe("a bound folder row", () => {
  it("is tagged Folder and shows the real path in mono", async () => {
    mount([], folderRepo());
    const row = await screen.findByTestId("repo-row-app");
    expect(within(row).getByTestId("repo-folder-tag-app").textContent).toBe("Folder");

    const pathLine = within(row).getByTestId("repo-path-app");
    // The visible line is the path in full — the one string a person needs to point
    // their agent at — plus what the folder was recorded as. The word `folder` is in
    // the sr-only text, not painted over the path (the row is already tagged).
    expect(pathLine.textContent).toContain("/home/you/code/my app");
    expect(pathLine.textContent).toContain(" · a git working copy");
    // The accessible text says which kind of row it is, not just where it is.
    expect(pathLine.textContent).toContain("folder /home/you/code/my app");
    // The recorded vcs answer is shown: this one has a .git, so the checkpoint story
    // is git's and the row says so (ADR-0096 § 3.4).
    expect(within(row).getByTestId("repo-folder-vcs-app").textContent).toContain(
      "a git working copy",
    );
  });

  it("says plainly when the folder has no version control", async () => {
    mount([], folderRepo({ local_vcs: "none" }));
    const row = await screen.findByTestId("repo-row-app");
    expect(within(row).getByTestId("repo-folder-vcs-app").textContent).toContain(
      "no checkpoint, no rollback",
    );
  });

  it("leaves a git repository exactly as it was", async () => {
    mount([], gitRepo());
    const row = await screen.findByTestId("repo-row-backend");
    expect(within(row).queryByTestId("repo-folder-tag-backend")).toBeNull();
    expect(within(row).queryByTestId("repo-path-backend")).toBeNull();
    // The remote line is untouched, branch and all.
    expect(row.textContent).toContain("github.com/example/backend");
    expect(row.textContent).toContain("main");
  });
});

describe("the row helpers read the schema's defaults", () => {
  it("treats a missing kind as git, which is what the column default says", () => {
    const before0096 = { ...gitRepo(), kind: undefined } as unknown as Repository;
    expect(isLocalFolder(before0096)).toBe(false);
    expect(folderPath(before0096)).toBeNull();
    expect(folderVcsText(before0096)).toBeNull();
  });

  it("shows no vcs sentence when the read carried no answer", () => {
    const repo = folderRepo({ local_vcs: null });
    expect(isLocalFolder(repo)).toBe(true);
    expect(folderVcsText(repo)).toBeNull();
    // And no path line content either when the server sent a folder without one —
    // the row then falls back to printing git_url, which is a path in a wrapper.
    expect(folderPath({ ...repo, path: null })).toBeNull();
  });
});
