/**
 * REPOSITORIES (Projects Review design 1b), the right column's first panel: one
 * block per repository — name (to the repository page), what is live in it, the
 * remote and default branch, and how many workflows run here.
 *
 * `+ add` opens the project's existing add-repository form in a dialog (the
 * same three fields, the same `POST /projects/{id}/repos`, the same `409`/`422`
 * refusals shown inline) so the list stays a list. On a `communication local`
 * server a second verb appears beside it — `+ folder`, ADR-0096 § 3 — because on
 * that one deployment a project's sources include directories of the machine the
 * server is running on, bound in place rather than cloned.
 *
 * Honesty rules:
 * - The live flag counts this repository's *live* workspaces (`preparing` /
 *   `ready`), which is the only per-repository liveness any read serves.
 * - The workflow count is the assignments that run in this repository — a
 *   project-wide pin (ADR-0060's null `repository_id`) covers every repository
 *   of the project, so it counts here too.
 * - **Open issues are counted from GitHub, per row, only where that is
 *   honest** (ADR-0065): a GitHub-hosted remote (`isGitHubRepository`, so no
 *   request is ever made that could only answer `422`) reads the repository
 *   page's own issues route — the same query key, so the two screens share one
 *   cache entry. The route returns at most 50 rows with no total, so a full
 *   page reads `50+ open issues`, none reads `no open issues`, and a refusal
 *   or a non-GitHub remote prints nothing at all.
 */
import { useState } from "react";
import { Link } from "react-router";
import { useRepositories } from "../../api/queries";
import { useAssignments } from "../../api/pipelines";
import { isGitHubRepository, useRepoIssues } from "../../api/issues";
import type { Project, Repository } from "../../api/types";
import { Button } from "../ds/Button";
import { Panel } from "../ds/Panel";
import { ProblemBanner, Spinner } from "../Feedback";
import { routes } from "../../lib/routes";
import { AddRepositoryDialog } from "./AddRepositoryDialog";
import { AddFolderDialog } from "./AddFolderDialog";
import { useAuthProviders } from "../../lib/authProviders";
import { gitRemote } from "./gitRemote";
import { useProjectRepoIndex } from "./useProjectRepoIndex";

export interface RepositoriesProps {
  project: Project;
}

/** The issues route's page cap (`per_page=50`, api/openapi.yaml
 * GitHubIssueList): a full page is “at least this many”, never a total. */
const GITHUB_ISSUES_PAGE_CAP = 50;

/** The row's count in words: `no open issues` at 0, `50+ open issues` when
 * the route answered its 50-row cap, `N open issues` otherwise. */
export function openIssuesText(count: number): string {
  if (count === 0) return "no open issues";
  if (count >= GITHUB_ISSUES_PAGE_CAP) return `${GITHUB_ISSUES_PAGE_CAP}+ open issues`;
  return `${count} open issues`;
}

/** One repository row's open-issue count (ADR-0065 UI half): the repository
 * page's own `useRepoIssues` read, same query key, so opening the repository
 * page after this one reuses the cached answer instead of spending the
 * anonymous GitHub budget twice. Non-GitHub remotes never ask (the read is
 * disabled); a refusal or an answer still in flight prints nothing. */
function RepoIssueCount({ projectId, repo }: { projectId: string; repo: Repository }) {
  const githubHosted = isGitHubRepository(repo.git_url);
  const issues = useRepoIssues(projectId, repo.id, "", githubHosted);
  const list = issues.data;
  if (!githubHosted || issues.error || !list) return null;
  return (
    <>
      {" · "}
      <span
        title="open issues read from GitHub — the route answers at most 50, newest first"
        data-testid={`repo-issues-${repo.name}`}
      >
        {openIssuesText(list.items.length)}
      </span>
    </>
  );
}

/** ADR-0096 § 3's tag on a row that is a directory of this machine rather than a
 * remote. Flat, mono, no shadow (CONTRACT.md: tags are flat, focus ring only). */
export function FolderTag({ name }: { name: string }) {
  return (
    <span
      className="shrink-0 rounded-[3px] border border-line-strong px-[4px] py-[1px] font-mono text-[9.5px] font-semibold uppercase tracking-[.06em] text-muted"
      title="a folder of this machine, bound in place — never cloned, never uploaded"
      data-testid={`repo-folder-tag-${name}`}
    >
      Folder
    </span>
  );
}

/** `isLocalFolder` reads the kind the way the schema says to: a server that
 * answers `git` and a server that answers nothing (every deployment before
 * ADR-0096 § 3, and every emulator fixture written against them) are the same
 * thing — a remote. Only the stated `local_folder` is a folder. */
export function isLocalFolder(repo: Repository): boolean {
  return repo.kind === "local_folder";
}

/** The folder's real path, as the read carried it — never re-derived here from
 * `git_url`, whose `file:///` form is one server's storage detail (see
 * `Repository.path` in api/openapi.yaml). */
export function folderPath(repo: Repository): string | null {
  return isLocalFolder(repo) ? (repo.path ?? null) : null;
}

/** What the folder was recorded as, in the reader's words. ADR-0096 § 3.4 requires
 * the plain case to be told rather than guessed, so `none` is the sentence with
 * teeth and `git` says what a person would otherwise assume. Null until the read
 * answers or on a server too old to carry the member: then nothing prints, which is
 * the same rule the issue count follows. */
export function folderVcsText(repo: Repository): string | null {
  if (!isLocalFolder(repo)) return null;
  if (repo.local_vcs === "none") return "no checkpoint, no rollback";
  if (repo.local_vcs === "git") return "a git working copy";
  return null;
}

export function Repositories({ project }: RepositoriesProps) {
  const repos = useRepositories(project.id);
  const assignments = useAssignments(project.id);
  const workspaces = useProjectRepoIndex(project.id);
  // ADR-0096 L-D4's shared read, the one definition both the sign-in page and
  // Home's first-run card use: `local: true` is a `communication local` replica,
  // and it is the only answer on which a folder can be added at all. A failed read
  // leaves this false, which is the shape that asks nothing of the server.
  const local = useAuthProviders().data?.local === true;
  const [adding, setAdding] = useState(false);
  const [addingFolder, setAddingFolder] = useState(false);
  const isMaintainer = project.my_role === "maintainer";
  const items = repos.data?.items ?? [];
  const assigned = assignments.data?.assignments ?? [];

  return (
    <Panel
      id="repos"
      title={repos.data ? `REPOSITORIES · ${items.length}` : "REPOSITORIES"}
      headingId="repos-heading"
      headingLevel={2}
      meta={
        isMaintainer ? (
          // One line at any width (pass-2 review, 390): below 560px the
          // shell's phone floor (tokens.css `APP-SHELL-PHONE`) makes every
          // `main button` 44px tall, and this bar grew to twice its siblings
          // (53px against 24px). The opener stays a real button — the wrapper
          // holds the bar's line box and clips the floor's growth, so the
          // visible, tappable `+ add` sits in the bar exactly like the
          // sibling panels' header links, and the form it opens carries the
          // 44px targets where the reader actually aims.
          <span className="flex h-[14px] items-center gap-[10px] overflow-hidden min-[560px]:h-auto min-[560px]:overflow-visible">
            <button
              type="button"
              onClick={() => setAdding(true)}
              className="font-mono text-[10.5px] normal-case text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
              data-testid="repo-add-toggle"
            >
              + add
            </button>
            {/* ADR-0096 § 3: binding a folder is a local-profile act, so a team
                deployment draws no such verb — the route refuses the kind there
                either way (`422 local_folder_refused`), and a control that could
                only ever fail is not an affordance. */}
            {local ? (
              <button
                type="button"
                onClick={() => setAddingFolder(true)}
                className="font-mono text-[10.5px] normal-case text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
                data-testid="repo-add-folder-toggle"
              >
                + folder
              </button>
            ) : null}
          </span>
        ) : undefined
      }
    >
      <div className="bg-surface">
        {repos.isPending ? (
          <div className="p-[10px]">
            <Spinner label="Loading repositories" />
          </div>
        ) : null}
        {repos.error ? (
          <div className="p-[10px]">
            <ProblemBanner
              error={repos.error}
              fallback="Repositories could not be loaded."
              subject="this project's repositories"
              retry={{
                onClick: () => void repos.refetch(),
                pending: repos.isFetching,
                testid: "repo-list-retry",
              }}
            />
          </div>
        ) : null}
        {repos.data ? (
          items.length === 0 ? (
            <div className="space-y-[6px] p-[10px]">
              <p className="text-[12.5px] text-muted" data-testid="repo-list-empty">
                No repositories yet — without one this project has nothing to run against.
              </p>
              {isMaintainer ? (
                <span className="flex flex-wrap items-center gap-[8px]">
                  <Button
                    variant="secondary"
                    compact
                    onClick={() => setAdding(true)}
                    data-testid="repo-add-empty"
                  >
                    Add a repository
                  </Button>
                  {local ? (
                    <Button
                      variant="secondary"
                      compact
                      onClick={() => setAddingFolder(true)}
                      data-testid="repo-add-folder-empty"
                    >
                      Add folder
                    </Button>
                  ) : null}
                </span>
              ) : (
                <p className="text-[12.5px] text-muted">
                  Only project maintainers can add repositories.
                </p>
              )}
            </div>
          ) : (
            <ul className="divide-y divide-line-soft" data-testid="repo-list">
              {items.map((repo) => {
                const live = workspaces.liveCountByRepository.get(repo.id) ?? 0;
                const workflows = assigned.filter(
                  (pin) => pin.repository_id === repo.id || pin.repository_id == null,
                ).length;
                return (
                  <li key={repo.id} data-testid={`repo-row-${repo.name}`}>
                    <div className="space-y-[3px] px-[12px] py-[10px]">
                      <div className="flex items-baseline gap-[8px]">
                        <Link
                          to={routes.repository(project.id, repo.name)}
                          className="min-w-0 truncate text-[13px] font-semibold text-ink hover:underline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
                        >
                          {repo.name}
                        </Link>
                        {isLocalFolder(repo) ? <FolderTag name={repo.name} /> : null}
                        {workspaces.pending ? null : live > 0 ? (
                          <span
                            className="ml-auto shrink-0 font-mono text-[10.5px] font-semibold text-st-running-tag-fg"
                            title={`${live} live workspace${live === 1 ? "" : "s"} in this repository`}
                            data-testid={`repo-live-${repo.name}`}
                          >
                            <span aria-hidden="true">● </span>
                            {live}
                            <span className="sr-only"> live workspace{live === 1 ? "" : "s"}</span>
                          </span>
                        ) : (
                          <span
                            className="ml-auto shrink-0 font-mono text-[10.5px] text-faint"
                            data-testid={`repo-live-${repo.name}`}
                          >
                            idle
                          </span>
                        )}
                      </div>
                      {isLocalFolder(repo) ? (
                        <p
                          className="break-all font-mono text-[10.5px] text-muted"
                          data-testid={`repo-path-${repo.name}`}
                        >
                          {/* A folder has no remote and no branch to name — the
                              checkout state is the person's own working copy
                              (ADR-0096 § 3.2), so the honest line is where the
                              directory is, in full, and what it was recorded as. */}
                          <span aria-hidden="true">{folderPath(repo) ?? repo.git_url}</span>
                          <span className="sr-only">{`folder ${folderPath(repo) ?? repo.git_url}`}</span>
                          {folderVcsText(repo) ? (
                            <span
                              className="text-faint"
                              aria-hidden="true"
                              data-testid={`repo-folder-vcs-${repo.name}`}
                            >
                              {" · "}
                              {folderVcsText(repo)}
                            </span>
                          ) : null}
                        </p>
                      ) : (
                        <p className="break-all font-mono text-[10.5px] text-muted">
                          {/* The visible line is the remote a person recognises;
                              the whole URL stays in the accessible text, which is
                              what an operator comparing checkouts needs. */}
                          <span aria-hidden="true">
                            {gitRemote(repo.git_url)} · {repo.default_branch}
                          </span>
                          <span className="sr-only">{`remote ${repo.git_url} · ${repo.default_branch}`}</span>
                        </p>
                      )}
                      <p className="text-[12px] text-ink-2">
                        {assignments.data
                          ? `${workflows} workflow${workflows === 1 ? "" : "s"}`
                          : "reading workflows…"}
                        <RepoIssueCount projectId={project.id} repo={repo} />
                      </p>
                    </div>
                  </li>
                );
              })}
            </ul>
          )
        ) : null}
      </div>
      <AddRepositoryDialog open={adding} onClose={() => setAdding(false)} projectId={project.id} />
      <AddFolderDialog
        open={addingFolder}
        onClose={() => setAddingFolder(false)}
        projectId={project.id}
      />
    </Panel>
  );
}
