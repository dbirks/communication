/**
 * "Orchestrator answers" on a repository (ADR-0095): how far the project
 * orchestrator may answer permission prompts of the repository's chats —
 * `off` (never, the default), `routine` (server-classified routine prompts
 * only: reads, edits, tests, builds, local git — never push, network or
 * secrets), or `all` (any prompt).
 *
 * A labelled Select that saves on `change` through the one
 * `PATCH /projects/{projectId}/repos/{repositoryId}` the route offers, sending
 * exactly `{ orchestrator_answers: <word> }`. "Saving…" shows while the
 * mutation runs, then nothing; a `422 invalid_orchestrator_answers` puts the
 * select back on the repository's real value and keeps the server's problem
 * detail under it — never a dressed-up saved state. Non-maintainers (`canManage`
 * false) read the plain "Orchestrator answers: Off|Routine|All" line instead.
 *
 * `compact` (the project's repository-list row) hides the label visually and
 * shortens the options to Off / Routine / All, so the control fits 390px.
 */
import { useEffect, useState, type ChangeEvent } from "react";
import { usePatchRepository } from "../../api/queries";
import { problemOf } from "../../api/client";
import type { Repository } from "../../api/types";
import { Select } from "../ds/Field";

/** One word of the ADR-0095 answer level — the column's enum, so the patch
 * body carries exactly the type the route accepts. */
type OrchestratorAnswers = NonNullable<Repository["orchestrator_answers"]>;

/** The three levels, in the picker's order: value — long option text (full
 * layout) — short option text (compact row). */
const LEVELS: Array<{ value: OrchestratorAnswers; label: string; short: string }> = [
  { value: "off", label: "Off — never answers", short: "Off" },
  { value: "routine", label: "Routine — tests, builds, reads, local git", short: "Routine" },
  { value: "all", label: "All prompts", short: "All" },
];

/** The word a repository carries; a missing or unknown value reads as the
 * column's `off` default. */
function currentAnswers(repository: Repository): OrchestratorAnswers {
  const value = repository.orchestrator_answers;
  return typeof value === "string" && LEVELS.some((level) => level.value === value)
    ? (value as OrchestratorAnswers)
    : "off";
}

export interface RepoOrchestratorAnswersProps {
  projectId: string;
  repository: Repository;
  /** Maintainer+ — the route's own gate; false renders a plain read-only line. */
  canManage: boolean;
  /** The repository-list row: sr-only label, short options, no help text. */
  compact?: boolean;
}

export function RepoOrchestratorAnswers({
  projectId,
  repository,
  canManage,
  compact = false,
}: RepoOrchestratorAnswersProps) {
  if (!canManage) return <OrchestratorAnswersReadonly repository={repository} />;
  return (
    <OrchestratorAnswersPicker projectId={projectId} repository={repository} compact={compact} />
  );
}

function OrchestratorAnswersReadonly({ repository }: { repository: Repository }) {
  const current = currentAnswers(repository);
  const short = LEVELS.find((level) => level.value === current)?.short ?? "Off";
  return (
    <span
      className="text-[12.5px] text-muted"
      data-testid="orchestrator-answers-readonly"
    >{`Orchestrator answers: ${short}`}</span>
  );
}

interface PickerProps {
  projectId: string;
  repository: Repository;
  compact: boolean;
}

function OrchestratorAnswersPicker({ projectId, repository, compact }: PickerProps) {
  const patch = usePatchRepository(projectId);
  const serverValue = currentAnswers(repository);
  const [picked, setPicked] = useState<OrchestratorAnswers>(serverValue);
  const [problem, setProblem] = useState<string | null>(null);

  // The list row is the server's truth: when a refetch replaces the
  // repository object, adopt whatever it says again (this also restores the
  // old value after a failed PATCH).
  useEffect(() => {
    setPicked(serverValue);
    setProblem(null);
  }, [repository, serverValue]);

  const selectId = `orchestrator-answers-${repository.name}`;

  function onChange(event: ChangeEvent<HTMLSelectElement>) {
    const value = event.target.value as OrchestratorAnswers;
    setPicked(value);
    setProblem(null);
    if (value === serverValue) return;
    patch.mutate(
      { repositoryId: repository.id, body: { orchestrator_answers: value } },
      {
        onError: (error) => {
          // The failed PATCH left the repository as it was: put the select
          // back on the server's truth and keep the problem detail.
          setPicked(serverValue);
          setProblem(problemOf(error).detail || problemOf(error).title);
        },
      },
    );
  }

  return (
    <div className="min-w-0 space-y-1">
      <label
        htmlFor={selectId}
        className={`block font-mono text-[10.5px] font-semibold uppercase tracking-[.04em] text-muted${compact ? " sr-only" : ""}`}
      >
        Orchestrator answers
      </label>
      <Select
        id={selectId}
        value={picked}
        disabled={patch.isPending}
        onChange={onChange}
        className="font-ui"
        data-testid={`orchestrator-answers-${repository.name}`}
      >
        {LEVELS.map((level) => (
          <option key={level.value} value={level.value}>
            {compact ? level.short : level.label}
          </option>
        ))}
      </Select>
      {patch.isPending ? (
        <p className="text-[12.5px] text-muted" data-testid="orchestrator-answers-saving">
          Saving…
        </p>
      ) : null}
      {problem ? (
        <p
          role="alert"
          className="text-[12.5px] text-st-failed-tag-fg"
          data-testid="orchestrator-answers-error"
        >
          {problem}
        </p>
      ) : null}
      {compact ? null : (
        <p className="text-[12.5px] text-muted">
          Routine never includes pushes, network access or secrets.
        </p>
      )}
    </div>
  );
}
