/**
 * Which agent the chip starts on (ADR-0086).
 *
 * A project may name a default agent profile; a person may also have picked an
 * agent here before. The one rule the agent chip follows in every composer
 * (`HomePrompt`, `NewChatPane`) is:
 *
 * 1. the choice this person last made in this project — it is theirs, and a
 *    project default never overwrites a pick they already made;
 * 2. on `communication local`, once its catalog has loaded, the first profile
 *    by agent readiness: `acp_ok`, then an installed agent, with
 *    `not_installed` last;
 * 3. otherwise the project's default profile, but only while that profile is
 *    still offered: a profile deleted server-side clears the project's own row,
 *    and a profile that simply is not in this list anymore cannot be chosen;
 * 4. else the first profile of the list.
 *
 * Null only when there is no profile to pick at all — nothing is invented.
 */
import { useQuery } from "@tanstack/react-query";
import { isMap, isSeq, parseDocument, type Document, type YAMLMap } from "yaml";
import { updateConfig, type OpResult } from "./pipeline/graphDoc";
import { apiFetch } from "../api/client";
import type { components } from "../api/schema";
import type { AgentProfile } from "../api/types";
import { localAgentsKey, useIsLocalProfile } from "../components/local/AgentsCard";

/** The profile's id when the list really carries it, else null. */
function offered(profiles: AgentProfile[], id: string | null | undefined): string | null {
  if (!id) return null;
  return profiles.some((profile) => profile.id === id) ? id : null;
}

type LocalAgent = components["schemas"]["LocalAgent"];
type LocalAgentList = components["schemas"]["LocalAgentList"];

export interface DefaultAgentChoice {
  /** The stored pick for this project (localStorage), or null. */
  stored: string | null | undefined;
  /** `project.default_agent_profile_id`, or null when the project names none. */
  projectDefault: string | null | undefined;
  /** The profiles the chip may offer. */
  profiles: AgentProfile[];
  /** Whether this replica is `communication local`. */
  local?: boolean;
  /** The same local-agent catalog the Agents card reads. Undefined means not loaded yet. */
  localAgents?: LocalAgent[];
}

/** A profile's position in the local-mode preference order. Unknown launchers
 * are not called installed: they stay ahead of a proven `not_installed` row,
 * but behind an agent discovery actually found on this machine. */
function localProfileRank(profile: AgentProfile, agents: Map<string, LocalAgent>): number {
  const agent = agents.get(profile.launcher_id);
  if (!agent) return 2;
  if (agent.state === "acp_ok") return 0;
  if (agent.state === "not_installed") return 3;
  if (agent.state === "acp_unknown") return 2;
  // `found` and `acp_failed` both prove that the harness/adapter is on disk;
  // neither is ready, but both are preferable to a missing installation.
  return 1;
}

/** The id the agent chip starts on, per the order above. A stored pick always
 * wins. In local mode, with the catalog loaded, the project default is not a
 * promise that the agent can start here: choose the first profile by readiness
 * instead, preserving profile-list order within each readiness tier. */
export function pickDefaultAgent({
  stored,
  projectDefault,
  profiles,
  local = false,
  localAgents,
}: DefaultAgentChoice): string | null {
  const storedChoice = offered(profiles, stored);
  if (storedChoice) return storedChoice;

  if (local && localAgents !== undefined) {
    const agents = new Map(localAgents.map((agent) => [agent.id, agent]));
    const first = profiles
      .map((profile, index) => ({ profile, index, rank: localProfileRank(profile, agents) }))
      .sort((a, b) => a.rank - b.rank || a.index - b.index)[0];
    if (first) return first.profile.id;
  }

  return offered(profiles, projectDefault) ?? profiles[0]?.id ?? null;
}

/** Resolve the composer's default from the deployment and the local catalog.
 * The query deliberately uses the Agents card's key and endpoint (the same
 * read as `useLocalAgents`). It is disabled until the providers read says local
 * mode: a team replica does not mount `/api/v1/local/agents`, and must retain
 * the project-default behaviour without making a doomed request. */
export function useDefaultAgent(choice: DefaultAgentChoice): string | null {
  const local = useIsLocalProfile();
  const agents = useQuery<LocalAgentList>({
    queryKey: localAgentsKey(0),
    queryFn: () => apiFetch<LocalAgentList>("/api/v1/local/agents"),
    enabled: local,
  });
  return pickDefaultAgent({
    ...choice,
    local,
    localAgents: agents.data?.agents,
  });
}

/** The localStorage key carrying this person's agent pick for one project —
 * one browser's memory, never a server fact. */
export function homeAgentKey(projectId: string): string {
  return `communication.home.agent.${projectId}`;
}

/** The pick stored for a project, or null (private mode reads as "never
 * chosen here", which is what it is). */
export function storedAgentChoice(projectId: string): string | null {
  if (!projectId) return null;
  try {
    return localStorage.getItem(homeAgentKey(projectId));
  } catch {
    return null;
  }
}

/** Store a pick for a project. A storage that refuses (private mode) keeps the
 * choice in component state only, which is the behaviour before it was stored. */
export function rememberAgentChoice(projectId: string, profileId: string): void {
  if (!projectId) return;
  try {
    localStorage.setItem(homeAgentKey(projectId), profileId);
  } catch {
    /* nothing to do: the pick lives for this box */
  }
}

/**
 * The profile a step the editor just added starts on (ADR-0086): the project's
 * default agent, written into the new step only when that step names no profile
 * yet — which is what `addNode`'s skeleton always leaves. An existing step, or
 * a document where the named step already carries one, is returned untouched:
 * this is a starting value, never an overwrite.
 *
 * The result's `changed` list is the adding op's own, so what the canvas selects
 * after the add is unchanged by this write.
 */
export function withProjectDefaultAgent(
  result: OpResult,
  kind: string,
  profileId: string | null,
): OpResult {
  if (!result.ok || kind !== "agent.acp" || !profileId || result.changed.length === 0) {
    return result;
  }
  const [addedId] = result.changed;
  if (stepNamesProfile(result.text, addedId)) return result;
  const written = updateConfig(result.text, addedId, { profile: profileId });
  return written.ok ? { ok: true, text: written.text, changed: result.changed } : result;
}

/** Does the step with this id already name a `config.profile`? Read off the
 * document itself (ids are unique across every scope of a pipeline document),
 * never off a guess. */
export function stepNamesProfile(text: string, id: string): boolean {
  let doc: Document;
  try {
    doc = parseDocument(text);
  } catch {
    return true; // cannot read it: change nothing
  }
  if (doc.errors.length > 0) return true;
  const found = findStep(doc.contents, id);
  if (!isMap(found)) return false;
  const profile = (found.get("config") as YAMLMap | undefined)?.get("profile");
  return typeof profile === "string" ? profile.trim() !== "" : profile != null;
}

/** Depth-first search of every `nodes` collection for the step with this id. */
function findStep(value: unknown, id: string): YAMLMap | null {
  if (isMap(value)) {
    const map = value as YAMLMap;
    if (map.get("id") === id && map.get("kind") != null) return map;
    for (const key of ["spec", "nodes", "body", "config"]) {
      const nested = findStep(map.get(key), id);
      if (nested) return nested;
    }
    return null;
  }
  if (isSeq(value)) {
    for (const item of value.items) {
      const nested = findStep(item, id);
      if (nested) return nested;
    }
  }
  return null;
}
