/**
 * The ADR-0095 orchestrator setting on a project: which agent profile runs the
 * project-level orchestrator session, or none. `Project.orchestrator_profile_id`
 * (null = no orchestrator) with `orchestrator_profile_name` joined at read time,
 * so the state line prints the name the id actually points at — never a name
 * picked out of the profile list for an id the project does not carry.
 *
 * The write is the project's optimistic PATCH, exactly like the ADR-0072 mail
 * switch below it on the same page: the body names `orchestrator_profile_id`
 * (the explicit `null` that turns the orchestrator off counts as naming it)
 * plus the `version` the read returned. A stale version answers `409` and wrote
 * nothing, so it says so and the project is read again rather than overwritten;
 * a profile outside the project's organization answers `400 invalid_agent_profile`
 * and keeps its problem document in the banner — never a dressed-up saved state.
 *
 * Editing is `my_role === "maintainer"`, the same gate the mail switch and the
 * default-agent line use; everyone else reads the state line and who may move
 * it. A pending pick is only ever shown in the select and on the button — the
 * state line stays the server's fact until the PATCH answers.
 */
import { useEffect, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ApiError, apiFetch } from "../../api/client";
import { queryKeys, useAgentProfiles } from "../../api/queries";
import type { AgentProfile, Project, ProjectList } from "../../api/types";
import { ProblemBanner } from "../Feedback";
import { Button } from "../ds/Button";
import { Select, labelClass } from "../ds/Field";

/** `PATCH /api/v1/projects/{projectId}` body for the orchestrator alone
 * (ADR-0095): the profile id, or `null` to turn it off, plus the version the
 * write compares against. */
export interface OrchestratorProfilePatch {
  orchestrator_profile_id: string | null;
  version: number;
}

/** The one sentence for a lost CAS: the server wrote nothing and the version in
 * hand is not the one to retry with, so the reader reloads. */
export const ORCHESTRATOR_CAS_SENTENCE = "Someone changed this project; reload and try again.";

/**
 * `PATCH /api/v1/projects/{projectId}` with `orchestrator_profile_id`. Written
 * here rather than in `api/queries.ts` because this is the only surface that
 * moves it; the client calls are the ones every project PATCH in queries.ts
 * makes (optimistic CAS, fresh project into the cache, refetch on a lost CAS).
 */
function useSetProjectOrchestrator(projectId: string) {
  const queryClient = useQueryClient();
  return useMutation<Project, Error, OrchestratorProfilePatch>({
    mutationFn: (body) =>
      apiFetch<Project>(`/api/v1/projects/${projectId}`, { method: "PATCH", json: body }),
    onSuccess: async (fresh) => {
      queryClient.setQueryData(queryKeys.project(fresh.id), fresh);
      // The chat list reads projects from the list cache (OrchestratorPin).
      const list = queryClient.getQueryData<ProjectList>(queryKeys.projectList);
      if (list) {
        queryClient.setQueryData<ProjectList>(queryKeys.projectList, {
          ...list,
          items: list.items.map((item) => (item.id === fresh.id ? fresh : item)),
        });
      }
      await queryClient.invalidateQueries({ queryKey: queryKeys.project(fresh.id) });
    },
    onError: (error) => {
      // A lost CAS: the truth lives on the server, so read it back rather than
      // keep offering the version that just failed.
      if (error instanceof ApiError && error.status === 409) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.project(projectId) });
      }
    },
  });
}

/** Profiles in the select's order: alphabetical by name, the list's own words. */
export function orchestratorProfileOptions(profiles: AgentProfile[]): AgentProfile[] {
  return [...profiles].sort((a, b) => a.name.localeCompare(b.name));
}

/** The state line's sentence, built only from what the project read carries:
 * the joined name first, the profile list as the fallback reader, and an honest
 * refusal to name a profile the app cannot resolve. */
export function orchestratorStateSentence(
  project: Project,
  profiles: AgentProfile[],
): { on: boolean; text: string } {
  const id = project.orchestrator_profile_id ?? null;
  if (!id) return { on: false, text: "Off" };
  const name =
    project.orchestrator_profile_name ??
    profiles.find((profile) => profile.id === id)?.name ??
    null;
  return { on: true, text: name ? `Runs on ${name}` : "Runs on a profile that cannot be named" };
}

export interface OrchestratorPanelProps {
  project: Project;
}

export function OrchestratorPanel({ project }: OrchestratorPanelProps) {
  const profiles = useAgentProfiles();
  const patch = useSetProjectOrchestrator(project.id);
  const canManage = project.my_role === "maintainer";
  // The server's answer for the select, in the select's own spelling ("" = off).
  const serverValue = project.orchestrator_profile_id ?? "";
  const [picked, setPicked] = useState<string>(serverValue);

  // A different project, or a project whose orchestrator moved elsewhere (a
  // refetch after a lost CAS, a deleted profile): adopt the server's value and
  // drop the refusal that went with the old one.
  useEffect(() => {
    setPicked(serverValue);
  }, [project.id, serverValue]);

  const list = profiles.data?.items ?? [];
  const state = orchestratorStateSentence(project, list);
  const changed = picked !== serverValue;
  const casLost = patch.error instanceof ApiError && patch.error.status === 409;
  const selectId = `orchestrator-profile-${project.id}`;

  const save = () => {
    patch.mutate({
      orchestrator_profile_id: picked === "" ? null : picked,
      version: project.version,
    });
  };

  return (
    <section
      aria-label="Project orchestrator"
      className="min-w-0 rounded-[3px] border border-line-strong bg-surface p-3"
      data-testid="orchestrator-panel"
    >
      <h2 className="m-0 text-[13.5px] font-semibold text-ink">Project orchestrator</h2>
      <p className="m-0 mt-1 max-w-[70ch] text-[12.5px] text-muted" data-testid="orchestrator-copy">
        An agent you talk to about the whole project. It can list, start and message this
        project&#39;s chats, and answer their prompts only where a repository allows it.
      </p>
      <p
        className={`m-0 mt-2 text-[13.5px] ${state.on ? "text-ink" : "text-muted"}`}
        data-testid="orchestrator-state"
      >
        {state.text}
      </p>

      {canManage ? (
        <div className="mt-2 flex min-w-0 flex-wrap items-end gap-2">
          <div className="flex min-w-0 flex-col gap-1">
            <label htmlFor={selectId} className={labelClass}>
              Agent profile
            </label>
            <Select
              id={selectId}
              value={picked}
              disabled={patch.isPending || profiles.isPending}
              onChange={(event) => setPicked(event.target.value)}
              className="w-auto max-w-full font-ui"
              data-testid="orchestrator-profile-select"
            >
              <option value="">Off</option>
              {profiles.isPending ? (
                <option value="" disabled>
                  Loading agents…
                </option>
              ) : null}
              {orchestratorProfileOptions(list).map((profile) => (
                <option key={profile.id} value={profile.id}>
                  {profile.name}
                </option>
              ))}
            </Select>
          </div>
          <Button
            variant="primary"
            disabled={!changed || patch.isPending}
            onClick={save}
            data-testid="orchestrator-profile-save"
          >
            {patch.isPending ? "Saving…" : "Save"}
          </Button>
        </div>
      ) : (
        <p className="m-0 mt-1 text-[11.5px] text-faint" data-testid="orchestrator-locked">
          Only project maintainers can change this.
        </p>
      )}

      {canManage && casLost ? (
        <p
          role="alert"
          className="m-0 mt-1 text-[12.5px] text-st-failed-tag-fg"
          data-testid="orchestrator-stale"
        >
          {ORCHESTRATOR_CAS_SENTENCE}
        </p>
      ) : null}
      {canManage && patch.error && !casLost ? (
        <div className="mt-2">
          <ProblemBanner
            error={patch.error}
            fallback="The orchestrator setting could not be saved."
            subject="the project orchestrator"
            verb="save"
            testid="orchestrator-error"
          />
        </div>
      ) : null}
    </section>
  );
}

export default OrchestratorPanel;
