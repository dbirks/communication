/**
 * Studio.tsx — the Workflow Editor page (`/factory/:pipelineId`,
 * `/p/:projectId/factory/:pipelineId`, and legacy `/workflows/:pipelineId/drafts/:draftId`).
 *
 * Full-bleed LR canvas with floating ToolIsland, top-right Versions / Try it /
 * Make live / "…" controls, debounced 800ms autosave, TopBarLeft breadcrumb &
 * draft status, Box select → WrapPanel → GoalFrame, AgentStepCard, `?run=`
 * live-run canvas overlay with VerdictStack, and synthetic Trigger node.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useQueries, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearchParams } from "react-router";
import {
  IconCheck,
  IconChevronDown,
  IconDots,
  IconPlayerPlay,
  IconPlayerStopFilled,
  IconX,
} from "@tabler/icons-react";
import { parse as parseYaml } from "yaml";
import { apiFetch, ApiError, problemOf } from "../api/client";
import { useActorNames } from "../api/actors";
import { useMe, useProject, queryKeys } from "../api/queries";
import {
  useCreateDraft,
  useDeleteDraft,
  useDraft,
  usePipeline,
  usePipelineDrafts,
  usePublishDraft,
  useRevision,
  useValidateDraft,
} from "../api/pipelines";
import { useCancelRun, useRun, useRunNodes } from "../api/runs";
import { useRunEvents } from "../api/runEvents";
import {
  viewNodeExecution,
  viewRevisionSummary,
  viewRun,
  viewValidate,
  viewDraftSummary,
} from "../api/m4view";
import type { Draft, NodeExecutionDetail, PipelineRevision } from "../api/types";
import type {
  NodeExecutionSummary,
  PipelineDraftSummary,
  PipelineRevisionSummary,
  ValidateBody,
} from "../lib/pipeline/contract";
import { hasLibraryRole, LIBRARY_READ_ONLY_NOTE } from "../lib/pipeline/authoring";
import {
  isScopeKind,
  scopeBody,
  type DefinitionDocument,
  type DefinitionNode,
} from "../lib/pipeline/definition";
import {
  addNode,
  deleteNode,
  findNode,
  parseGraph,
  unwrapScope,
  type GraphEdge,
  type GraphModel,
  type OpResult,
  type ScopePath,
} from "../lib/pipeline/graphDoc";
import { projectRun } from "../lib/pipeline/runEvents";
import { withProjectDefaultAgent } from "../lib/defaultAgent";
import { semanticDiff } from "../lib/pipeline/semanticDiff";
import { iterationFromLabel, overlays } from "../lib/pipeline/workbench";
import { duplicateNode } from "../lib/pipeline/duplicateNode";
import { shortId } from "../lib/format";
import { routes } from "../lib/routes";
import { useScope } from "../lib/scope";
import { RUN_STATE, SHORT_WORD, STATES, stateOf, type StateName } from "../components/ds/states";
import { FormError, ProblemBanner, Spinner } from "../components/Feedback";
import { ProjectUnavailable } from "../components/ProjectUnavailable";
import { TopBarLeft, TOP_BAR_LEFT_SLOT_ID } from "../components/shell/TopBarSlot";
import { StartRunDialog } from "../components/home/StartRunDialog";
import { YamlView } from "../components/workflows/YamlView";
import { UsedInPanel } from "../components/workflows/UsedIn";
import { UseInRepoDialog } from "../components/workflows/UseInRepoDialog";
import { InputsTab } from "../components/workflows/inputs/InputsTab";
import { TriggersDialog } from "../components/workflows/TriggersDialog";
import { usePipelineRuns, useUsedIn } from "./workflow/useUsedIn";
import { StudioCanvas, type UiLayout } from "../components/studio/StudioCanvas";
import { StudioInspector } from "../components/studio/StudioInspector";
import { AmbiguityDialog } from "../components/studio/AmbiguityDialog";
import { AgentStepCard } from "../components/studio/AgentStepCard";
import { StepBesideCard } from "../components/studio/StepBesideCard";
import { RunTray, type TrayTab } from "../components/studio/RunTray";
import { VersionsPanel } from "../components/studio/VersionsPanel";
import { YamlEditPanel } from "../components/studio/YamlEditPanel";
import { ValidatePanel } from "../components/m4/ValidatePanel";
import type { CanvasTool } from "../components/studio/ToolIsland";
import { ProposalBar } from "../components/studio/proposal/ProposalBar";
import { ProposalReview } from "../components/studio/proposal/ProposalReview";
import { proposalDiff } from "../components/studio/proposal/proposalDiff";
import { draftProposalErrorOf, useDraftProposal } from "../api/draftProposals";
import { applyProposal, type ProposalOp } from "../lib/pipeline/proposalOps";
import { setDraftAskHandler } from "../lib/draftAsk";
import {
  connectOp,
  canConnectOf,
  disconnectEdgeOp,
  insertOnEdgeOp,
  isAmbiguousOp,
  toJsDocument,
  uiLayoutOfText,
  useStudioDraft,
} from "../components/studio/useStudioDraft";
import { useStudioTriggers } from "../components/studio/useStudioTriggers";
import {
  readGoal,
  updateUntilGoal,
  verdictStepId,
  wrapInUntil,
  wrapSideBySide,
  type GoalSpec,
} from "../components/studio/wrap/wrapModel";
import { runStatusLabel } from "../components/studio/wrap/GoalFrame";
import {
  verdictForState,
  verdictWords,
  type VerdictKind,
  type VerdictRound,
} from "../components/studio/wrap/VerdictStack";

function useIsNarrow(query = "(max-width: 767px)"): boolean {
  const [narrow, setNarrow] = useState<boolean>(() =>
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia(query).matches
      : false,
  );
  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mq = window.matchMedia(query);
    const onChange = () => setNarrow(mq.matches);
    onChange();
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, [query]);
  return narrow;
}

/** Whether `#top-bar-left-slot` exists in the mounted Shell; falls back to an inline bar in isolated tests. */
function useHasTopBarSlot(): boolean {
  const [hasSlot, setHasSlot] = useState<boolean>(() =>
    typeof document !== "undefined"
      ? Boolean(document.getElementById(TOP_BAR_LEFT_SLOT_ID))
      : false,
  );
  useEffect(() => {
    const sync = () =>
      setHasSlot(Boolean(document.getElementById(TOP_BAR_LEFT_SLOT_ID)?.isConnected));
    sync();
    const observer = new MutationObserver(sync);
    observer.observe(document.body, { childList: true, subtree: true });
    return () => observer.disconnect();
  }, []);
  return hasSlot;
}

const EMPTY_MODEL: GraphModel = { nodes: [], edges: [] };
const AUTOSAVE_DEBOUNCE_MS = 800;

function nodeConfigOf(doc: unknown, model: GraphModel, nodeId: string): Record<string, unknown> {
  const node = findNode(model, nodeId);
  if (!node || !doc || typeof doc !== "object") return {};
  let cur: unknown = doc;
  for (const part of node.pointer.split("/")) {
    if (part === "") continue;
    cur = Array.isArray(cur) ? cur[Number(part)] : (cur as Record<string, unknown> | null)?.[part];
    if (cur === null || cur === undefined) return {};
  }
  if (!cur || typeof cur !== "object" || Array.isArray(cur)) return {};
  const cfg = (cur as Record<string, unknown>).config;
  return cfg && typeof cfg === "object" && !Array.isArray(cfg)
    ? (cfg as Record<string, unknown>)
    : {};
}

function scopeIterationIndex(instanceKey: string, scopeId: string): number | null {
  const re = new RegExp(`/${scopeId}\\[(\\d+)\\]`);
  const m = re.exec(instanceKey);
  return m ? Number(m[1]) : null;
}

/** Node statuses that have closed the round: after these there IS a verdict. */
const VERDICT_STEP_CLOSED = new Set(["succeeded", "failed", "skipped", "cancelled", "interrupted"]);

/** The scope's OWN row (`/build_loop`, or `/outer[2]/inner` for a nested one) —
 * the row that says what became of the loop, as opposed to the rows of the
 * rounds it ran. `overlays` rolls a scope's state up from its children, so a
 * loop that ran three clean rounds and then gave up on its own goal rolls up
 * `done`; only this row knows the goal was never met. */
function scopeOwnRow(
  rows: readonly NodeExecutionSummary[],
  scopeId: string,
): NodeExecutionSummary | undefined {
  return rows.find((row) => row.node_instance_key.split("/").at(-1) === scopeId);
}

function parseJudgeOutput(
  outputs: unknown,
): { verdict: "met" | "not_yet"; reason?: string } | null {
  if (!outputs || typeof outputs !== "object" || Array.isArray(outputs)) return null;
  const text = (outputs as Record<string, unknown>).text;
  if (typeof text !== "string") return null;
  const lines = text.trim().split(/\r?\n/);
  const first = lines[0]?.trim() ?? "";
  const rest = lines.slice(1).join(" ").trim();
  if (first.includes("GOAL_MET")) {
    return { verdict: "met", ...(rest ? { reason: rest } : {}) };
  }
  if (first.includes("NOT_YET")) {
    return { verdict: "not_yet", ...(rest ? { reason: rest } : {}) };
  }
  return null;
}

/** Failed-draft fallback title when the draft cannot be loaded. */
function StudioFailureTitle({
  pipelineName,
  pipelineFolder,
}: {
  pipelineName: string | null;
  pipelineFolder: string | null;
}) {
  const scope = useScope();
  return (
    <header
      className="flex flex-wrap items-center gap-x-[8px] gap-y-[8px] border-b border-line bg-surface px-4 py-2 md:flex-nowrap"
      data-testid="studio-header"
    >
      <nav
        aria-label="Breadcrumb"
        className="flex min-w-0 max-w-full items-center gap-[6px]"
        data-testid="studio-breadcrumb"
      >
        <Link
          to={routes.factory(scope)}
          className="shrink-0 font-mono text-[12px] text-muted underline decoration-line underline-offset-2 hover:text-ink"
          data-testid="studio-breadcrumb-workflows"
        >
          Factory
        </Link>
        <span aria-hidden="true" className="shrink-0 font-mono text-[12px] text-faint">
          /
        </span>
        {pipelineName && pipelineFolder ? (
          <>
            <span
              className="min-w-0 truncate font-mono text-[12px] text-muted"
              data-testid="studio-breadcrumb-folder"
            >
              {pipelineFolder}
            </span>
            <span aria-hidden="true" className="shrink-0 font-mono text-[12px] text-faint">
              /
            </span>
          </>
        ) : null}
      </nav>
      <h1
        className="min-w-0 flex-[1_1_100%] text-[15px] font-semibold [overflow-wrap:anywhere] md:flex-1 md:max-w-max"
        data-testid="studio-title"
        title={pipelineName ?? "Workflow draft"}
      >
        {pipelineName ?? "Workflow draft"}
      </h1>
    </header>
  );
}

/** Lazy UsedIn panel wrapper so the project/assignment fan-out only fires when ?panel=used-in is open. */
function StudioUsedInDrawer({
  pipelineId,
  revisionRows,
  newestPublished,
  newestPublishedId,
}: {
  pipelineId: string;
  revisionRows: PipelineRevisionSummary[];
  newestPublished: PipelineRevisionSummary | null;
  newestPublishedId: string | null;
}) {
  const usedIn = useUsedIn(pipelineId);
  return (
    <UsedInPanel
      groups={usedIn.groups}
      loading={usedIn.loading}
      error={usedIn.error}
      onRetry={usedIn.retry}
      failure={usedIn.failure}
      retrying={usedIn.fetching}
      revisions={revisionRows.map((row) => ({
        id: row.id,
        revision_number: row.revision_number,
        revision_digest: row.revision_digest,
        version_label: row.version_label,
        status: row.status,
      }))}
      newestPublished={newestPublished}
      newestPublishedId={newestPublishedId}
    />
  );
}

/** Lazy InputsTab wrapper so the project/assignment fan-out only fires when ?panel=inputs is open. */
function StudioInputsDrawer({
  pipelineId,
  slug,
  canAuthor,
  revision,
  revisionLoading,
  revisionError,
  onRevisionRetry,
  openDraft,
}: {
  pipelineId: string;
  slug: string;
  canAuthor: boolean;
  revision: PipelineRevision | undefined;
  revisionLoading: boolean;
  revisionError: unknown;
  onRevisionRetry: () => void;
  openDraft: PipelineDraftSummary | null;
}) {
  const usedIn = useUsedIn(pipelineId);
  return (
    <InputsTab
      pipelineId={pipelineId}
      slug={slug}
      canAuthor={canAuthor}
      revision={revision}
      revisionLoading={revisionLoading}
      revisionError={revisionError}
      onRevisionRetry={onRevisionRetry}
      openDraft={openDraft}
      groups={usedIn.groups}
      groupsLoading={usedIn.loading}
      groupsError={usedIn.error}
      embedded
    />
  );
}

export function StudioPage() {
  const { pipelineId = "", draftId: routeDraftId } = useParams();
  const [searchParams, setSearchParams] = useSearchParams();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const scope = useScope();
  const project = useProject(scope ?? "");
  // ADR-0086: the profile a step this editor adds starts on. All scope has no
  // project to ask, and deleting a profile clears every project that named it
  // (`ON DELETE SET NULL`, migration 00036), so the project's own read is the
  // fact here — no second list is consulted. A step that already names a
  // profile is never overwritten (see `withProjectDefaultAgent`).
  const defaultAgentProfileId = project.data?.default_agent_profile_id ?? null;
  const explicitDraftId = routeDraftId ?? searchParams.get("draft") ?? "";
  const panelParam = searchParams.get("panel");
  const runParam = searchParams.get("run") ?? "";

  const me = useMe();
  const { actorLabel } = useActorNames(scope ?? undefined);
  const pipeline = usePipeline(pipelineId);
  const drafts = usePipelineDrafts(pipelineId, !explicitDraftId);
  const draftId =
    explicitDraftId ||
    drafts.data?.drafts.find(
      (item) => item.edited_by === me.data?.id && item.status !== "published",
    )?.id ||
    "";
  const draft = useDraft(draftId);
  const newestSummary =
    pipeline.data?.revisions?.find((revision) => revision.status === "published") ?? null;
  const newestRevision = useRevision(newestSummary?.revision_digest ?? "");
  const studio = useStudioDraft(draftId, newestRevision.data?.document_text);
  const createDraft = useCreateDraft(pipelineId);
  const deleteDraft = useDeleteDraft(pipelineId);
  const validate = useValidateDraft(draftId, pipelineId);
  const publish = usePublishDraft(draftId);

  // Version-viewing state (clicking a version in Versions panel)
  const [viewingDigest, setViewingDigest] = useState<string | null>(null);
  const viewingRevision = useRevision(viewingDigest ?? "");

  // Run-state mode (?run=<runId>)
  const runQuery = useRun(runParam);
  const runNodesQuery = useRunNodes(runParam);
  const cancelRun = useCancelRun(runParam ?? "");
  const runEvents = useRunEvents(runParam, runQuery.data?.project_id ?? scope ?? "");
  const runRevision = useRevision(runParam ? (runQuery.data?.pipeline_revision_id ?? "") : "");

  // Synthetic Trigger node data
  const triggers = useStudioTriggers(pipelineId, pipeline.isSuccess && !runParam);
  const [triggersDialogOpen, setTriggersDialogOpen] = useState(false);

  // Versions run counts (fetched when Versions panel is open)
  const versionsOpen = panelParam === "versions";
  const pipelineRunsQuery = usePipelineRuns(versionsOpen ? pipelineId : "");
  const runCountsByDigest = useMemo(() => {
    if (!pipelineRunsQuery.isSuccess) return undefined;
    const map = new Map<string, number>();
    for (const run of pipelineRunsQuery.data.runs) {
      map.set(run.revision_digest, (map.get(run.revision_digest) ?? 0) + 1);
    }
    return map;
  }, [pipelineRunsQuery.isSuccess, pipelineRunsQuery.data]);

  // First-edit draft creation
  const creatingDraft = useRef(false);
  const saveFirstEdit = useRef(false);
  const [createFailure, setCreateFailure] = useState<unknown>(null);
  useEffect(() => {
    if (
      runParam ||
      draftId ||
      explicitDraftId ||
      !pipeline.data ||
      !drafts.data ||
      !me.data ||
      creatingDraft.current ||
      createFailure
    )
      return;
    if (newestSummary && (!newestRevision.data || !studio.dirty)) return;
    if (!hasLibraryRole(me.data)) return;
    creatingDraft.current = true;
    saveFirstEdit.current = studio.dirty;
    const body = newestRevision.data
      ? { from_revision_id: newestRevision.data.id }
      : {
          document_yaml: `apiVersion: communication.dev/v1alpha1\nkind: Pipeline\nmetadata:\n  name: ${pipeline.data.slug}\nspec:\n  nodes: []\n`,
        };
    void createDraft
      .mutateAsync(body)
      .then((created) => {
        setSearchParams(
          (current) => {
            const next = new URLSearchParams(current);
            next.set("draft", created.id);
            return next;
          },
          { replace: true },
        );
      })
      .catch((error: unknown) => setCreateFailure(error));
  }, [
    runParam,
    draftId,
    explicitDraftId,
    pipeline.data,
    drafts.data,
    me.data,
    newestSummary,
    newestRevision.data,
    studio.dirty,
    createDraft,
    setSearchParams,
    createFailure,
  ]);

  useEffect(() => {
    if (!saveFirstEdit.current || !draftId || !draft.data || !studio.savedVersion || !studio.dirty)
      return;
    saveFirstEdit.current = false;
    void studio.save();
  }, [draftId, draft.data, studio.savedVersion, studio.dirty, studio.save]);

  // Selection, tools & panels state
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [tool, setTool] = useState<CanvasTool>("select");
  const [fullInspectorForId, setFullInspectorForId] = useState<string | null>(null);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  const moreMenuRef = useRef<HTMLDivElement | null>(null);
  const [tryItOpen, setTryItOpen] = useState(false);
  const [useDialogOpen, setUseDialogOpen] = useState(false);

  const [validateOpen, setValidateOpen] = useState(false);
  const [validateOutcome, setValidateOutcome] = useState<ValidateBody | null>(null);
  const [validateFailure, setValidateFailure] = useState<unknown>(null);
  const [publishNote, setPublishNote] = useState<string | null>(null);
  const [publishFailure, setPublishFailure] = useState<unknown>(null);
  const [opError, setOpError] = useState<string | null>(null);
  const [highlight, setHighlight] = useState<string[]>([]);
  // 1d: an assistant proposal shown as ghosts on the canvas (nothing saved
  // until Apply). `baseText` is the saved draft it was made against.
  const [proposal, setProposal] = useState<{
    request: string;
    baseText: string;
    pending: boolean;
    error: string | null;
  } | null>(null);
  const [reviewOpen, setReviewOpen] = useState(false);
  const [reviewFocus, setReviewFocus] = useState<string | null>(null);
  const [focusNodeId, setFocusNodeId] = useState<string | null>(null);
  // 1a: "Wrap in…" on a single step's card opens the wrap card for that step.
  const [wrapOne, setWrapOne] = useState(false);
  const selectionKey = selectedIds.join("|");
  useEffect(() => {
    setWrapOne(false);
  }, [selectionKey]);
  const draftProposal = useDraftProposal();
  const [ambiguity, setAmbiguity] = useState<{
    title: string;
    reasons: string[];
    rerun: () => void;
  } | null>(null);

  const phone = useIsNarrow("(max-width: 767px)");
  const hasTopBarSlot = useHasTopBarSlot();

  // Close overflow menu on outside click / Esc
  useEffect(() => {
    if (!moreMenuOpen) return;
    const onPointerDown = (event: Event) => {
      const target = event.target as Node | null;
      if (moreMenuRef.current?.contains(target)) return;
      setMoreMenuOpen(false);
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") setMoreMenuOpen(false);
    };
    document.addEventListener("pointerdown", onPointerDown, true);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown, true);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [moreMenuOpen]);

  // Escape closes the Versions panel (desktop card and phone sheet alike).
  useEffect(() => {
    if (!versionsOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented) setPanel(null);
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [versionsOpen, setPanel]);

  const canAuthor = hasLibraryRole(me.data);
  const status = draft.data?.status ?? "draft";
  const isViewingRun = Boolean(runParam);
  const isViewingHistory = Boolean(viewingDigest);
  const readOnly = !canAuthor || status === "published" || isViewingRun || isViewingHistory;

  // Debounced 800ms autosave
  useEffect(() => {
    if (
      !draftId ||
      readOnly ||
      !studio.dirty ||
      studio.conflict !== null ||
      studio.saveError !== null ||
      studio.savedVersion <= 0 ||
      studio.saving ||
      proposal !== null
    ) {
      return;
    }
    const timer = window.setTimeout(() => {
      void studio.save();
    }, AUTOSAVE_DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [
    draftId,
    readOnly,
    studio.dirty,
    studio.text,
    studio.layout,
    studio.conflict,
    studio.saveError,
    studio.savedVersion,
    studio.saving,
    studio.save,
    proposal,
  ]);

  // 1d: ⌘K is the one way to ask for a change to this draft. While a draft is
  // open for editing, Quick chat hands "Change this workflow" requests here.
  const askDraftRef = useRef<(request: string) => void>(() => {});
  askDraftRef.current = (request: string) => {
    if (!draftId || readOnly) return;
    if (studio.dirty || studio.saving) {
      setProposal({
        request,
        baseText: studio.text,
        pending: false,
        error: "Your last edit is still saving. Ask again in a moment.",
      });
      return;
    }
    const baseText = studio.text;
    setReviewOpen(false);
    setReviewFocus(null);
    setProposal({ request, baseText, pending: true, error: null });
    draftProposal.mutate(
      { draftId, version: studio.savedVersion, instruction: request },
      {
        onSuccess: (data) => {
          const result = applyProposal(baseText, data.op as ProposalOp);
          if (!result.ok) {
            const message = "error" in result ? result.error : result.reasons.join("; ");
            setProposal((p) => (p ? { ...p, pending: false, error: message } : p));
            return;
          }
          const applied = studio.apply(() => ({
            ok: true,
            text: result.text,
            changed: data.node_ids,
          }));
          if (!applied.ok) {
            setProposal((p) =>
              p ? { ...p, pending: false, error: "The proposal no longer fits this draft." } : p,
            );
            return;
          }
          setHighlight(data.node_ids);
          setProposal((p) => (p ? { ...p, pending: false } : p));
        },
        onError: (err) =>
          setProposal((p) => (p ? { ...p, pending: false, error: draftProposalErrorOf(err) } : p)),
      },
    );
  };
  const canAskDraft = Boolean(draftId) && !readOnly && proposal === null;
  const proposalShown = proposal !== null && !proposal.pending && !proposal.error;
  const proposalDiffResult = useMemo(
    () => (proposal && proposalShown ? proposalDiff(proposal.baseText, studio.text) : null),
    [proposal, proposalShown, studio.text],
  );
  // Phone (review 1, F22): the review sheet and proposal bar leave a strip of
  // canvas; bring the first changed step into it when a proposal opens.
  const firstChangedId =
    proposalDiffResult?.added[0]?.id ?? proposalDiffResult?.edited[0]?.id ?? null;
  useEffect(() => {
    if (phone && firstChangedId) setFocusNodeId(firstChangedId);
  }, [phone, firstChangedId]);
  const proposalGhosts = useMemo(() => {
    if (!proposalDiffResult) return undefined;
    const out: Record<string, "proposed" | "edited"> = {};
    for (const step of proposalDiffResult.added) out[step.id] = "proposed";
    for (const step of proposalDiffResult.edited) out[step.id] = "edited";
    return out;
  }, [proposalDiffResult]);
  useEffect(() => {
    if (!canAskDraft) return;
    setDraftAskHandler((request) => askDraftRef.current(request));
    return () => setDraftAskHandler(null);
  }, [canAskDraft]);

  // Active canvas document / model (run pinned revision > viewed historical revision > draft)
  const runDocumentText = runRevision.data?.document_text ?? "";
  const runParse = useMemo(
    () => (isViewingRun && runDocumentText ? parseGraph(runDocumentText) : null),
    [isViewingRun, runDocumentText],
  );
  const viewDocumentText = viewingRevision.data?.document_text ?? "";
  const viewParse = useMemo(
    () => (isViewingHistory && viewDocumentText ? parseGraph(viewDocumentText) : null),
    [isViewingHistory, viewDocumentText],
  );

  const parse = studio.parse;
  const parseOk = isViewingRun
    ? (runParse?.ok ?? true)
    : isViewingHistory
      ? (viewParse?.ok ?? true)
      : parse.ok;
  const model: GraphModel = isViewingRun
    ? runParse?.ok
      ? runParse.model
      : EMPTY_MODEL
    : isViewingHistory
      ? viewParse?.ok
        ? viewParse.model
        : EMPTY_MODEL
      : parse.ok
        ? parse.model
        : (studio.lastGood?.model ?? EMPTY_MODEL);

  const documentObj: unknown = useMemo(() => {
    if (isViewingRun) {
      return runRevision.data?.canonical_document ?? toJsDocument(runDocumentText);
    }
    if (isViewingHistory) {
      return viewingRevision.data?.canonical_document ?? toJsDocument(viewDocumentText);
    }
    return parse.ok ? toJsDocument(studio.text) : (studio.lastGood?.document ?? null);
  }, [
    isViewingRun,
    runRevision.data,
    runDocumentText,
    isViewingHistory,
    viewingRevision.data,
    viewDocumentText,
    parse.ok,
    studio.text,
    parse.ok ? null : studio.lastGood,
  ]);

  const activeLayout: UiLayout = useMemo(() => {
    if (isViewingRun) {
      return (
        (runRevision.data?.ui_layout as unknown as UiLayout) ?? uiLayoutOfText(runDocumentText)
      );
    }
    if (isViewingHistory) {
      return (
        (viewingRevision.data?.ui_layout as unknown as UiLayout) ?? uiLayoutOfText(viewDocumentText)
      );
    }
    return studio.layout;
  }, [
    isViewingRun,
    runRevision.data,
    runDocumentText,
    isViewingHistory,
    viewingRevision.data,
    viewDocumentText,
    studio.layout,
  ]);

  // Run projection + VerdictStack per GoalFrame scope
  const baseRun = useMemo(() => (runQuery.data ? viewRun(runQuery.data) : null), [runQuery.data]);
  const baseRunNodes = useMemo(
    () => (runNodesQuery.data?.node_executions ?? []).map(viewNodeExecution),
    [runNodesQuery.data],
  );
  const runProjection = useMemo(
    () =>
      isViewingRun ? projectRun({ run: baseRun, nodes: baseRunNodes }, runEvents.events) : null,
    [isViewingRun, baseRun, baseRunNodes, runEvents.events],
  );
  // Every `until` scope the viewed document declares — the wrapped ones and the
  // hand-written ones alike. `readGoal` recognizes a judge / command / contains
  // condition and names the goal KIND, which is the thing that picks the verdict
  // words ("goal met" / "passed" / "found"); a condition it does not recognize is
  // still a loop that ran rounds, and gets the generic words from the same
  // iteration data.
  const loopScopes = useMemo(() => {
    if (!isViewingRun || !documentObj || typeof documentObj !== "object") return [];
    const doc = documentObj as DefinitionDocument;
    type LoopScope = {
      id: string;
      kind: VerdictKind;
      maxRounds: number | null;
      verdictStepId: string | null;
    };
    const found: LoopScope[] = [];
    const walk = (nodes: DefinitionNode[]) => {
      for (const n of nodes) {
        if (n.kind === "until") {
          const goal = readGoal(n);
          const declared = (n.config as { maxIterations?: unknown } | undefined)?.maxIterations;
          found.push({
            id: n.id,
            kind: goal?.kind ?? "generic",
            maxRounds: goal?.maxRounds ?? (typeof declared === "number" ? declared : null),
            verdictStepId: verdictStepId(n),
          });
        }
        if (isScopeKind(n.kind)) walk(scopeBody(n));
      }
    };
    if (Array.isArray(doc.spec?.nodes)) walk(doc.spec.nodes);
    return found;
  }, [isViewingRun, documentObj]);

  // The canvas overlay for a run: one entry per DEFINITION node, not one per
  // execution row. `overlays` only knows the nodes the run produced rows for, so
  // a branch the run never reached (a skipped `until` body, everything after a
  // failed step) came back `undefined` and the box carried no glyph and no word
  // at all — colour-without-a-word is exactly what identity rule 06 forbids, and
  // "no state" is a state the reader has to be told. The un-produced boxes get
  // the workbench's own word for them (`not started`, the queued set's neutral
  // dot), the same one StepStrip and the scope picker print.
  const statusOverlay = useMemo(() => {
    if (!runProjection) return undefined;
    const filled: Record<string, { state: string; label: string; executionId: string | null }> =
      overlays(runProjection.nodes, {});
    for (const node of model.nodes) {
      if (filled[node.id] === undefined)
        filled[node.id] = { state: "queued", label: "not started", executionId: null };
    }
    // A goal frame speaks in its OWN goal's words, and counts its rounds once.
    // The workbench's scope label ("iteration 2 of 3") totals the rounds the run
    // has PRODUCED; the frame beside it declares the bound the step was written
    // with ("up to 3 rounds") — two numbers that answer two different questions,
    // printed two pixels apart. So the frame's line carries the goal's word for
    // this state and the round count against the DECLARED bound, and GoalFrame
    // puts the count on its bound line (`runStatusLabel`). A loop the run never
    // entered has no round to name, and keeps "not started".
    for (const loop of loopScopes) {
      if (loop.kind === "generic") continue;
      const overlay = filled[loop.id];
      if (!overlay) continue;
      const round = iterationFromLabel(overlay.label);
      if (round === null) continue;
      const verdict = verdictForState(overlay.state);
      const word =
        verdict !== null
          ? verdictWords(loop.kind)[verdict]
          : (SHORT_WORD[overlay.state as StateName] ?? overlay.label);
      filled[loop.id] = {
        ...overlay,
        label: runStatusLabel(word, round, loop.maxRounds ?? round),
      };
    }
    return filled;
  }, [runProjection, model, loopScopes]);

  // The verdict of each round, for every loop scope — including the hand-written
  // ones. The rounds are the loop's iteration rows; the round's verdict step (a
  // judge, a check command, the step whose output must contain the needle) says
  // what became of the round when the loop has one.
  const verdictStepExecutions = useMemo(() => {
    if (!isViewingRun || !runProjection || loopScopes.length === 0) return [];
    const wantedIds = new Set(
      loopScopes.map((g) => g.verdictStepId).filter((id): id is string => Boolean(id)),
    );
    return runProjection.nodes.filter(
      (exec) =>
        wantedIds.has(exec.node_id) && (exec.status === "succeeded" || exec.status === "failed"),
    );
  }, [isViewingRun, runProjection, loopScopes]);

  const verdictDetailQueries = useQueries({
    queries: verdictStepExecutions.map((exec) => ({
      queryKey: queryKeys.runNode(runParam, exec.id),
      queryFn: () => apiFetch<NodeExecutionDetail>(`/api/v1/runs/${runParam}/nodes/${exec.id}`),
      enabled: Boolean(runParam && exec.id),
    })),
  });

  const verdictsByScope = useMemo(() => {
    if (!isViewingRun || !runProjection || loopScopes.length === 0) return undefined;
    const outputsByExecId = new Map<string, Record<string, unknown> | null>();
    verdictStepExecutions.forEach((exec, idx) => {
      const detail = verdictDetailQueries[idx]?.data;
      const latestAttempt = detail?.attempts
        ?.slice()
        .sort((a, b) => a.attempt_number - b.attempt_number)
        .at(-1);
      outputsByExecId.set(
        exec.id,
        (latestAttempt?.outputs as Record<string, unknown> | null) ?? null,
      );
    });
    const out: Record<string, VerdictRound[]> = {};
    for (const scopeItem of loopScopes) {
      const scopeRows = runProjection.nodes.filter(
        (r) => scopeIterationIndex(r.node_instance_key, scopeItem.id) !== null,
      );
      const iterations = [
        ...new Set(
          scopeRows
            .map((r) => scopeIterationIndex(r.node_instance_key, scopeItem.id))
            .filter((n): n is number => n !== null && n >= 1),
        ),
      ].sort((a, b) => a - b);
      if (iterations.length === 0) continue;
      const maxIter = iterations[iterations.length - 1];
      const scopeOverallStatus = statusOverlay?.[scopeItem.id]?.state ?? "queued";
      // The loop's own row is the last word on the goal: a Repeat-until whose
      // rounds all ran cleanly but whose `passWhen` never held ends `failed`, and
      // the final round is then "not yet", never "goal met".
      const scopeOwnStatus = scopeOwnRow(runProjection.nodes, scopeItem.id)?.status ?? null;
      const rounds: VerdictRound[] = [];
      for (const n of iterations) {
        const exec: NodeExecutionSummary | undefined = scopeItem.verdictStepId
          ? scopeRows.find(
              (r) =>
                r.node_id === scopeItem.verdictStepId &&
                scopeIterationIndex(r.node_instance_key, scopeItem.id) === n,
            )
          : undefined;
        const outputs = exec ? outputsByExecId.get(exec.id) : null;
        const parsedJudge = parseJudgeOutput(outputs);
        let verdict: VerdictRound["verdict"];
        let reason: string | undefined = parsedJudge?.reason;
        if (parsedJudge) {
          verdict = parsedJudge.verdict;
        } else if (exec && !VERDICT_STEP_CLOSED.has(exec.status)) {
          // The round's verdict step has not answered yet — `pending` counts as
          // much as `running`: until it finishes there is no verdict to print,
          // and "× not yet" about a round still in flight says the loop gave up
          // before it ever looked.
          verdict = "running";
        } else if (n < maxIter) {
          verdict = "not_yet";
        } else if (scopeOwnStatus === "failed" || scopeOwnStatus === "cancelled") {
          verdict = "not_yet";
        } else if (scopeOwnStatus === "skipped") {
          verdict = "not_yet";
        } else if (scopeOwnStatus === "succeeded" && scopeOverallStatus === "done") {
          verdict = "met";
        } else if (
          exec?.status === "failed" ||
          exec?.status === "cancelled" ||
          exec?.status === "skipped"
        ) {
          verdict = "not_yet";
        } else if (scopeOverallStatus === "running" || !exec) {
          verdict = "running";
        } else if (scopeOwnStatus === null) {
          // No loop row to read the goal off — say "judging", not "met".
          verdict = "running";
        } else {
          verdict = "not_yet";
        }
        if (!reason && outputs && typeof outputs.reason === "string" && outputs.reason.trim()) {
          reason = outputs.reason.trim();
        } else if (!reason && exec?.failed_cause) {
          reason = exec.failed_cause;
        }
        rounds.push({ n, verdict, kind: scopeItem.kind, ...(reason ? { reason } : {}) });
      }
      if (rounds.length > 0) out[scopeItem.id] = rounds;
    }
    return out;
  }, [
    isViewingRun,
    runProjection,
    loopScopes,
    verdictStepExecutions,
    verdictDetailQueries,
    statusOverlay,
  ]);

  // 1c: the run tray's own state and the data it shows.
  const [trayTab, setTrayTab] = useState<TrayTab>("rounds");
  const [trayRound, setTrayRound] = useState<number | null>(null);
  const [trayCollapsed, setTrayCollapsed] = useState(false);
  const [trayHeight, setTrayHeight] = useState(() => {
    try {
      const saved = Number(window.localStorage.getItem("communication.editor.runTrayHeight"));
      return Number.isFinite(saved) && saved >= 120 ? saved : 240;
    } catch {
      return 240;
    }
  });
  const loopScopeIds = useMemo(() => new Set(loopScopes.map((l) => l.id)), [loopScopes]);
  const runTray = useMemo(() => {
    if (!isViewingRun || !runProjection?.run) return null;
    const run = runProjection.run;
    const state = STATES[stateOf(RUN_STATE[run.status] ?? "queued")];
    const tone: "running" | "done" | "failed" | "waiting" | "queued" =
      run.status === "running"
        ? "running"
        : run.status === "completed"
          ? "done"
          : run.status === "failed" || run.status === "cancelled" || run.status === "interrupted"
            ? "failed"
            : run.status === "waiting_human"
              ? "waiting"
              : "queued";
    const firstScope = verdictsByScope ? Object.values(verdictsByScope)[0] : undefined;
    const rounds = (firstScope ?? []).map((r) => ({
      round: r.n,
      verdict: (r.verdict === "met" ? "done" : r.verdict) as "not_yet" | "done" | "running",
      reason: r.reason ?? "",
    }));
    const started = run.started_at ? Date.parse(run.started_at) : NaN;
    const ended = run.finished_at ? Date.parse(run.finished_at) : Date.now();
    const secs = Number.isFinite(started)
      ? Math.max(0, Math.round((ended - started) / 1000))
      : null;
    const elapsed =
      secs === null ? null : secs >= 60 ? `${Math.floor(secs / 60)}m ${secs % 60}s` : `${secs}s`;
    const lastRound = rounds.at(-1);
    // README 1c: "round 2 of up to 3 · 1m 42s" (review 1, F17).
    const bound = loopScopes[0]?.maxRounds ?? null;
    const meta = [
      lastRound ? `round ${lastRound.round}${bound ? ` of up to ${bound}` : ""}` : null,
      elapsed,
    ]
      .filter(Boolean)
      .join(" · ");
    const log = runEvents.events
      .filter((event) => event.run_id === run.id || !event.run_id)
      .map((event) => {
        const payload = (event.payload ?? {}) as Record<string, unknown>;
        const step =
          typeof payload.node_id === "string"
            ? payload.node_id
            : typeof payload.node_instance_key === "string"
              ? (payload.node_instance_key.split("/").at(-1) ?? "")
              : "";
        const at = event.occurred_at
          ? new Date(event.occurred_at).toLocaleTimeString([], { hour12: false })
          : "";
        return { at, step, text: event.type.replace(/^run\./, "").replace(/[._]/g, " ") };
      });
    return {
      state: { glyph: state.glyph, word: state.word, tone },
      title: `Run ${shortId(run.id)}`,
      meta,
      rounds,
      log,
    };
  }, [isViewingRun, runProjection, verdictsByScope, runEvents.events, loopScopes]);
  // The tray collapses to its header when the run ends (README 1c).
  const runFinished = Boolean(
    runProjection?.run &&
    ["completed", "failed", "cancelled", "interrupted"].includes(runProjection.run.status),
  );
  useEffect(() => {
    if (runFinished) setTrayCollapsed(true);
  }, [runFinished]);

  const activeSelectedIds = useMemo(
    () => selectedIds.filter((id) => model.nodes.some((n) => n.id === id)),
    [selectedIds, model],
  );
  const selectedId = activeSelectedIds.length === 1 ? activeSelectedIds[0] : null;

  useEffect(() => {
    setFullInspectorForId((prev) => (prev === selectedId ? prev : null));
  }, [selectedId]);

  const selectOne = useCallback((id: string | null) => {
    setSelectedIds(id !== null ? [id] : []);
  }, []);

  const modelRef = useRef(model);
  modelRef.current = model;
  const selectMany = useCallback((ids: string[]) => {
    setSelectedIds((current) => {
      const alive = ids.filter((id) => modelRef.current.nodes.some((n) => n.id === id));
      const kept = current.filter((id) => alive.includes(id));
      return kept.length === alive.length && kept.every((id, i) => id === alive[i])
        ? current
        : alive;
    });
  }, []);

  function runOp(op: (text: string) => OpResult) {
    const result = studio.apply(op);
    if (result.ok) {
      setOpError(null);
      setSelectedIds(result.changed[0] !== undefined ? [result.changed[0]] : []);
      return;
    }
    if (isAmbiguousOp(result)) {
      setOpError(result.reasons.join("; "));
      return;
    }
    setOpError(result.error);
  }

  function handleWrapRepeat(nodeIds: string[], goal: GoalSpec) {
    const result = studio.apply((text) => {
      const res = wrapInUntil(text, nodeIds, goal);
      if (!res.ok && "unsupported" in res) {
        return { ok: false, error: res.unsupported };
      }
      return res;
    });
    if (result.ok) {
      setOpError(null);
      setSelectedIds(result.changed[0] !== undefined ? [result.changed[0]] : []);
      setTool("select");
    } else if (isAmbiguousOp(result)) {
      setOpError(result.reasons.join("; "));
    } else {
      setOpError(result.error);
    }
  }

  function handleWrapSideBySide(nodeIds: string[]) {
    runOp((text) => wrapSideBySide(text, nodeIds));
    setTool("select");
  }

  function handleEditGoal(scopeId: string, goal: GoalSpec) {
    const result = studio.apply((text) => {
      const res = updateUntilGoal(text, scopeId, goal);
      if (!res.ok && "unsupported" in res) {
        return { ok: false, error: res.unsupported };
      }
      return res;
    });
    if (result.ok) {
      setOpError(null);
    } else if (isAmbiguousOp(result)) {
      setOpError(result.reasons.join("; "));
    } else {
      setOpError(result.error);
    }
  }

  function handleUnwrap(scopeId: string) {
    runOp((text) => unwrapScope(text, scopeId));
  }

  function insertOnEdge(edge: GraphEdge, kind: string, acceptAmbiguity = false) {
    const title = `Insert a step between ${edge.from} and ${edge.to}`;
    const result = studio.apply((text) =>
      withProjectDefaultAgent(
        insertOnEdgeOp(text, edge, kind, { acceptAmbiguity }),
        kind,
        defaultAgentProfileId,
      ),
    );
    if (result.ok) {
      setOpError(null);
      setSelectedIds(result.changed[0] !== undefined ? [result.changed[0]] : []);
      return;
    }
    if (isAmbiguousOp(result)) {
      setAmbiguity({
        title,
        reasons: result.reasons,
        rerun: () => {
          setAmbiguity(null);
          insertOnEdge(edge, kind, true);
        },
      });
      return;
    }
    setOpError(result.error);
  }

  function handleAddAfter(afterId: string | null, nodeScope: ScopePath, kind: string) {
    runOp((text) =>
      withProjectDefaultAgent(
        addNode(text, { kind, scope: nodeScope, after: afterId }),
        kind,
        defaultAgentProfileId,
      ),
    );
  }

  function handleDelete(ids: string[]) {
    for (const id of ids) {
      const isEdge = id.includes("->");
      const result = studio.apply((text) =>
        isEdge ? disconnectEdgeOp(text, id) : deleteNode(text, id),
      );
      if (!result.ok && !isAmbiguousOp(result)) {
        setOpError(result.error);
        break;
      }
    }
    setSelectedIds([]);
  }

  async function onProposalApply() {
    const saved = await studio.save();
    if (saved) {
      setHighlight([]);
      setProposal(null);
      setReviewOpen(false);
    }
  }

  function onProposalDiscard() {
    // A proposal that never reached the canvas (pending or failed) has nothing
    // to revert.
    if (proposal && !proposal.pending && !proposal.error) studio.undo();
    setHighlight([]);
    setProposal(null);
    setReviewOpen(false);
  }

  function setPanel(nextPanel: string | null) {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (nextPanel) next.set("panel", nextPanel);
        else next.delete("panel");
        return next;
      },
      { replace: true },
    );
  }

  function exitRunView() {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete("run");
        return next;
      },
      { replace: true },
    );
  }

  async function onMakeLive() {
    // A finished run on the canvas still makes the reader's DRAFT live (README
    // 1e: enabled when the draft differs and no test run is in progress), so
    // the run view's read-only canvas does not gate it (design review 5, F2).
    if (!canAuthor || isViewingHistory || status === "published" || runActive || !draftId) return;
    setPublishFailure(null);
    setValidateFailure(null);

    const needsValidation = status !== "valid" || studio.dirty;
    if (studio.dirty) {
      const saved = await studio.save();
      if (!saved) return;
    }
    if (needsValidation) {
      try {
        const body = await validate.mutateAsync();
        const outcome = viewValidate(body);
        setValidateOutcome(outcome);
        if (!outcome || !outcome.valid) {
          setValidateOpen(true);
          return;
        }
        setValidateOpen(false);
      } catch (error) {
        setValidateFailure(error);
        setValidateOpen(true);
        return;
      }
    }
    try {
      const cachedVersion = queryClient.getQueryData<Draft>(queryKeys.draft(draftId))?.version ?? 0;
      const version = Math.max(studio.getSavedVersion(), cachedVersion);
      const revision = await publish.mutateAsync({ version });
      setPublishNote(`published as r${revision.revision_number} ${revision.version_label}`);
      setValidateOpen(false);
    } catch (error) {
      setPublishFailure(error);
    }
  }

  async function onValidateYaml() {
    if (readOnly || !draftId) return;
    setValidateFailure(null);
    if (studio.dirty) {
      const saved = await studio.save();
      if (!saved) return;
    }
    try {
      const body = await validate.mutateAsync();
      setValidateOutcome(viewValidate(body));
    } catch (error) {
      setValidateFailure(error);
    }
  }

  async function onDiscardDraft() {
    if (readOnly || !draftId) return;
    setMoreMenuOpen(false);
    try {
      await deleteDraft.mutateAsync(draftId);
      setPanel(null);
      navigate(newestSummary ? routes.factoryWorkflow(pipelineId, scope) : routes.factory(scope), {
        replace: true,
      });
    } catch (error) {
      setOpError(problemOf(error).detail || problemOf(error).title);
    }
  }

  async function onRestoreRevision(rev: PipelineRevisionSummary) {
    if (!canAuthor) return;
    try {
      const record = await apiFetch<{ id: string; document_text: string }>(
        `/api/v1/revisions/${rev.revision_digest}`,
      );
      if (draftId && status !== "published") {
        studio.apply(() => ({ ok: true, text: record.document_text, changed: [] }));
        setViewingDigest(null);
        setPanel(null);
      } else {
        const created = await createDraft.mutateAsync({ from_revision_id: record.id });
        setViewingDigest(null);
        setPanel(null);
        setSearchParams(
          (current) => {
            const next = new URLSearchParams(current);
            next.set("draft", created.id);
            next.delete("panel");
            return next;
          },
          { replace: true },
        );
      }
    } catch (error) {
      setOpError(problemOf(error).detail || problemOf(error).title);
    }
  }

  function goToNode(instanceLocation: string | null) {
    if (instanceLocation === null) return;
    const matches = model.nodes.filter(
      (n) => n.pointer === instanceLocation || instanceLocation.startsWith(`${n.pointer}/`),
    );
    if (matches.length === 0) return;
    const node = matches.reduce((deepest, n) =>
      n.pointer.length > deepest.pointer.length ? n : deepest,
    );
    selectOne(node.id);
    setValidateOpen(false);
    if (phone && panelParam === "yaml") setPanel(null);
  }

  // Semantic diff count for the draft status indicator
  const baseDocument = newestRevision.data?.canonical_document ?? null;
  // A proposal on the canvas is not in the draft until Apply (README 1d:
  // Apply "bumps the 1e change count"), so the count reads the text the
  // proposal was made against while one is shown (design review 5, F4).
  const countedText = proposalShown && proposal ? proposal.baseText : studio.text;
  const draftChangeCount = useMemo(() => {
    if (!baseDocument || !parseOk) return null;
    try {
      const diff = semanticDiff(baseDocument, parseYaml(countedText));
      return diff.nodes.length + diff.edges.length + diff.pipeline.length;
    } catch {
      return null;
    }
  }, [baseDocument, parseOk, countedText]);

  // Loading & error guards (all hooks ran above)
  if (!runParam && (pipeline.isError || (!explicitDraftId && drafts.isError))) {
    const err = pipeline.isError ? pipeline.error : drafts.error;
    const notFound = err instanceof ApiError && err.status === 404;
    return (
      <div className="min-h-[calc(100dvh-44px)] bg-paper" data-testid="studio-error-page">
        <StudioFailureTitle
          pipelineName={pipeline.data?.display_name || pipeline.data?.slug || null}
          pipelineFolder={pipeline.data?.folder ?? null}
        />
        <section aria-label="Workflow unavailable" className="px-[22px] py-[22px] md:px-[28px]">
          <div className="max-w-[70ch]">
            {notFound ? (
              <ProjectUnavailable
                testid="studio-draft-error"
                label="Workflow unavailable"
                copy="Workflow not found or you do not have access."
                hint="The breadcrumb above opens Factory. There is nothing to retry: this workflow is not here."
              />
            ) : (
              <ProblemBanner
                error={err}
                fallback="The workflow could not be read."
                subject="this workflow"
                hint="Nothing is shown until the workflow loads."
                retry={{
                  onClick: () => {
                    if (pipeline.isError) void pipeline.refetch();
                    if (drafts.isError) void drafts.refetch();
                  },
                  pending: pipeline.isFetching || drafts.isFetching,
                  testid: "studio-draft-retry",
                }}
                back={{
                  to: routes.factory(scope),
                  label: "← Back to Factory",
                  testid: "studio-back-to-workflows",
                }}
                testid="studio-draft-error"
              />
            )}
          </div>
        </section>
      </div>
    );
  }
  if (
    (!runParam &&
      !explicitDraftId &&
      (!pipeline.data || !drafts.data || !me.data || (newestSummary && !newestRevision.data))) ||
    (draftId && !runParam && draft.isPending)
  ) {
    return <Spinner label="Loading the draft" />;
  }
  if (draftId && !runParam && draft.isError) {
    const notFound = draft.error instanceof ApiError && draft.error.status === 404;
    return (
      <div className="min-h-[calc(100dvh-44px)] bg-paper" data-testid="studio-error-page">
        <StudioFailureTitle
          pipelineName={pipeline.data?.display_name || pipeline.data?.slug || null}
          pipelineFolder={pipeline.data?.folder ?? null}
        />
        <section aria-label="Draft unavailable" className="px-[22px] py-[22px] md:px-[28px]">
          <div className="max-w-[70ch]">
            {notFound ? (
              <ProjectUnavailable
                testid="studio-draft-error"
                label="Draft unavailable"
                copy="Draft not found or you do not have access."
                hint="The breadcrumb above opens Factory. There is nothing to retry: this draft is not here."
              />
            ) : (
              <ProblemBanner
                error={draft.error}
                fallback="The draft could not be read."
                subject="the draft"
                hint="Nothing is shown until the draft loads."
                retry={{
                  onClick: () => void draft.refetch(),
                  pending: draft.isFetching,
                  testid: "studio-draft-retry",
                }}
                back={{
                  to: routes.factory(scope),
                  label: "← Back to Factory",
                  testid: "studio-back-to-workflows",
                }}
                testid="studio-draft-error"
              />
            )}
          </div>
        </section>
      </div>
    );
  }

  const pipelineName = pipeline.data?.display_name || pipeline.data?.slug || pipelineId;
  const projectLabel = project.data?.name || scope || "";
  const revisions = (pipeline.data?.revisions ?? []).map(viewRevisionSummary);
  const newestPublishedId = newestRevision.data?.id ?? null;
  const yamlEditable = Boolean(draftId) && !readOnly;
  const parseError = parse.ok ? null : { error: parse.error, line: parse.line };
  const yamlVerdict =
    validateOutcome ?? (studio.dirty ? null : viewValidate(draft.data?.validation ?? null));

  // Draft status line in TopBarLeft
  const runBannerState = runProjection?.run
    ? STATES[stateOf(RUN_STATE[runProjection.run.status] ?? "queued")]
    : STATES.queued;
  // Editor interactions 1e: the draft state is a chip in the canvas's top-right
  // group, next to the button it affects (Try it / Make live); it opens Versions.
  // The breadcrumb carries the path only.
  let statusChip: {
    dot: string | null;
    check?: boolean;
    label: string;
    title: string;
    failed?: boolean;
  } | null = null;
  if (isViewingRun) {
    statusChip = {
      dot: runBannerState.strongBg,
      label: `Run ${shortId(runParam)} · ${runBannerState.word}`,
      title: `Viewing run ${shortId(runParam)} (${runBannerState.word})`,
    };
  } else if (studio.saving) {
    statusChip = { dot: "bg-st-waiting-strong", label: "Saving…", title: "Saving the draft" };
  } else if (studio.saveError) {
    const errText = problemOf(studio.saveError).detail || problemOf(studio.saveError).title;
    statusChip = { dot: null, failed: true, label: "× Couldn't save", title: errText };
  } else if (studio.conflict) {
    statusChip = {
      dot: null,
      failed: true,
      label: "× Conflict",
      title: `Conflict: the server is at v${studio.conflict.currentVersion}`,
    };
  } else if (!draftId && newestSummary) {
    statusChip = {
      dot: null,
      check: true,
      label: `Live v${newestSummary.revision_number}`,
      title: `Live v${newestSummary.revision_number}; no draft`,
    };
  } else if (draftId && newestSummary && draftChangeCount === 0) {
    // 1e "nothing to make live": the draft's steps match the live version.
    statusChip = {
      dot: null,
      check: true,
      label: `Live v${newestSummary.revision_number}`,
      title: `Live v${newestSummary.revision_number}; the draft's steps match it`,
    };
  } else if (draftId) {
    const label =
      newestSummary === null
        ? "New draft"
        : draftChangeCount !== null
          ? `${draftChangeCount} ${draftChangeCount === 1 ? "change" : "changes"}`
          : "Draft";
    const title =
      newestSummary === null
        ? "Your draft · unpublished"
        : draftChangeCount !== null
          ? `Your draft · ${draftChangeCount} ${draftChangeCount === 1 ? "change" : "changes"} from live v${newestSummary.revision_number}`
          : "Your draft";
    statusChip = { dot: "bg-st-waiting-strong", label, title };
  }
  const runActive =
    isViewingRun &&
    ["queued", "running", "waiting_human"].includes(runProjection?.run?.status ?? "");

  const topBarContent = (
    // ONE line (review-1 09-1280-3): README puts the draft status AFTER the
    // breadcrumb — “a 7px dot + … 12px #6b675e” on the same baseline. The old
    // flex-wrap container wrapped the status under the breadcrumb inside the
    // 60px bar (the sampled y=41 second line).
    <div className="flex min-w-0 flex-nowrap items-center gap-x-[12px]">
      <nav
        aria-label="Breadcrumb"
        className="flex min-w-0 shrink-[3] flex-nowrap items-center gap-[6px] text-[14px]"
        data-testid="studio-breadcrumb"
      >
        {/* The scope segment (review-1 09-1280-3): the project name in a
            project scope, “All projects” otherwise — both link to that
            scope's home (README “atlas / Factory / fix-issue … the first two
            segments are links”). */}
        <Link
          to={routes.scopeHome(scope)}
          data-testid="studio-breadcrumb-project"
          className="max-w-[240px] shrink-0 truncate text-muted hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
        >
          {scope ? projectLabel : "All projects"}
        </Link>
        {/* Below 1440px the scope segment gives its room to the workflow name
            and the draft status (review-3 F1): the rail tile beside it already
            says which scope is open. */}
        <span aria-hidden className="shrink-0 text-line-strong">
          /
        </span>
        <Link
          to={routes.factory(scope)}
          data-testid="studio-breadcrumb-workflows"
          className="shrink-0 text-muted hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
        >
          Factory
        </Link>
        <span aria-hidden className="text-line-strong">
          /
        </span>
        <span
          className="min-w-[9ch] truncate font-bold text-ink max-md:min-w-[6ch]"
          data-testid="studio-title"
          title={pipelineName}
        >
          {pipelineName}
        </span>
      </nav>
    </div>
  );

  // Selected node details (for AgentStepCard vs full StudioInspector)
  const selectedGraphNode = selectedId ? findNode(model, selectedId) : undefined;
  const isAgentStep = selectedGraphNode?.kind === "agent.acp";
  const isScopeNode = Boolean(selectedGraphNode?.isScope);
  const showAgentCard = Boolean(
    selectedId &&
    isAgentStep &&
    fullInspectorForId !== selectedId &&
    !isViewingRun &&
    !isViewingHistory &&
    tool !== "box",
  );
  // 1a: command, approval and judge steps get their own beside card too.
  const BESIDE_KINDS = ["process.exec", "human.approval", "model.chat"] as const;
  const besideKind = BESIDE_KINDS.find((k) => k === selectedGraphNode?.kind) ?? null;
  const showStepCard = Boolean(
    selectedId &&
    besideKind &&
    fullInspectorForId !== selectedId &&
    !isViewingRun &&
    !isViewingHistory,
  );
  const showStepInspector =
    Boolean(selectedId && ((!isAgentStep && !isScopeNode) || fullInspectorForId === selectedId)) &&
    !showAgentCard &&
    !showStepCard &&
    !isViewingRun &&
    !isViewingHistory &&
    tool !== "box";
  const showSettingsInspector = panelParam === "settings" && !selectedId;

  const selectedCfg = selectedId ? nodeConfigOf(documentObj, model, selectedId) : {};
  const agentProfile = typeof selectedCfg.profile === "string" ? selectedCfg.profile : "";
  const agentPrompt = typeof selectedCfg.prompt === "string" ? selectedCfg.prompt : "";

  const inspectorPanel = (
    <div className="flex h-full flex-col">
      <div className="flex items-center border-b border-line-soft px-[16px] py-[10px]">
        <span className="font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted">
          {selectedId ? "Step settings" : "Workflow settings"}
        </span>
        <button
          type="button"
          aria-label="Close inspector"
          data-testid="editor-inspector-close"
          onClick={() => {
            setFullInspectorForId(null);
            if (selectedId) selectOne(null);
            if (panelParam === "settings") setPanel(null);
          }}
          className="icon-hit ml-auto inline-flex h-[24px] w-[24px] items-center justify-center rounded-[6px] text-muted hover:bg-fill hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
        >
          <IconX size={15} stroke={1.5} aria-hidden />
        </button>
      </div>
      {/* A scroll pane must be positioned, or its absolutely positioned descendants
          (sr-only text) resolve against the initial containing block and stretch the page. */}
      <div className="relative min-h-0 flex-1 overflow-y-auto">
        <StudioInspector
          model={model}
          nodeId={selectedId}
          document={documentObj}
          text={studio.text}
          readOnly={readOnly}
          apply={studio.apply}
          onDelete={(id) => handleDelete([id])}
          onOpenInputs={() => setPanel("inputs")}
        />
      </div>
    </div>
  );

  const viewedRevSummary = viewingDigest
    ? (revisions.find((r) => r.revision_digest === viewingDigest) ?? null)
    : null;

  return (
    <div
      className="flex h-full min-h-0 flex-col overflow-hidden bg-surface"
      data-testid="studio-page"
      data-phone={phone ? "true" : "false"}
    >
      {hasTopBarSlot ? (
        <TopBarLeft>{topBarContent}</TopBarLeft>
      ) : (
        <div
          className="flex shrink-0 items-center border-b border-line bg-surface px-4 py-2"
          data-testid="studio-topbar-fallback"
        >
          {topBarContent}
        </div>
      )}

      {createFailure ? (
        <ProblemBanner error={createFailure} fallback="The draft could not be created." />
      ) : null}
      {studio.guard.pending !== null ? (
        <div
          className="flex flex-wrap items-center gap-[8px] border-b border-line bg-st-waiting-pale-body px-4 py-2"
          data-testid="studio-leave-guard"
        >
          <span className="font-mono text-[11px] text-st-waiting-pale-fg">
            unsaved changes — leaving the studio discards the local edit the server never saw
          </span>
          <button
            type="button"
            className="ds-btn ds-btn--secondary ds-btn--compact"
            data-testid="studio-leave-discard"
            onClick={studio.guard.proceed}
          >
            Discard and leave
          </button>
          <button
            type="button"
            className="ds-btn ds-btn--ghost ds-btn--compact"
            data-testid="studio-leave-stay"
            onClick={studio.guard.cancel}
          >
            Stay
          </button>
        </div>
      ) : null}
      {studio.conflict !== null ? (
        <div
          className="flex flex-wrap items-center gap-[8px] border-b border-line bg-st-failed-pale-body px-4 py-2"
          data-testid="studio-conflict-banner"
        >
          <span className="font-mono text-[11px] text-st-failed-pale-fg">
            stale draft: the server is at v{studio.conflict.currentVersion}, your save targeted v
            {studio.savedVersion}
          </span>
          <button
            type="button"
            className="ds-btn ds-btn--secondary ds-btn--compact"
            data-testid="studio-conflict-reload"
            onClick={studio.reloadTheirs}
          >
            Reload theirs
          </button>
          <button
            type="button"
            className="ds-btn ds-btn--secondary ds-btn--compact"
            data-testid="studio-conflict-overwrite"
            onClick={() => void studio.overwrite()}
          >
            Keep mine and overwrite
          </button>
        </div>
      ) : null}
      {studio.saveError ? (
        <ProblemBanner
          error={studio.saveError}
          fallback="The draft could not be saved."
          testid="studio-save-error"
        />
      ) : null}
      {opError !== null ? (
        <div
          role="alert"
          className="border-b border-line bg-st-failed-pale-body px-4 py-1.5 font-mono text-[11px] text-st-failed-pale-fg"
          data-testid="studio-op-error"
        >
          {opError}
        </div>
      ) : null}
      {publishNote !== null ? (
        <p
          className="border-b border-line px-4 py-1.5 font-mono text-[11px] text-muted"
          data-testid="studio-published"
        >
          {publishNote}
        </p>
      ) : null}
      {publishFailure !== null ? (
        <FormError error={publishFailure} testid="studio-publish-error" />
      ) : null}
      {!canAuthor ? (
        <div
          className="border-b border-line bg-paper px-4 py-1 font-mono text-[11px] text-muted"
          data-testid="studio-read-only-note"
        >
          {LIBRARY_READ_ONLY_NOTE}
        </div>
      ) : null}

      <div className="relative min-h-0 flex-1 overflow-hidden">
        <StudioCanvas
          wrapOne={wrapOne}
          ghosts={proposalGhosts}
          onDescribeInsert={
            canAskDraft
              ? (edge, text) =>
                  askDraftRef.current(`Insert a step between ${edge.from} and ${edge.to}: ${text}`)
              : undefined
          }
          focusNodeId={focusNodeId}
          focusAlways
          fitToPane={Boolean(runTray && !trayCollapsed)}
          model={model}
          direction="LR"
          document={documentObj}
          layout={activeLayout}
          selectedId={selectedId}
          selectedIds={activeSelectedIds}
          onSelectionChange={selectMany}
          readOnly={readOnly || !parseOk || proposal !== null}
          readOnlyCaption={
            proposal !== null
              ? "read-only · a proposal is showing — Apply or Discard"
              : isViewingRun
                ? "read-only · the definition this run is pinned to"
                : isViewingHistory
                  ? "read-only · an older version"
                  : !canAuthor
                    ? "read-only · editing needs the library role"
                    : status === "published"
                      ? "read-only · this version is live; edits start a draft"
                      : "read-only · the YAML has errors"
          }
          stale={!parseOk}
          staleMessage="YAML has errors — the canvas shows the last valid version; graph editing is paused"
          highlight={highlight.length > 0 ? highlight : undefined}
          statusOverlay={statusOverlay}
          verdictsByScope={verdictsByScope}
          // 1c: the run tray lists the rounds; the canvas draws no round card
          // beside the frame (review 1, F14).
          hideVerdictStack={Boolean(runTray)}
          trigger={
            // The trigger step is always drawn first (review-1 09-1280-6,
            // CONTRACT “Triggers dialogs | Opened from the trigger step on
            // the canvas”): a workflow with no assignment or schedule still
            // starts somewhere, and that is “when you start it”.
            {
              subline: triggers.subline ?? "when you start it",
              onClick: () => setTriggersDialogOpen(true),
            }
          }
          tool={tool}
          onToolChange={setTool}
          phone={phone}
          onSelect={selectOne}
          onMove={readOnly ? undefined : studio.move}
          onNotesChange={readOnly ? undefined : studio.setNotes}
          onInsertOnEdge={readOnly ? undefined : (edge, kind) => insertOnEdge(edge, kind)}
          onAddAfter={readOnly ? undefined : handleAddAfter}
          onConnect={
            readOnly ? undefined : (from, to) => runOp((text) => connectOp(text, from, to))
          }
          onDelete={readOnly ? undefined : handleDelete}
          onDuplicate={readOnly ? undefined : (id) => runOp((text) => duplicateNode(text, id))}
          canConnect={readOnly ? undefined : (from, to) => canConnectOf(model, from, to)}
          onWrapRepeat={readOnly ? undefined : handleWrapRepeat}
          onWrapSideBySide={readOnly ? undefined : handleWrapSideBySide}
          onEditGoal={readOnly ? undefined : handleEditGoal}
          onUnwrap={readOnly ? undefined : handleUnwrap}
          onOpenInspector={(nodeId) => {
            setSelectedIds([nodeId]);
            setFullInspectorForId(nodeId);
          }}
          showToolIsland={!isViewingRun}
          onIslandAdd={(kind, position) => {
            const result = studio.apply((text) =>
              withProjectDefaultAgent(
                addNode(text, { kind, scope: [], after: selectedId }),
                kind,
                defaultAgentProfileId,
              ),
            );
            if (result.ok) {
              setOpError(null);
              const id = result.changed[0];
              if (id) {
                setSelectedIds([id]);
                if (!selectedId) studio.move(id, position);
              }
            } else if (isAmbiguousOp(result)) setOpError(result.reasons.join("; "));
            else setOpError(result.error);
          }}
          hideStepList
          renderNodeOverlay={({ nodeId: overlayNodeId, placement, sheet }) => {
            if (overlayNodeId !== selectedId) return null;
            if (showStepCard && besideKind) {
              return (
                <div
                  data-testid="step-card-anchor"
                  data-side={sheet ? "sheet" : placement.side}
                  className={sheet ? "fixed inset-x-0 bottom-0 z-40" : "absolute z-30"}
                  style={sheet ? undefined : { left: placement.left, top: placement.top }}
                  onPointerDown={(e) => e.stopPropagation()}
                >
                  <StepBesideCard
                    nodeId={overlayNodeId}
                    kind={besideKind}
                    config={selectedCfg}
                    text={studio.text}
                    readOnly={readOnly}
                    apply={studio.apply}
                    onRenamed={(nextId) => setSelectedIds([nextId])}
                    onMoreSettings={() => setFullInspectorForId(overlayNodeId)}
                    onWrap={readOnly ? undefined : () => setWrapOne(true)}
                    onClose={() => selectOne(null)}
                    sheet={sheet}
                    side={sheet ? undefined : placement.side}
                    caret={placement.caret}
                  />
                </div>
              );
            }
            if (!showAgentCard) return null;
            return (
              <div
                data-testid="agent-card-anchor"
                data-side={sheet ? "sheet" : placement.side}
                className={sheet ? "fixed inset-x-0 bottom-0 z-40" : "absolute z-30"}
                style={sheet ? undefined : { left: placement.left, top: placement.top }}
                onPointerDown={(e) => e.stopPropagation()}
              >
                <AgentStepCard
                  nodeId={overlayNodeId}
                  profile={agentProfile}
                  prompt={agentPrompt}
                  text={studio.text}
                  readOnly={readOnly}
                  apply={studio.apply}
                  onRenamed={(nextId) => setSelectedIds([nextId])}
                  onMoreSettings={() => setFullInspectorForId(overlayNodeId)}
                  onClose={() => selectOne(null)}
                  onWrap={readOnly ? undefined : () => setWrapOne(true)}
                  sheet={sheet}
                  side={sheet ? undefined : placement.side}
                  caret={placement.caret}
                />
              </div>
            );
          }}
        />

        {/* Top-center Run Banner (?run=<runId>): only when the run tray is not
            there to carry "Open run" / "Back to editing" (the run failed to load). */}
        {isViewingRun && !runTray ? (
          <div
            data-testid="studio-run-banner"
            className="absolute left-1/2 top-4 z-20 flex max-w-[calc(100vw-32px)] -translate-x-1/2 items-center gap-[10px] rounded-full border border-line bg-surface px-[14px] py-[6px] text-[13px] shadow-[var(--shadow-pill)] whitespace-nowrap"
          >
            {runQuery.isError ? (
              <span className="text-st-failed-tag-fg">Run could not be loaded</span>
            ) : (
              <span className={`font-medium ${runBannerState.tagFg}`}>
                {runBannerState.glyph} Run {shortId(runParam)} · {runBannerState.word}
              </span>
            )}
            <Link
              to={routes.run(runParam)}
              data-testid="studio-run-open"
              className="font-semibold text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-accent"
            >
              Open run
            </Link>
            <button
              type="button"
              data-testid="studio-run-back"
              onClick={exitRunView}
              className="font-semibold text-ink-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
            >
              Back to editing
            </button>
          </div>
        ) : null}

        {/* Top-center Historical Version Banner */}
        {!isViewingRun && isViewingHistory ? (
          <div
            data-testid="version-viewing-banner"
            className="absolute left-1/2 top-4 z-20 flex max-w-[calc(100vw-32px)] -translate-x-1/2 items-center gap-[10px] rounded-full border border-line bg-surface px-[14px] py-[6px] text-[13px] shadow-[var(--shadow-pill)] whitespace-nowrap"
          >
            <span className="text-ink-2">
              Viewing v
              {viewedRevSummary?.revision_number ?? viewingRevision.data?.revision_number ?? "?"}.
            </span>
            <button
              type="button"
              data-testid="version-back-to-draft"
              onClick={() => setViewingDigest(null)}
              className="font-semibold text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-accent"
            >
              {draftId ? "Back to your draft" : "Back to live"}
            </button>
          </div>
        ) : null}

        {/* 1d: the proposal bar (top centre) and the review panel (docked right). */}
        {proposal ? (
          <ProposalBar
            request={proposal.request}
            changeCount={proposalDiffResult?.count ?? 0}
            pending={proposal.pending}
            error={proposal.error}
            reviewOpen={reviewOpen}
            onReview={() => setReviewOpen((open) => !open)}
            onApply={() => void onProposalApply()}
            onDiscard={onProposalDiscard}
            applying={studio.saving}
            narrow={phone}
          />
        ) : null}
        {proposal && reviewOpen && proposalDiffResult ? (
          <ProposalReview
            diff={proposalDiffResult}
            focusedId={reviewFocus}
            onFocus={(id) => {
              setReviewFocus(id);
              setSelectedIds([id]);
            }}
            onShowOnCanvas={(id) => {
              setReviewFocus(id);
              setSelectedIds([id]);
              setFocusNodeId(id);
            }}
            onClose={() => setReviewOpen(false)}
            sheet={phone}
          />
        ) : null}

        {/* Top-right action buttons (Versions, Try it, Make live, …) */}
        <div
          className="absolute right-4 top-4 z-40 flex max-w-[calc(100%-32px)] items-center gap-[8px]"
          data-testid="editor-top-actions"
        >
          {/* 1e: the draft status chip IS the Versions toggle. */}
          <button
            type="button"
            data-testid="editor-versions-btn"
            aria-label={statusChip ? `Versions · ${statusChip.title}` : "Versions"}
            aria-pressed={versionsOpen}
            title={statusChip?.title}
            onClick={() => setPanel(versionsOpen ? null : "versions")}
            className={`ds-btn ds-btn--secondary-plain ds-btn--tall min-w-0 shrink gap-[6px]! px-[12px]! ${
              versionsOpen ? "bg-fill!" : ""
            } ${statusChip?.failed ? "text-st-failed-tag-fg!" : ""}`}
          >
            {statusChip?.dot ? (
              <span
                className={`h-[7px] w-[7px] shrink-0 rounded-full ${statusChip.dot}`}
                aria-hidden
              />
            ) : null}
            {statusChip?.check ? (
              <IconCheck
                size={14}
                stroke={2}
                aria-hidden
                className="shrink-0 text-st-done-tag-fg"
              />
            ) : null}
            <span className="truncate" data-testid="studio-draft-status">
              {statusChip?.label ?? "Versions"}
            </span>
            <IconChevronDown size={14} stroke={1.5} aria-hidden className="shrink-0 text-muted" />
          </button>

          {runActive ? (
            <div
              className="inline-flex h-[34px] shrink-0 items-stretch overflow-hidden rounded-[8px] border border-st-running-pale-edge bg-st-running-tag text-[13px] font-semibold text-st-running-tag-fg shadow-(--shadow-node-running)"
              data-testid="editor-trying"
            >
              <span className="inline-flex items-center gap-[6px] px-[12px]">
                <span aria-hidden>●</span>
                {/* README 1c: "Trying · round N" (review 1, F18); on phone the
                    word stays visible, the detail moves to the tray (F15). */}
                {phone ? (
                  <span>Trying</span>
                ) : (
                  <span>
                    Trying ·{" "}
                    {runTray?.rounds.length
                      ? `round ${runTray.rounds[runTray.rounds.length - 1].round}`
                      : runBannerState.word}
                  </span>
                )}
              </span>
              <span className="my-[8px] w-px bg-st-running-pale-edge" aria-hidden />
              <button
                type="button"
                data-testid="editor-trying-stop"
                disabled={cancelRun.isPending}
                onClick={() => cancelRun.mutate()}
                className="inline-flex items-center gap-[6px] px-[12px] hover:bg-surface/60 disabled:opacity-60"
              >
                <IconPlayerStopFilled size={12} aria-hidden />
                Stop
              </button>
            </div>
          ) : (
            <button
              type="button"
              data-testid="editor-try-it-btn"
              aria-label="Try it"
              onClick={() => setTryItOpen(true)}
              disabled={proposal !== null}
              title={proposal !== null ? "Apply or discard the proposal first" : undefined}
              className="ds-btn ds-btn--secondary ds-btn--tall shrink-0 gap-[6px]! px-[12px]!"
            >
              <IconPlayerPlay size={14} stroke={1.5} aria-hidden />
              <span className={phone ? "sr-only" : undefined}>Try it</span>
            </button>
          )}

          {/* Phone, while a run is on the canvas: Make live is disabled anyway, and
              the toolbar needs its width for the status chip (review 2, F13). */}
          {canAuthor && !(phone && isViewingRun) ? (
            <button
              type="button"
              data-testid="studio-publish"
              disabled={
                !draftId ||
                runActive ||
                proposal !== null ||
                isViewingHistory ||
                status === "published" ||
                draftChangeCount === 0 ||
                publish.isPending ||
                validate.isPending ||
                studio.saving
              }
              title={
                !draftId
                  ? "Already live — edit the workflow to start a draft"
                  : status === "published"
                    ? "This draft is already live"
                    : draftChangeCount === 0
                      ? "Nothing to make live: the draft's steps match the live version"
                      : "Validate and make this draft live"
              }
              onClick={() => void onMakeLive()}
              className="ds-btn ds-btn--primary ds-btn--tall shrink-0"
            >
              {publish.isPending || validate.isPending ? "Making live…" : "Make live"}
            </button>
          ) : null}

          <div ref={moreMenuRef} className="relative">
            <button
              type="button"
              data-testid="editor-more-btn"
              aria-label="More workflow actions"
              aria-haspopup="menu"
              aria-expanded={moreMenuOpen}
              onClick={() => setMoreMenuOpen((open) => !open)}
              className="ds-btn ds-btn--secondary ds-btn--tall w-[34px] shrink-0 p-0!"
            >
              <IconDots size={16} stroke={1.5} aria-hidden />
            </button>
            {moreMenuOpen ? (
              <div
                role="menu"
                aria-label="Workflow actions"
                data-testid="editor-more-menu"
                className="absolute right-0 top-[40px] z-40 w-[190px] rounded-[12px] border border-fill-edge bg-surface py-[6px] shadow-[var(--shadow-pop)]"
              >
                <button
                  type="button"
                  role="menuitem"
                  data-testid="editor-menu-yaml"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    setPanel("yaml");
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  {yamlEditable ? "Edit as YAML" : "View YAML"}
                </button>
                <button
                  type="button"
                  role="menuitem"
                  data-testid="editor-menu-inputs"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    setPanel("inputs");
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  Run inputs…
                </button>
                <button
                  type="button"
                  role="menuitem"
                  data-testid="editor-menu-used-in"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    setPanel("used-in");
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  Used in
                </button>
                <button
                  type="button"
                  role="menuitem"
                  disabled={!newestSummary}
                  title={
                    newestSummary
                      ? "Pin the newest published revision to a project or repository"
                      : "Make this workflow live before using it in a project"
                  }
                  data-testid="editor-menu-use"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    setUseDialogOpen(true);
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash disabled:opacity-40 focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  Use in a project…
                </button>
                <button
                  type="button"
                  role="menuitem"
                  data-testid="editor-menu-settings"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    selectOne(null);
                    setPanel("settings");
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  Workflow settings
                </button>
                <button
                  type="button"
                  role="menuitem"
                  disabled={readOnly}
                  data-testid="editor-menu-tidy"
                  onClick={() => {
                    setMoreMenuOpen(false);
                    studio.tidy();
                  }}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-ink hover:bg-accent-wash disabled:opacity-40 focus-visible:bg-accent-wash focus-visible:outline-none"
                >
                  Tidy up
                </button>
                <div role="separator" className="my-1 h-px bg-line-soft" />
                <button
                  type="button"
                  role="menuitem"
                  disabled={readOnly || !draftId || deleteDraft.isPending}
                  data-testid="editor-menu-discard"
                  onClick={() => void onDiscardDraft()}
                  className="flex h-[34px] w-full items-center px-3 text-left text-[13px] text-st-failed-tag-fg hover:bg-st-failed-pale-body disabled:opacity-40 focus-visible:bg-st-failed-pale-body focus-visible:outline-none"
                >
                  Discard draft
                </button>
              </div>
            ) : null}
          </div>
        </div>

        {/* Validation findings panel anchored under Make live */}
        {validateOpen ? (
          <div
            data-testid="studio-validate-drawer"
            className={
              phone
                ? "fixed inset-x-0 bottom-0 z-40 max-h-[75dvh] overflow-y-auto rounded-t-[14px] border-t border-line bg-surface p-4 shadow-[var(--shadow-modal)]"
                : "absolute right-4 top-[58px] z-30 max-h-[calc(100%-80px)] w-[360px] overflow-y-auto rounded-[12px] border border-fill-edge bg-surface p-3 shadow-[var(--shadow-pop)]"
            }
          >
            <div className="mb-2 flex items-center gap-2">
              <span className="font-mono text-[10.5px] font-semibold uppercase tracking-[.06em] text-muted">
                Validation
              </span>
              <button
                type="button"
                aria-label="Close validation findings"
                data-testid="studio-validate-close"
                onClick={() => setValidateOpen(false)}
                className="icon-hit ml-auto inline-flex h-[24px] w-[24px] items-center justify-center rounded-[6px] text-muted hover:bg-fill hover:text-ink"
              >
                <IconX size={15} stroke={1.5} aria-hidden />
              </button>
            </div>
            {validateFailure !== null ? (
              <ProblemBanner
                error={validateFailure}
                fallback="The draft could not be validated."
                testid="studio-validate-error"
              />
            ) : validateOutcome === null ? (
              <p className="font-mono text-[11px] text-muted" data-testid="studio-validate-pending">
                validating…
              </p>
            ) : (
              <>
                <p className="font-mono text-[11px] text-ink" data-testid="studio-validate-verdict">
                  {validateOutcome.valid
                    ? `valid — ${validateOutcome.errors.length} findings`
                    : `invalid — ${validateOutcome.errors.length} findings`}
                </p>
                {validateOutcome.errors.length > 0 ? (
                  <ul
                    className="mt-2 divide-y divide-line-soft"
                    data-testid="studio-validate-findings"
                  >
                    {validateOutcome.errors.map((issue, index) => (
                      <li
                        key={`${issue.code}-${index}`}
                        className="flex items-start gap-[8px] py-[6px]"
                        data-testid={`studio-validate-finding-${index}`}
                      >
                        <span className="min-w-0 flex-1 font-mono text-[11px] text-muted">
                          <span className="text-ink">{issue.code}</span> · {issue.message}
                        </span>
                        {issue.instance_location !== null ? (
                          <button
                            type="button"
                            className="ds-btn ds-btn--ghost ds-btn--compact"
                            data-testid={`studio-goto-node-${index}`}
                            onClick={() => goToNode(issue.instance_location)}
                          >
                            go to node
                          </button>
                        ) : null}
                      </li>
                    ))}
                  </ul>
                ) : null}
              </>
            )}
          </div>
        ) : null}

        {/* Versions panel */}
        {versionsOpen ? (
          <div
            className={phone ? "fixed inset-x-0 bottom-0 z-40" : "absolute right-4 top-[58px] z-30"}
          >
            <VersionsPanel
              revisions={revisions}
              baseDocument={baseDocument}
              draftText={studio.text}
              hasDraft={Boolean(draftId && status !== "published")}
              viewingDigest={viewingDigest}
              canAuthor={canAuthor}
              runCountsByDigest={runCountsByDigest}
              actorName={(id) => actorLabel({ kind: "human", id })}
              onSelectDraft={() => setViewingDigest(null)}
              onSelectRevision={(digest) => setViewingDigest(digest)}
              onRestoreRevision={(rev) => void onRestoreRevision(rev)}
              onClose={() => setPanel(null)}
              sheet={phone}
              restoring={createDraft.isPending}
            />
          </div>
        ) : null}

        {/* ?panel=yaml, ?panel=inputs, or ?panel=used-in */}
        {panelParam === "yaml" || panelParam === "used-in" || panelParam === "inputs" ? (
          <div
            role={phone ? "dialog" : undefined}
            aria-modal={phone ? true : undefined}
            aria-label={
              phone
                ? panelParam === "yaml"
                  ? "Workflow YAML"
                  : panelParam === "inputs"
                    ? "Workflow inputs"
                    : "Used in"
                : undefined
            }
            data-testid={`editor-panel-${panelParam}`}
            className={
              phone
                ? panelParam === "yaml" || panelParam === "inputs"
                  ? "fixed inset-x-0 top-0 bottom-0 z-40 flex flex-col overflow-y-auto bg-surface p-4"
                  : "fixed inset-x-0 bottom-0 z-40 max-h-[80dvh] overflow-y-auto rounded-t-[14px] border-t border-line bg-surface p-4 shadow-[var(--shadow-modal)]"
                : panelParam === "yaml" || panelParam === "inputs"
                  ? "absolute right-4 top-[58px] bottom-[52px] z-30 flex w-[520px] max-w-[calc(100%-32px)] flex-col overflow-y-auto rounded-[12px] border border-fill-edge bg-surface p-3 shadow-[var(--shadow-pop)]"
                  : "absolute right-4 top-[58px] z-30 max-h-[calc(100%-114px)] w-[420px] overflow-y-auto rounded-[12px] border border-fill-edge bg-surface p-3 shadow-[var(--shadow-pop)]"
            }
          >
            <div className="mb-2 flex items-center justify-end">
              <button
                type="button"
                aria-label="Close panel"
                data-testid="editor-panel-close"
                onClick={() => setPanel(null)}
                className="icon-hit inline-flex h-[24px] w-[24px] items-center justify-center rounded-[6px] text-muted hover:bg-fill hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
              >
                <IconX size={16} stroke={1.5} aria-hidden />
              </button>
            </div>
            {panelParam === "yaml" ? (
              <div
                className="flex min-h-0 flex-1 flex-col gap-[10px]"
                data-testid="editor-yaml-body"
              >
                {yamlEditable ? (
                  <YamlEditPanel
                    text={studio.text}
                    status={status}
                    dirty={studio.dirty}
                    saving={studio.saving}
                    validating={validate.isPending}
                    parseError={parseError}
                    verdict={yamlVerdict}
                    validateError={validateFailure}
                    onChange={(next) => {
                      setValidateOutcome(null);
                      setValidateFailure(null);
                      studio.setText(next);
                    }}
                    onValidate={() => void onValidateYaml()}
                    onGoToNode={goToNode}
                  />
                ) : (
                  <YamlView
                    text={
                      isViewingRun
                        ? runDocumentText
                        : isViewingHistory
                          ? viewDocumentText
                          : studio.text
                    }
                    filename={
                      // A published revision's file carries its number
                      // (`<slug>-r<n>.yaml`); a draft's is the bare slug.
                      isViewingHistory && viewingRevision.data
                        ? `${pipeline.data?.slug ?? pipelineId}-r${viewingRevision.data.revision_number}.yaml`
                        : `${pipeline.data?.slug ?? pipelineId}.yaml`
                    }
                  />
                )}
                {/* Contract § 7.2 row W8's home, moved with the YAML tab: the
                    editor's YAML panel carries the paste-and-validate block
                    under its viewer, pinned to this workflow, for a caller with
                    the library role only (the same check as `Make live`). */}
                {canAuthor ? (
                  <YamlValidateDisclosure
                    pipelineId={pipelineId}
                    slug={pipeline.data?.slug ?? pipelineId}
                    displayName={pipeline.data?.display_name || pipeline.data?.slug || pipelineId}
                    initialText={
                      isViewingRun
                        ? runDocumentText
                        : isViewingHistory
                          ? viewDocumentText
                          : studio.text
                    }
                  />
                ) : null}
              </div>
            ) : panelParam === "inputs" ? (
              <StudioInputsDrawer
                pipelineId={pipelineId}
                slug={pipeline.data?.slug ?? pipelineId}
                canAuthor={canAuthor}
                revision={newestRevision.data}
                revisionLoading={newestRevision.isPending && newestSummary !== null}
                revisionError={newestRevision.isError ? newestRevision.error : null}
                onRevisionRetry={() => void newestRevision.refetch()}
                openDraft={draft.data ? viewDraftSummary(draft.data) : null}
              />
            ) : (
              <StudioUsedInDrawer
                pipelineId={pipelineId}
                revisionRows={revisions}
                newestPublished={newestSummary ? viewRevisionSummary(newestSummary) : null}
                newestPublishedId={newestPublishedId}
              />
            )}
          </div>
        ) : null}

        {/* Floating full StudioInspector (non-agent steps, "More settings", or Workflow settings) */}
        {showStepInspector || showSettingsInspector ? (
          <aside
            data-testid="editor-inspector-panel"
            className={
              phone
                ? "fixed inset-x-0 bottom-0 z-40 max-h-[75dvh] overflow-y-auto rounded-t-[14px] border-t border-line bg-surface shadow-[var(--shadow-modal)]"
                : "absolute right-4 top-[64px] z-20 max-h-[calc(100%-80px)] w-[360px] overflow-hidden rounded-[12px] border border-fill-edge bg-surface shadow-[var(--shadow-pop)]"
            }
          >
            {inspectorPanel}
          </aside>
        ) : null}
      </div>

      {/* 1c: the run tray, docked under the canvas while a run is on it. */}
      {isViewingRun && runTray ? (
        <RunTray
          state={runTray.state}
          title={runTray.title}
          meta={runTray.meta}
          rounds={runTray.rounds}
          log={runTray.log}
          // README 1c: the log names a step. A clicked step wins; otherwise the
          // step that is running, else the last step that logged (review 4, F3).
          logStep={
            selectedId ??
            Object.entries(statusOverlay ?? {}).find(
              ([id, v]) => /running|active/i.test(v.state) && !loopScopeIds.has(id),
            )?.[0] ??
            runTray.log.filter((l) => l.step).at(-1)?.step ??
            null
          }
          activeRound={trayRound ?? runTray.rounds.at(-1)?.round ?? null}
          tab={trayTab}
          onTab={setTrayTab}
          onRound={(n) => setTrayRound(n)}
          onStop={runActive ? () => cancelRun.mutate() : undefined}
          actions={
            isViewingRun ? (
              <>
                <Link
                  to={routes.run(runParam)}
                  data-testid="studio-run-open"
                  className="font-semibold text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-accent"
                >
                  Open run
                </Link>
                <button
                  type="button"
                  data-testid="studio-run-back"
                  onClick={exitRunView}
                  className="font-semibold text-ink-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
                >
                  Back to editing
                </button>
              </>
            ) : undefined
          }
          collapsed={trayCollapsed}
          onToggleCollapsed={() => setTrayCollapsed((c) => !c)}
          height={trayHeight}
          onResize={(h) => {
            setTrayHeight(h);
            try {
              window.localStorage.setItem("communication.editor.runTrayHeight", String(h));
            } catch {
              /* storage blocked: the height lives for this page only */
            }
          }}
        />
      ) : null}

      {ambiguity !== null ? (
        <AmbiguityDialog
          title={ambiguity.title}
          reasons={ambiguity.reasons}
          onInsertAnyway={ambiguity.rerun}
          onCancel={() => setAmbiguity(null)}
        />
      ) : null}

      {tryItOpen ? <StartRunDialog onClose={() => setTryItOpen(false)} /> : null}

      <TriggersDialog
        open={triggersDialogOpen}
        onClose={() => setTriggersDialogOpen(false)}
        assignments={triggers.groups}
        editing={null}
      />

      <UseInRepoDialog
        open={useDialogOpen}
        onClose={() => setUseDialogOpen(false)}
        pipelineId={pipelineId}
        workflowName={pipelineName}
        newestPublished={newestSummary ? viewRevisionSummary(newestSummary) : null}
        revisions={revisions}
        initialProjectId={scope ?? undefined}
        onAssigned={() => setPanel("used-in")}
      />
    </div>
  );
}

/**
 * The `Validate a YAML document` disclosure that carries contract § 7.2 row W8's
 * Validate panel inside the editor's YAML panel (`?panel=yaml`) — the home the
 * workflow page's YAML tab had, moved when the redesign retired that page.
 *
 * It is collapsed by default (the panel is a paste box, not the thing a reader
 * came to the YAML for) and mounts only when opened: a hidden textarea and a
 * button that talks to the server should not sit in the tab order of a panel
 * that shows neither. It is pinned to THIS workflow, so there is no pipeline
 * picker and the Validate button arms the moment the box holds text; the box is
 * seeded with the document the panel is already showing (the draft's YAML, or
 * the revision/run document under view). Only a caller with the library role
 * mounts it — drafts and validation are the library surface, and the panel's
 * own no-role refusal stays behind that as the honest fallback.
 *
 * The container wears the redesign's soft chrome (radius 10, 1px line); the
 * panel inside it is the M4 component unchanged, test ids and copy included.
 */
function YamlValidateDisclosure({
  pipelineId,
  slug,
  displayName,
  initialText,
}: {
  pipelineId: string;
  slug: string;
  displayName: string;
  initialText: string;
}) {
  const [open, setOpen] = useState(false);
  return (
    <div
      data-testid="yaml-validate-disclosure-block"
      className="shrink-0 rounded-[10px] border border-line p-[8px]"
    >
      <button
        type="button"
        aria-expanded={open}
        aria-controls={open ? "yaml-validate-panel" : undefined}
        onClick={() => setOpen((value) => !value)}
        className="flex w-full items-center gap-[6px] rounded-[10px] px-[6px] py-[6px] text-left font-mono text-[11px] text-muted hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
        data-testid="yaml-validate-disclosure"
        title="paste YAML, check it against this workflow before publishing"
      >
        <span aria-hidden="true">{open ? "▾" : "▸"}</span>
        Validate a YAML document
      </button>
      {open ? (
        <div id="yaml-validate-panel" className="mt-[8px]" data-testid="yaml-validate-panel-open">
          <ValidatePanel
            pipelines={[{ id: pipelineId, slug, displayName }]}
            canValidate
            pinnedPipelineId={pipelineId}
            initialText={initialText}
            headingId="yaml-validate-heading"
          />
        </div>
      ) : null}
    </div>
  );
}

export default StudioPage;
