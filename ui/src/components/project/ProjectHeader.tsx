/**
 * The project page's header band (Projects Review design 1b) — the shared page
 * pattern's white band: H1 22/28, a 13.5px muted subtitle, the actions on the
 * right at 30px, and the section tabs sitting on the band's bottom border.
 *
 * The two verbs are the two ways into a project's work: `New thread` opens the
 * shared thread dialog with the project fixed (the same dialog the Threads page
 * and the shell's New menu open), and `Start run` goes to the Runs tab, where
 * the run form reads its fields off the pinned revision. Both live only for a
 * contributor or maintainer — a viewer cannot start either.
 *
 * Finding 09 added the project's two configure actions to the same row. They
 * used to live behind a "⋯" on the sidebar's project row that was painted only
 * on hover or focus — invisible on touch, invisible in the rail — and whose
 * "Add repository" item navigated to the overview instead of opening the form.
 * `+ Repository` now opens `AddRepositoryDialog` here, in place (a maintainer's
 * write, so it appears for a maintainer only), and `Settings` is a plain link to
 * the section that holds the project's configuration, Members included.
 */
import { useState } from "react";
import { Link } from "react-router";
import { useAttentionForProject } from "../../lib/attention";
import { useConversations } from "../../api/queries";
import { useAssignments } from "../../api/pipelines";
import type { Project } from "../../api/types";
import { routes } from "../../lib/routes";
import { Button, VARIANT_CLASS } from "../ds/Button";
import { AddRepositoryDialog } from "./AddRepositoryDialog";
import { ProjectTabs, type ProjectTabFlags, type ProjectTabKey } from "./ProjectTabs";
import { PROJECT_PAGE_PAD } from "./ProjectPageShell";

export interface ProjectHeaderProps {
  project: Project;
  active: ProjectTabKey | null;
  /** Opens the shared "New thread" dialog (its state lives in the page). */
  onNewThread: () => void;
}

export function ProjectHeader({ project, active, onNewThread }: ProjectHeaderProps) {
  const canStartWork = project.my_role === "maintainer" || project.my_role === "contributor";
  // The tab counts are three reads the page already makes: the attention fan
  // (approvals + runs + conversations), the thread list and the assignments.
  // Reading them here — in the component that mounts beside the panels, after
  // the project itself has arrived — is what keeps them ONE request each:
  // TanStack dedupes the shared keys within a commit, and every number in the
  // tab row is then the same number the section below prints.
  const attention = useAttentionForProject(project);
  const conversations = useConversations(project.id);
  const assignments = useAssignments(project.id);
  // `+ Repository` is the project's one write with a tighter door than the two
  // verbs: the server's `POST /projects/{id}/repos` asks for a maintainer, so
  // the button asks for one too rather than offering a form that will refuse.
  const canAddRepository = project.my_role === "maintainer";
  const [addingRepository, setAddingRepository] = useState(false);
  const flags: ProjectTabFlags = {
    needsYou: attention.pending ? null : attention.decisions.length + attention.stalled.length,
    // The orchestrator is pinned, not listed: it does not count as a thread.
    threads: conversations.data
      ? conversations.data.items.filter((c) => c.kind !== "orchestrator").length
      : null,
    workflows: assignments.data ? assignments.data.assignments.length : null,
  };
  return (
    <header
      className={`flex flex-col gap-[14px] border-b border-line-strong bg-surface ${PROJECT_PAGE_PAD}`}
      data-testid="project-header"
    >
      <div className="flex flex-col gap-[12px] md:flex-row md:items-start md:gap-[16px]">
        <div className="flex min-w-0 flex-1 flex-col gap-[4px]">
          <h1
            id="project-heading"
            data-testid="project-name"
            className="text-[22px] leading-[28px] font-semibold"
          >
            {project.name}
          </h1>
          {project.description ? (
            <p className="max-w-[70ch] text-[13.5px] text-muted">{project.description}</p>
          ) : (
            <p
              className="max-w-[70ch] text-[13.5px] text-faint"
              data-testid="project-no-description"
            >
              No description.
            </p>
          )}
        </div>
        {canStartWork ? (
          <div className="flex shrink-0 flex-wrap items-center gap-[8px]">
            <Button
              variant="secondary"
              onClick={onNewThread}
              data-testid="project-new-conversation"
            >
              New thread
            </Button>
            {/* The run form lives on the Runs tab (`NewRunForm`) and has ONE
                door: this verb navigates there with `?new=1`, which opens the
                form over the list. The panel used to carry its own "New run"
                button beside this link — the review named the duplicate. */}
            <Link
              to={`${routes.projectTab(project.id, "runs")}?new=1`}
              className={`ds-btn ${VARIANT_CLASS.primary} inline-flex h-[30px] items-center rounded-[4px] px-[13px]`}
              data-testid="project-start-run"
            >
              Start run
            </Link>
            {/* Finding 09: the two configure actions, in the header the sidebar
                "⋯" never reached. */}
            {canAddRepository ? (
              <Button
                variant="secondary"
                onClick={() => setAddingRepository(true)}
                data-testid="project-add-repository"
              >
                + Repository
              </Button>
            ) : null}
            <Link
              to={routes.projectTab(project.id, "settings")}
              className={`ds-btn ${VARIANT_CLASS.secondary} inline-flex h-[30px] items-center rounded-[4px] px-[13px]`}
              data-testid="project-settings-link"
            >
              Settings
            </Link>
          </div>
        ) : (
          <>
            <p
              className="shrink-0 font-mono text-[10.5px] text-faint"
              data-testid="project-role-hint"
            >
              role: {project.my_role} — read-only
            </p>
            {/* A viewer cannot start work, but the project's own configuration
                is still a page they may read — Settings is the way there. */}
            <Link
              to={routes.projectTab(project.id, "settings")}
              className={`ds-btn ${VARIANT_CLASS.secondary} inline-flex h-[30px] items-center rounded-[4px] px-[13px]`}
              data-testid="project-settings-link"
            >
              Settings
            </Link>
          </>
        )}
      </div>
      <ProjectTabs projectId={project.id} active={active} flags={flags} />
      {addingRepository ? (
        <AddRepositoryDialog
          open
          onClose={() => setAddingRepository(false)}
          projectId={project.id}
        />
      ) : null}
    </header>
  );
}
