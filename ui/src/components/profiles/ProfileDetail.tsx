/**
 * The profile detail pane (artboard 3e): what a profile brings and how it is
 * fenced. Every claim here is a read, not a promise:
 *
 * - LAUNCHER: display name, workers online and the four capability cells,
 *   all from `GET /api/v1/launchers` (contract C5). A cell is `observed`
 *   only with a recorded probe date; `not_tested` is the default.
 * - SANDBOX · NONO: `GET /api/v1/system/sandbox` — backend · version ·
 *   enforcement · verified, per live worker. There is no per-check
 *   timestamp, so no "checked 2h ago": verified is registration data.
 * - ACCOUNT: the secrets whose `allowed_agent_profile_ids` allowlist names
 *   this profile, by slug only. The value is never shown (ADR-0018: there
 *   is no API that returns one).
 * - SKILLS (ADR-0030 + ADR-0084): the ordered collection attachments, the
 *   pinned extra-package triple plus the pin form the old single page had
 *   (moved, not rewritten — every testid travels).
 * - USED BY: `GET /api/v1/agent-profiles/{profileId}/usage` — the workflows
 *   that reference this profile in their latest published revision or an open
 *   draft, with the honest empty, loading and error states.
 */
import { useMemo, useState, type ReactNode } from "react";
import { useQueryClient, useQueries } from "@tanstack/react-query";
import { Link } from "react-router";
import { Field } from "../ds/Field";
import { Alert } from "../ds/Alert";
import { StatusChip } from "../ds/Row";
import { STATES } from "../ds/states";
import { ProblemBanner, Spinner } from "../Feedback";
import { apiFetch, ApiError, problemOf } from "../../api/client";
import {
  queryKeys,
  useCreateAgentProfile,
  usePatchAgentProfile,
  useProjects,
  useSystemSandbox,
} from "../../api/queries";
import type { AgentProfileAPMPatch } from "../../api/queries";
import { useApmLockStatus, usePostApmLock } from "../../api/useApmLock";
import {
  ProfileSkills,
  groupSkillsBySource,
  skillSourceNames,
  SkillSourceGroups,
} from "../collections/ProfileSkills";
import { useApmCollections } from "../../api/apmCollections";
import { agentProfileVersionsKey, useAgentProfileVersions } from "../../api/useProfileVersions";
import ProfileHistory from "./ProfileHistory";
import { ENFORCEMENT_COPY } from "../../api/sandbox";
import { useAgentProfileUsage, type Usage } from "../../api/useUsage";
import type { AgentProfile, Project, Secret, SecretList } from "../../api/types";
import {
  capabilityCell,
  duplicateName,
  enforcementWord,
  hasVerifiedWorker,
  launcherEntry,
  permissionModeLabel,
  sandboxChip,
  VISUALS_TOGGLE_HELP,
  VISUALS_TOGGLE_LABEL,
  type Launcher,
  type SystemSandbox,
} from "../../lib/profiles";
import { ToggleSwitch } from "../workflows/ToggleSwitch";
import { shortDigest } from "../../lib/pipeline/yamlPointer";
import { routes } from "../../lib/routes";
import { Chip } from "./ProfileList";

const CAPABILITY_TONE: Record<string, string> = {
  observed: STATES.done.tagFg,
  not_supported: STATES.failed.tagFg,
  not_tested: "text-muted",
};

/**
 * The sheet's own card (docs/design/redesign/CONTRACT.md "Design tokens"): a
 * 10px corner, 1px line on white and the mono section label as its head. The
 * old `ds/Panel` (3px corner, filled title bar) stays for the kept pages, and
 * this one keeps the heading ids and `aria-labelledby` the panels carried.
 */
function SoftPanel({
  title,
  headingId,
  meta,
  children,
}: {
  title: string;
  headingId: string;
  meta?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section
      aria-labelledby={headingId}
      className="overflow-hidden rounded-[10px] border border-line bg-surface"
    >
      <div className="flex items-center gap-[8px] border-b border-line px-[12px] py-[8px]">
        <h3
          id={headingId}
          className="min-w-0 truncate font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted"
        >
          {title}
        </h3>
        {meta !== undefined ? (
          <span className="ml-auto shrink-0 whitespace-nowrap font-mono text-[10.5px] font-normal text-faint">
            {meta}
          </span>
        ) : null}
      </div>
      {children}
    </section>
  );
}

/** The redesign's controls: 8px corner, 1px line-strong. */
const SOFT_INPUT =
  "w-full rounded-[8px] border border-line-strong bg-surface px-[10px] py-[6px] font-mono text-[12.5px] text-ink placeholder:text-faint max-[560px]:min-h-[44px] focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-accent";
const SOFT_SELECT =
  "rounded-[8px] border border-line-strong bg-surface px-[10px] py-[6px] font-mono text-[12.5px] text-ink max-[560px]:min-h-[44px] focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-accent";

/**
 * ACCOUNT is a join the API does not make: secrets live per project, so the
 * profile page asks every project the caller can see for its secret metadata
 * and keeps the rows whose `allowed_agent_profile_ids` allowlist names the
 * profile. Values are not part of the response at all — slug + scope only.
 */
function useProfileAccounts(profileId: string) {
  const projects = useProjects();
  const projectItems = projects.data?.items ?? [];
  const secretQueries = useQueries({
    queries: projectItems.map((project) => ({
      queryKey: ["profiles-account-secrets", project.id] as const,
      queryFn: () => apiFetch<SecretList>(`/api/v1/projects/${project.id}/secrets`),
      retry: false,
    })),
  });
  const grants: { project: Project; secret: Secret }[] = [];
  let someReadFailed = false;
  secretQueries.forEach((query, index) => {
    if (query.isError) someReadFailed = true;
    for (const secret of query.data?.secrets ?? []) {
      if (secret.allowed_agent_profile_ids.includes(profileId)) {
        grants.push({ project: projectItems[index], secret });
      }
    }
  });
  return {
    grants,
    pending: projects.isPending || secretQueries.some((query) => query.isPending),
    error: projects.isError || someReadFailed,
    projectCount: projectItems.length,
  };
}

export interface ProfileDetailProps {
  profile: AgentProfile;
  canWrite: boolean;
  /** `null` = the registry read failed; the launcher block claims nothing. */
  launchers: Launcher[] | null;
  sandbox: SystemSandbox | null | undefined;
  apmOpen: boolean;
  onApmToggle: () => void;
}

export default function ProfileDetail({
  profile,
  canWrite,
  launchers,
  sandbox,
  apmOpen,
  onApmToggle,
}: ProfileDetailProps) {
  const queryClient = useQueryClient();
  const create = useCreateAgentProfile();
  const duplicateBusy = create.isPending;
  const chip = sandboxChip({ launcherId: profile.launcher_id, launchers, sandbox });
  const entry = launcherEntry(launchers, profile.launcher_id);
  const sandboxQuery = useSystemSandbox();
  const accounts = useProfileAccounts(profile.id);
  const usageQuery = useAgentProfileUsage(profile.id);
  const usage = usageQuery.data;
  const [duplicateProblem, setDuplicateProblem] = useState<unknown>(null);
  // ADR-0097 § 2 (V-enable): the visuals opt-in is a PATCH of its own — a body
  // carrying only `visuals_enabled` moves the flag and leaves the pin alone,
  // exactly like the model write — so it gets its own mutation, whose hook
  // invalidates the profile list (the read this pane answers from) on success.
  const visualsPatch = usePatchAgentProfile(profile.id);
  const visualsOn = profile.visuals_enabled === true;
  const unlocked = profile.apm_package_ref != null && profile.apm_lock_digest == null;
  const contents = profile.apm_contents;
  // The staged names are grouped by the dependency that owns each one, and the
  // library read is what turns a ref into a collection name (ADR-0084).
  const collectionLibrary = useApmCollections();
  const skillGroups = useMemo(
    () =>
      groupSkillsBySource(
        contents?.skills ?? [],
        contents?.skill_refs,
        skillSourceNames(collectionLibrary.data?.collections),
        profile.apm_package_ref,
      ),
    [contents, collectionLibrary.data, profile.apm_package_ref],
  );

  /**
   * `Duplicate…`: `POST` a copy named `<name> copy` (the route takes name +
   * launcher_id only), then `PATCH` the copy with the APM triple the source
   * pins — a partial triple is `422 apm_pin_incomplete`, so the whole triple
   * travels or it does not travel.
   */
  async function duplicate() {
    setDuplicateProblem(null);
    try {
      const created = await create.mutateAsync({
        name: duplicateName(profile.name),
        launcher_id: profile.launcher_id,
      });
      if (profile.apm_package_ref != null) {
        await apiFetch(`/api/v1/agent-profiles/${created.id}`, {
          method: "PATCH",
          json: {
            apm_package_ref: profile.apm_package_ref,
            apm_target: profile.apm_target,
            apm_lock_digest: profile.apm_lock_digest,
            version: created.version,
          },
        });
        await queryClient.invalidateQueries({ queryKey: ["agent-profiles"] });
      }
    } catch (error) {
      setDuplicateProblem(error);
    }
  }

  const pinned = profile.apm_package_ref != null;

  /** Save the visuals opt-in. CAS-carrying like every profile write (ADR-0058):
   * a stale view answers 409 and the ProblemCode below says so. The state the
   * pane shows afterwards is the list's, not a local guess. */
  async function saveVisuals(next: boolean) {
    try {
      await visualsPatch.mutateAsync({ visuals_enabled: next, version: profile.version });
    } catch {
      // the problem renders below; the server owns validation
    }
  }

  return (
    <div className="space-y-4" data-testid={`profile-detail-${profile.id}`}>
      <header className="space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="text-[15px] font-bold">
            {profile.name}
            <span
              className="ml-2 font-mono text-[11px] text-muted"
              data-testid="profile-version"
              title="The profile's current version. Every save must match this number, so an edit started from an older copy is refused instead of overwriting newer changes — it is also the latest entry of the profile's history."
            >
              v{profile.version}
            </span>
          </h2>
          <span className="font-mono text-[11px] text-muted">launcher: {profile.launcher_id}</span>
          <span
            className="font-mono text-[11px] text-faint"
            data-testid={`agent-permission-${profile.id}`}
            title={
              profile.permission_mode === "autonomous_within_sandbox"
                ? "not writable from a request body: the create path wrote it because this launcher has no verified prompting mode, and nono is the boundary (ADR-0069)"
                : "not writable: ask is the only mode an unverified launcher may have"
            }
          >
            permission: {permissionModeLabel(profile.permission_mode)}
          </span>
          <Chip chip={chip} testid={`profile-chip-detail-${profile.id}`} />
        </div>
        <p className="text-[12px] text-muted">
          The agent, the account it signs in with and the sandbox it runs in.
        </p>
        {canWrite ? (
          <div className="flex items-center gap-2">
            <button
              type="button"
              className="ds-btn ds-btn--secondary ds-btn--compact"
              disabled={duplicateBusy}
              onClick={() => void duplicate()}
              data-testid={`profiles-duplicate-${profile.id}`}
            >
              {duplicateBusy ? "Duplicating…" : "Duplicate…"}
            </button>
            {duplicateProblem ? (
              <ProblemCode
                error={duplicateProblem}
                testid={`profiles-duplicate-problem-${profile.id}`}
              />
            ) : null}
          </div>
        ) : null}
      </header>

      <SoftPanel
        title="LAUNCHER"
        headingId={`profile-launcher-${profile.id}`}
        meta={<span className="font-normal">registry evidence only</span>}
      >
        {launchers == null ? (
          <p
            className="p-[10px] font-mono text-[11px] text-muted"
            data-testid="profiles-launcher-unavailable"
          >
            launcher status not available yet — the registry endpoint was not reachable on this
            server
          </p>
        ) : entry == null ? (
          <p className="p-[10px] font-mono text-[11px] text-muted">
            no registry entry for launcher &quot;{profile.launcher_id}&quot; — a profile naming it
            fails closed at launch
          </p>
        ) : (
          <div className="space-y-2 p-[10px]">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-[13px] font-semibold">{entry.display_name}</span>
              <span
                className={`font-mono text-[11px] ${entry.registered ? "text-muted" : "text-st-waiting-tag-fg"}`}
              >
                {entry.registered ? "registered" : "! not registered"}
              </span>
              <span className="font-mono text-[11px] text-muted">
                workers online: {entry.workers_online}
              </span>
            </div>
            <ul className="space-y-1">
              {entry.capabilities.map((capability) => {
                const cell = capabilityCell(capability);
                return (
                  <li
                    key={capability.capability}
                    className="flex flex-wrap gap-2 font-mono text-[11px]"
                    data-testid={`profile-capability-${profile.id}-${capability.capability}`}
                    title={capability.evidence ?? undefined}
                  >
                    <span className="w-[11rem] shrink-0 text-muted">{capability.capability}</span>
                    <span className={CAPABILITY_TONE[capability.result] ?? "text-muted"}>
                      {cell.glyph ? `${cell.glyph} ` : ""}
                      {cell.text}
                    </span>
                  </li>
                );
              })}
            </ul>
            <p className="text-[11px] text-muted">
              A cell is &quot;observed&quot; only with a recorded probe; never a pre-filled PASS.
            </p>
          </div>
        )}
      </SoftPanel>

      <SoftPanel
        title="SANDBOX · NONO"
        headingId={`profile-sandbox-${profile.id}`}
        meta={
          <span className="font-normal">
            {hasVerifiedWorker(sandbox) ? "verified worker online" : "no verified worker"}
          </span>
        }
      >
        <SandboxSection
          sandbox={sandboxQuery.data}
          pending={sandboxQuery.isPending}
          error={sandboxQuery.error}
        />
      </SoftPanel>
      <SoftPanel
        title="ACCOUNT"
        headingId={`profile-account-${profile.id}`}
        meta={<span className="font-normal">value never shown</span>}
      >
        <AccountSection profileId={profile.id} {...accounts} />
        <p className="border-t border-line px-[10px] pt-2 text-[11px] text-muted">
          A GitHub token here lets the agent push and open PRs.
        </p>
      </SoftPanel>

      <SoftPanel
        title="SKILLS"
        headingId={`profile-apm-${profile.id}`}
        meta={
          canWrite ? (
            <button
              type="button"
              className="ds-btn ds-btn--ghost ds-btn--compact"
              onClick={onApmToggle}
              data-testid={`agent-apm-edit-${profile.id}`}
            >
              {apmOpen ? "Close" : pinned ? "Edit" : "Attach skill package"}
            </button>
          ) : undefined
        }
      >
        <ProfileSkills profile={profile} canWrite={canWrite} />
        <p
          className="border-t border-line px-[10px] pt-2 font-mono text-[10px] uppercase tracking-[.06em] text-faint"
          data-testid={`agent-apm-extra-label-${profile.id}`}
        >
          Extra package
        </p>
        {pinned ? (
          <div className="space-y-1 p-[10px] font-mono text-[11px]">
            <span className="text-ink-2" data-testid={`agent-apm-ref-${profile.id}`}>
              {profile.apm_package_ref}
            </span>
            <div className="text-muted" data-testid={`agent-apm-target-${profile.id}`}>
              target: {profile.apm_target}
            </div>
            <div className="text-faint" data-testid={`agent-apm-digest-${profile.id}`}>
              {shortDigest(profile.apm_lock_digest)}
            </div>
            {unlocked ? (
              <p
                className="pt-1 font-sans text-[11px] text-muted"
                data-testid={`agent-apm-unlocked-${profile.id}`}
              >
                Lock the pin to see its contents
              </p>
            ) : contents ? (
              <div
                className="pt-1 font-sans text-[11px] text-muted"
                data-testid={`agent-apm-contents-${profile.id}`}
              >
                <div data-testid={`agent-apm-skills-count-${profile.id}`}>
                  SKILLS · {(contents.skills ?? []).length}
                </div>
                {/* Deployed finding 2026-11-11: the staged names are grouped by
                    the dependency that owns each one (the lock's `from_ref`), so
                    61 rows read as the handful of sources they came from. Each
                    group starts collapsed; the count in the heading is the whole
                    staged set either way. */}
                <SkillSourceGroups
                  groups={skillGroups}
                  testidPrefix={`agent-apm-skills-group-${profile.id}`}
                />
                <div>INSTRUCTIONS · {(contents.instructions ?? []).length}</div>
                <ul className="mt-0.5 list-disc pl-4">
                  {(contents.instructions ?? []).map((instruction) => (
                    <li key={instruction}>{instruction}</li>
                  ))}
                </ul>
                <div>MCP SERVERS · {(contents.mcp_servers ?? []).length}</div>
                <ul className="mt-0.5 list-disc pl-4">
                  {(contents.mcp_servers ?? []).map((server) => (
                    <li key={server}>{server}</li>
                  ))}
                </ul>
                {contents.truncated ? (
                  <p
                    className="pt-1 font-mono text-[10.5px] text-faint"
                    data-testid={`agent-apm-contents-truncated-${profile.id}`}
                  >
                    showing first 200
                  </p>
                ) : null}
              </div>
            ) : (
              <p className="pt-1 font-sans text-[11px] text-muted">
                the pin is locked, but no lock resolve has reported its contents yet — check the
                lock status
              </p>
            )}
          </div>
        ) : (
          <p
            className="p-[10px] font-mono text-[11px] text-faint"
            data-testid={`agent-apm-none-${profile.id}`}
          >
            no skill package
          </p>
        )}
        <p
          className="border-t border-line px-[10px] py-2 text-[11px] text-muted"
          data-testid="agents-disclaimer"
        >
          Skill packages are staged into the agent&apos;s workspace; APM staging is not isolation.
        </p>
        {apmOpen && canWrite ? <ApmPinForm profile={profile} onDone={onApmToggle} /> : null}
      </SoftPanel>

      <SoftPanel
        title="SHOWS"
        headingId={`profile-shows-${profile.id}`}
        meta={<span className="font-normal">agent → chat, per profile</span>}
      >
        <div className="flex flex-wrap items-center justify-between gap-[10px] p-[10px]">
          <div className="min-w-0">
            <p
              className="text-[13px] font-semibold"
              data-testid={`profile-visuals-label-${profile.id}`}
            >
              {VISUALS_TOGGLE_LABEL}
            </p>
            <p
              className="max-w-[36rem] text-[11px] text-muted"
              data-testid={`profile-visuals-help-${profile.id}`}
            >
              {VISUALS_TOGGLE_HELP}
            </p>
          </div>
          {canWrite ? (
            <ToggleSwitch
              checked={visualsOn}
              testid={`profile-visuals-toggle-${profile.id}`}
              label={VISUALS_TOGGLE_LABEL}
              stateWords={["on", "off"]}
              onChange={(next) => void saveVisuals(next)}
            />
          ) : (
            <span
              className="font-mono text-[11px] text-muted"
              data-testid={`profile-visuals-readonly-${profile.id}`}
              title="viewing the flag: editing an agent profile needs the organization's library role"
            >
              {visualsOn ? "on" : "off"} — read-only for you
            </span>
          )}
        </div>
        {visualsPatch.isPending ? (
          <p className="px-[10px] pb-2 font-mono text-[10.5px] text-faint" role="status">
            saving…
          </p>
        ) : null}
        {visualsPatch.isError ? (
          <div className="px-[10px] pb-[10px]">
            <ProblemCode
              error={visualsPatch.error}
              testid={`profile-visuals-problem-${profile.id}`}
            />
          </div>
        ) : null}
      </SoftPanel>

      <SoftPanel title="USED BY" headingId={`profile-usage-${profile.id}`}>
        <div data-testid="profile-usage">
          {usageQuery.isPending ? (
            <Spinner label="Loading usage" />
          ) : usageQuery.isError ? (
            <p
              className="p-[10px] font-mono text-[11px] text-muted"
              data-testid="profiles-usage-unavailable"
            >
              usage unavailable — the workflows that use this profile could not be read
            </p>
          ) : (usage?.uses.length ?? 0) === 0 ? (
            <p className="p-[10px] font-mono text-[11px] text-muted">
              Not used by any workflow yet
            </p>
          ) : (
            <>
              <p
                className="p-[10px] font-mono text-[11px] text-muted"
                data-testid="profile-usage-summary"
              >
                Used by {usage?.workflow_count} workflows · {usage?.step_count} steps
              </p>
              <ul className="divide-y divide-line-soft" data-testid="profile-usage-list">
                {usage?.uses.map((use) => (
                  <ProfileUsageRow
                    key={`${use.pipeline_id}:${use.source}:${use.node_id}`}
                    use={use}
                  />
                ))}
              </ul>
              {usage?.truncated ? (
                <p
                  className="p-[10px] font-mono text-[11px] text-faint"
                  data-testid="profile-usage-truncated"
                >
                  showing first 200
                </p>
              ) : null}
            </>
          )}
        </div>
      </SoftPanel>

      <ProfileHistory profileId={profile.id} canWrite={canWrite} />
    </div>
  );
}

/** One row of the USED BY report: the workflow that references this profile
 * (its latest published revision, or an open draft) and the node that carries
 * the reference. The workflow name is the link; the source says whether the
 * use is a revision or a draft, and only then is the revision / draft id part
 * of the answer. */
function ProfileUsageRow({ use }: { use: Usage }) {
  const href =
    use.source === "draft" && use.draft_id != null
      ? routes.draft(use.pipeline_id, use.draft_id)
      : routes.workflow(use.pipeline_id);
  return (
    <li
      className="flex flex-wrap items-center gap-x-[6px] gap-y-[2px] py-[3px]"
      data-testid="profile-usage-row"
    >
      <Link
        className="text-[12px] font-medium underline underline-offset-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
        to={href}
        data-testid={`profile-usage-workflow-${use.pipeline_id}`}
      >
        {use.pipeline_name}
      </Link>
      <span className="font-mono text-[10.5px] text-muted">{use.node_label ?? use.node_id}</span>
      {use.source === "draft" ? (
        <StatusChip
          state="info"
          label="draft"
          labelProps={{ "data-testid": `profile-usage-source-${use.pipeline_id}-${use.node_id}` }}
        />
      ) : (
        <span className="font-mono text-[10px] text-muted">v{use.revision_number}</span>
      )}
    </li>
  );
}

/**
 * The secrets granted to this profile, joined client-side (see
 * `useProfileAccounts`). Slugs and scopes only: no API returns a value, and
 * this pane must not invent one.
 */
function AccountSection({
  profileId,
  grants,
  pending,
  error,
  projectCount,
}: {
  profileId: string;
  grants: { project: Project; secret: Secret }[];
  pending: boolean;
  error: boolean;
  projectCount: number;
}) {
  if (pending) return <Spinner label="Checking which secrets name this profile" />;
  if (error) {
    return (
      <p className="p-[10px] font-mono text-[11px] text-muted">
        account secrets could not be read — the project secret lists were not all reachable
      </p>
    );
  }
  if (projectCount === 0) {
    return (
      <p className="p-[10px] font-mono text-[11px] text-muted">
        secrets are project-scoped and you are a member of no projects, so no account is visible
        here
      </p>
    );
  }
  if (grants.length === 0) {
    return (
      <p className="p-[10px] font-mono text-[11px] text-muted">
        no secret in your projects grants this profile (an empty allowlist denies every profile)
      </p>
    );
  }
  return (
    <ul className="divide-y divide-line-soft" data-testid={`profiles-account-${profileId}`}>
      {grants.map(({ project, secret }) => (
        <li
          key={secret.id}
          className="flex flex-wrap items-center gap-2 p-2 font-mono text-[11px]"
          data-testid={`profiles-account-row-${secret.id}`}
        >
          <span className="text-[12px] font-semibold">secret: {secret.slug}</span>
          <span className="text-muted">{secret.scope}-scope</span>
          <span className="text-muted">in {project.name}</span>
          <span className="text-faint">{secret.delivery_mode}</span>
        </li>
      ))}
    </ul>
  );
}

/** The fleet's own words about enforcement, one row per live worker. */
function SandboxSection({
  sandbox,
  pending,
  error,
}: {
  sandbox: SystemSandbox | null | undefined;
  pending: boolean;
  error: unknown;
}) {
  if (pending) return <Spinner label="Loading fleet sandbox status" />;
  if (error) {
    return <ProblemBanner error={error} fallback="The fleet sandbox status could not be read." />;
  }
  if (!sandbox) return null;
  return (
    <div className="space-y-2 p-[10px]">
      <div className="font-mono text-[11px] text-muted">
        pinned nono {sandbox.pinned_backend_version} · policy {shortDigest(sandbox.policy_digest)}
      </div>
      {sandbox.workers.length === 0 ? (
        <p className="font-mono text-[11px] text-muted">
          no live workers report sandbox status yet
        </p>
      ) : (
        sandbox.workers.map((worker) => (
          <div
            key={worker.worker_id}
            className="flex flex-wrap items-center gap-2 font-mono text-[11px]"
            data-testid={`profile-worker-${worker.worker_id}`}
          >
            <span className="w-[6rem] shrink-0 text-muted">{worker.worker_id.slice(0, 8)}</span>
            <span className="text-ink-2">
              {worker.backend}
              {worker.backend_version ? ` ${worker.backend_version}` : ""}
            </span>
            <span className={worker.enforcement === "required" ? "" : "text-st-waiting-tag-fg"}>
              {enforcementWord(worker.enforcement)}
            </span>
            <span className={worker.verified ? "text-st-done-tag-fg" : "text-st-failed-tag-fg"}>
              {worker.verified ? "✓ verified" : "× not verified"}
            </span>
            {worker.enforcement !== "required" ? (
              <span className="text-muted">— {ENFORCEMENT_COPY[worker.enforcement].note}</span>
            ) : null}
          </div>
        ))
      )}
      <p className="text-[11px] text-muted">
        Verified is registration data, not a fresh probe — there is no per-check timestamp to show.
      </p>
    </div>
  );
}

/** Hint only — `api/openapi.yaml` checks this too, but the server's 422 wins. */
export const LOCK_DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;

/** Example from `docs/compatibility/APM.md` "Git-tag sources (spike 2026-10-16)". */
const REF_EXAMPLE = "mattpocock/skills#v1.3.1";

/**
 * The stable `code` of a profile-write refusal. The prose is not the
 * contract (ADR-0030 §4): the body's `code`, or the `type` URI ending in it.
 */
export function problemCode(error: unknown): string | null {
  if (!(error instanceof ApiError)) return null;
  const body = error.body as { code?: unknown } | null;
  if (body && typeof body === "object" && typeof body.code === "string" && body.code !== "") {
    return body.code;
  }
  const tail = error.type.split("/").pop() ?? "";
  return tail && tail !== "about:blank" ? tail : null;
}

/** Inline 422: the problem document's own words plus the code to switch on. */
export function ProblemCode({ error, testid }: { error: unknown; testid: string }) {
  const problem = problemOf(error);
  const code = problemCode(error);
  const text = problem.detail ? `${problem.title}: ${problem.detail}` : problem.title;
  return (
    <Alert state="failed" label="REFUSED" role="alert" testid={testid}>
      <span data-testid={`${testid}-code`} className="mr-1.5 font-mono font-semibold">
        [{code ?? "no-code"}]
      </span>
      {text}
    </Alert>
  );
}

/**
 * The APM pin for one profile, edited as one unit. `Save` sends all three
 * values; `Remove package` sends the cleared triple — there is no route to
 * change one column, because a pin without a digest would stage whatever the
 * ref points at today (`ADR-0030` §4, APM.md probe A5b).
 *
 * The digest is optional: saving a ref + target without one writes an UNLOCKED
 * pin (`apm_lock_digest: null`), which the backend accepts and the launch gate
 * refuses until the operator Locks it (ADR-0054 amendment 2). The digest itself
 * is only ever pasted as the "advanced" override.
 */
export function ApmPinForm({ profile, onDone }: { profile: AgentProfile; onDone: () => void }) {
  const patch = usePatchAgentProfile(profile.id);
  const lockStatus = useApmLockStatus(profile.id);
  const lockProfile = usePostApmLock();
  const queryClient = useQueryClient();
  const versions = useAgentProfileVersions(profile.id);
  const [staleNowVersion, setStaleNowVersion] = useState<number | null>(null);
  const [ref, setRef] = useState(profile.apm_package_ref ?? "");
  const [target, setTarget] = useState<"claude" | "codex" | "agent-skills">(
    profile.apm_target ?? "claude",
  );
  const [digest, setDigest] = useState(profile.apm_lock_digest ?? "");

  const trimmedRef = ref.trim();
  const trimmedDigest = digest.trim();
  const trimmedTarget = String(target);
  const digestLooksOff = trimmedDigest !== "" && !LOCK_DIGEST_PATTERN.test(trimmedDigest);
  const lockReady = trimmedRef !== "" && trimmedTarget !== "";
  const lockInFlight =
    lockProfile.isPending ||
    lockStatus.data?.status === "queued" ||
    lockStatus.data?.status === "claimed";
  const lockChipProps = {
    role: "status",
    "aria-live": "polite" as const,
  };

  async function save(body: AgentProfileAPMPatch) {
    setStaleNowVersion(null);
    try {
      // ADR-0058: the write carries the version it last saw; a stale token
      // answers 409 and lands nothing, and the conflict is surfaced honestly.
      await patch.mutateAsync({ ...body, version: profile.version });
      onDone();
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        const items = versions.data?.items ?? [];
        const latest = items.length > 0 ? items[items.length - 1].version : profile.version;
        setStaleNowVersion(latest);
      }
      // the problem renders below; the server owns validation
    }
  }

  /** The operator's way out of a stale write: re-read the profile + history. */
  function reloadProfile() {
    void queryClient.invalidateQueries({ queryKey: queryKeys.agentProfiles });
    void queryClient.invalidateQueries({ queryKey: agentProfileVersionsKey(profile.id) });
  }

  return (
    <form
      className="space-y-3 rounded-[10px] border border-line bg-paper p-[12px]"
      onSubmit={(event) => {
        event.preventDefault();
        void save({
          apm_package_ref: trimmedRef,
          apm_target: target,
          // An empty digest writes the UNLOCKED pin (ADR-0054 amendment 2): the
          // ref + target travel, the digest does not.
          apm_lock_digest: trimmedDigest === "" ? null : trimmedDigest,
        });
      }}
      data-testid={`agent-apm-form-${profile.id}`}
    >
      <Field
        id={`agents-ref-${profile.id}`}
        label="package ref"
        hint={
          <span className="font-mono text-[11px] text-muted">
            <code>owner/repo#tag</code> — the spike pinned <code>{REF_EXAMPLE}</code>; a subdir
            picks one skill of a multi-skill repo. The <code>#ref</code> is required.
          </span>
        }
        error={
          patch.isError ? problemOf(patch.error).detail || problemOf(patch.error).title : undefined
        }
        className="min-w-[22rem] flex-1"
      >
        <input
          id={`agents-ref-${profile.id}`}
          type="text"
          value={ref}
          placeholder="owner/repo#tag"
          onChange={(event) => setRef(event.target.value)}
          className={`${SOFT_INPUT} font-mono`}
          data-testid={`agents-ref-input-${profile.id}`}
        />
      </Field>
      <div className="flex flex-wrap items-end gap-[10px]">
        <Field id={`agents-target-${profile.id}`} label="target" hint="one lock digest per target">
          <select
            id={`agents-target-${profile.id}`}
            value={target}
            onChange={(event) =>
              setTarget(event.target.value as "claude" | "codex" | "agent-skills")
            }
            className={`${SOFT_SELECT} w-auto`}
            data-testid={`agents-target-select-${profile.id}`}
          >
            <option value="claude">claude</option>
            <option value="codex">codex</option>
            <option value="agent-skills">agent-skills (pi)</option>
          </select>
        </Field>
        <Field
          id={`agents-digest-${profile.id}`}
          label="lock digest"
          hint={
            digestLooksOff ? (
              <span className="font-mono text-[11px] text-st-failed-tag-fg" role="status">
                looks off — sha256: + 64 hex; the server decides
              </span>
            ) : (
              <span className="font-mono text-[11px] text-muted">
                sha256: + 64 hex from <code>apm lock</code> after a real install — optional; leave
                it empty for an unlocked pin
              </span>
            )
          }
          className="min-w-[24rem] flex-[2]"
        >
          <input
            id={`agents-digest-${profile.id}`}
            type="text"
            value={digest}
            placeholder="sha256:…"
            onChange={(event) => setDigest(event.target.value)}
            className={`${SOFT_INPUT} font-mono`}
            data-testid={`agents-digest-input-${profile.id}`}
          />
        </Field>
        <button
          className="ds-btn ds-btn--primary"
          type="submit"
          disabled={patch.isPending}
          data-testid={`agents-apm-save-${profile.id}`}
        >
          {patch.isPending ? "Saving…" : `Save as v${profile.version + 1}`}
        </button>
        <button
          className="ds-btn ds-btn--secondary"
          type="button"
          disabled={patch.isPending}
          onClick={() =>
            void save({ apm_package_ref: null, apm_target: null, apm_lock_digest: null })
          }
          data-testid={`agents-apm-remove-${profile.id}`}
        >
          Remove package
        </button>
        <button
          className="ds-btn ds-btn--secondary"
          type="button"
          disabled={!lockReady || lockInFlight}
          onClick={() => void lockProfile.mutateAsync(profile.id).catch(() => {})}
          data-testid="profile-apm-lock"
        >
          {lockInFlight ? "Locking…" : "Lock it"}
        </button>
      </div>
      {lockStatus.data?.status === "queued" ||
      lockStatus.data?.status === "claimed" ||
      lockStatus.data?.status === "done" ||
      lockStatus.data?.status === "failed" ? (
        <div className="pt-1" data-testid={`profile-apm-lock-status-${profile.id}`}>
          {lockStatus.data.status === "queued" ? (
            <StatusChip state="queued" label="queued" labelProps={lockChipProps} />
          ) : lockStatus.data.status === "claimed" ? (
            <StatusChip state="running" label="resolving…" labelProps={lockChipProps} />
          ) : lockStatus.data.status === "done" ? (
            // The APMLockRequest view carries no digest (request_id + status +
            // error only), so the pin answers from the profile row — the
            // agent-profiles list the done transition invalidates (useApmLock).
            // Until that refetch lands the chip honestly shows `sha256:—`.
            <StatusChip
              state="done"
              label={`locked ✓ sha256:${shortDigest(profile.apm_lock_digest)}`}
              labelProps={lockChipProps}
            />
          ) : (
            <StatusChip
              state="failed"
              label={`failed: ${lockStatus.data.error ?? ""}`}
              labelProps={lockChipProps}
            />
          )}
        </div>
      ) : null}
      {staleNowVersion != null ? (
        <Alert
          state="failed"
          label="CHANGED"
          role="alert"
          testid={`agent-apm-stale-${profile.id}`}
          action={
            <button
              type="button"
              className="ds-btn ds-btn--secondary ds-btn--compact"
              onClick={() => void reloadProfile()}
              data-testid={`agent-apm-stale-reload-${profile.id}`}
            >
              Reload
            </button>
          }
        >
          <span>
            This profile changed since you opened it (now v{staleNowVersion}) — reload to see the
            change
          </span>
        </Alert>
      ) : null}
      {patch.isError ? (
        <ProblemCode error={patch.error} testid={`agents-apm-problem-${profile.id}`} />
      ) : null}
      <DigestHelp refValue={trimmedRef} targetValue={target} profileId={profile.id} />
    </form>
  );
}

/**
 * "How do I get this?" — the two commands proven in docs/compatibility/APM.md
 * ("Observed generated layout per target" + F2 finding) that compute a
 * package's lock digest inside the worker image. `<ref>` and `<target>` are
 * filled from the form's current values so the block is copy-paste runnable
 * as soon as both fields are set. The copy button uses
 * `navigator.clipboard.writeText` only; jsdom and non-secure-context browsers
 * lack the API, so it is guarded and the button degrades to no-op.
 *
 * A plain warning accompanies the block: the digest is not a label the server
 * can resolve at launch time — it pins the exact content, and a moved tag
 * (a force-push that keeps the name) fails closed, refusing the staging.
 */
export function DigestHelp({
  refValue,
  targetValue,
  profileId,
}: {
  refValue: string;
  targetValue: "claude" | "codex" | "agent-skills";
  profileId: string;
}) {
  const [copied, setCopied] = useState(false);
  const displayRef = refValue || "owner/repo#tag";
  const displayTarget = targetValue;

  const commandBlock = [
    `printf 'name: x\\nversion: 0.1.0\\ndescription: x\\ndependencies:\\n  apm:\\n    - ${displayRef}\\n' > apm.yml`,
    `docker run --rm -v "$PWD":/w -w /w --entrypoint sh ghcr.io/dbirks/communication-worker:main -c 'PATH=/opt/apm:$PATH apm install --target ${displayTarget} && sha256sum apm.lock.yaml'`,
  ].join("\n");

  function copy() {
    // Guard: jsdom has no clipboard; non-secure-context browsers also lack it.
    if (!navigator.clipboard) return;
    void navigator.clipboard.writeText(commandBlock).then(
      () => {
        setCopied(true);
        setTimeout(() => setCopied(false), 2000);
      },
      () => {},
    );
  }

  return (
    <details className="px-[10px] pb-[6px]" data-testid={`agents-digest-help-${profileId}`}>
      <summary
        className="cursor-pointer font-mono text-[10.5px] text-muted"
        data-testid={`agents-digest-help-toggle-${profileId}`}
      >
        How do I get this?
      </summary>
      <p className="pt-1 text-[11.5px] text-muted">
        The digest pins the exact skills a lockfile describes; a moved tag fails closed and staging
        refuses — it does not silently restage new content.
      </p>
      <div
        className="mt-1 flex items-start gap-1"
        data-testid={`agents-digest-help-block-${profileId}`}
      >
        <pre className="min-w-0 flex-1 overflow-x-auto rounded-[8px] border border-line bg-fill px-[10px] py-[6px] font-mono text-[10.5px] whitespace-pre text-ink">
          {commandBlock}
        </pre>
        <button
          className="ds-btn ds-btn--ghost ds-btn--compact"
          type="button"
          disabled={!navigator.clipboard}
          onClick={copy}
          data-testid={`agents-digest-help-copy-${profileId}`}
          title={navigator.clipboard ? "Copy commands" : "Clipboard not available in this context"}
        >
          {copied ? "Copied" : "Copy"}
        </button>
      </div>
    </details>
  );
}
