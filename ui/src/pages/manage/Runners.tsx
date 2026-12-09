/**
 * Manage → Runners (redesign R7): the machines that execute agent work.
 *
 * The facts are exactly the ones Settings → Operations showed for the fleet
 * (`components/ops/WorkersPanel`): the worker's own name, where it is (the
 * hostname when it differs from the name, otherwise the build it runs — the
 * wire carries no pool or label list), its status in the app's own words and
 * glyphs, and its claim capacity as the scheduler reports it. The old panel
 * also carried the sandbox verdict per worker; the sandbox story is the
 * fleet's own surface (`components/Sandbox.tsx`, fed by
 * `GET /system/sandbox`) and is not this table's column, so it is not
 * duplicated here — what is not read here is not claimed here.
 *
 * "USED BY" prints `—`: no read connects a worker to the projects or runs it
 * serves (the scheduler answers capacity per worker, the run summary answers
 * the affinity worker's *id*, and nothing joins them), so the column says so
 * instead of guessing.
 *
 * Below the table the two reads that explain a stall stay where Operations
 * body had them: the `⊘ INTERRUPTED` callout (driven by
 * `SchedulerStatus.lease_expirations` plus the cross-project interrupted-run
 * list) and the launcher capability matrix, whose cells are probe results.
 * The queue/model tiles of Operations do not belong to Runners: the queue is
 * engine telemetry the redesign shows nowhere else yet, and models moved to
 * Agents & models (CONTRACT "What happens to the old app").
 */
import { useState } from "react";
import { useWorkers } from "../../api/queries";
import { formatAge } from "../../lib/format";
import { useSystemScheduler } from "../../api/runs";
import type { SchedulerStatus, Worker } from "../../api/types";
import { useReplicaName } from "../../api/replica";
import { OperationsBody } from "../../components/ops/OperationsBody";
import { isStale } from "../../components/ops/WorkersPanel";
import { ProblemBanner, Spinner } from "../../components/Feedback";
import { STATES } from "../../components/ds/states";
import { ManageTable, SectionHeader, SectionLabel } from "./ManageTable";
import type { ManageColumn, ManageRow } from "./ManageTable";

/** Worker status → the glyph + word pair the design assigns it. */
const STATUS_GLYPH: Record<Worker["status"], string> = {
  online: STATES.done.glyph,
  draining: STATES.waiting.glyph,
  offline: STATES.interrupted.glyph,
};

/** Worker status → the state colour the glyph + word is drawn in. Offline
 * carries the ⊘ of the interrupted state, so it wears that state's own
 * red-brown (review 15-1280-4) — never muted grey. */
const STATUS_CLASS: Record<Worker["status"], string> = {
  online: STATES.done.tagFg,
  draining: STATES.waiting.tagFg,
  offline: STATES.interrupted.tagFg,
};

/** One worker's claim capacity, as the scheduler reports it. */
type SchedulerWorkerLoad = SchedulerStatus["workers"][number];

const COLUMNS: ManageColumn[] = [
  // Review 15-1280-6: NAME is a mono pod name, not half the page; WHERE
  // carries the location and gets the room.
  { key: "name", label: "Name", className: "w-[30%]" },
  { key: "where", label: "Where", className: "w-[28%]" },
  { key: "status", label: "Status", className: "w-[15%]" },
  { key: "busy", label: "Busy", className: "w-[12%]" },
  { key: "usedBy", label: "Used by" },
];

/** Where the worker runs: the hostname when it is a second name, else the
 * build it runs. The wire has no pool/label field to prefer over them. */
function whereText(worker: Worker): string {
  return worker.hostname !== worker.name ? worker.hostname : worker.version;
}

/** `{active} of {capacity}` claims, or the honest `—` while the scheduler has
 * not answered / does not list this worker. */
function busyText(load: SchedulerWorkerLoad | null, pending: boolean): string {
  if (!load) return pending ? "…" : "—";
  return `${load.active_attempts} of ${load.capacity}`;
}

export default function RunnersSection() {
  const workers = useWorkers();
  const scheduler = useSystemScheduler();

  // A runner offline for more than a day is not listed, only counted (the
  // same rule as the Operations panel): production piles up one dead pod
  // name per rollout, and listing them buried the live worker.
  const now = Date.now();
  const all = workers.data?.items ?? [];
  const kept = all.filter((worker) => !isStale(worker, now));
  const staleCount = all.length - kept.length;
  // Every rollout leaves an offline pod name, so a busy day buries the live
  // runner under dozens of them: live runners first, the recently-offline
  // ones folded behind one line (the Operations panel's treatment).
  const [showOffline, setShowOffline] = useState(false);
  const live = kept.filter((worker) => worker.status !== "offline");
  // Most recently seen first, so the pod that just died is on top.
  const recentOffline = kept
    .filter((worker) => worker.status === "offline")
    .sort((a, b) => (b.last_heartbeat_at ?? "").localeCompare(a.last_heartbeat_at ?? ""));
  const items = showOffline ? [...live, ...recentOffline] : live;
  const loadFor = (name: string): SchedulerWorkerLoad | null =>
    scheduler.data?.workers.find((entry) => entry.name === name) ?? null;

  const rows: ManageRow[] = items.map((worker) => ({
    id: worker.id,
    cells: {
      name: (
        <span className="font-mono" data-testid={`runner-name-${worker.name}`}>
          {worker.name}
        </span>
      ),
      where: (
        <span
          className="font-mono text-[12px]"
          title={`version ${worker.version}`}
          data-testid={`runner-where-${worker.name}`}
        >
          {whereText(worker)}
          {/* The host tag belongs to WHERE (review 15-1280-6), not to the
              name. */}
          {worker.hostname !== worker.name ? null : (
            <span className="font-sans text-[11.5px] font-normal text-muted">{" · "}same host</span>
          )}
        </span>
      ),
      status: (
        <span className="flex flex-col">
          <span
            className={`inline-flex items-center gap-[5px] font-mono text-[11.5px] font-semibold ${STATUS_CLASS[worker.status]}`}
            data-testid={`runner-status-${worker.name}`}
          >
            <span aria-hidden="true">{`${STATUS_GLYPH[worker.status]} `}</span>
            {worker.status}
          </span>
          {/* When an offline runner was last seen, on its own line (it wrapped
              mid-phrase beside the status). */}
          {worker.status === "offline" && worker.last_heartbeat_at ? (
            <span
              className="whitespace-nowrap font-mono text-[11px] text-muted"
              data-testid={`runner-seen-${worker.name}`}
            >{`seen ${formatAge(worker.last_heartbeat_at)} ago`}</span>
          ) : null}
        </span>
      ),
      busy: (
        <span className="font-mono text-[12px]" data-testid={`runner-busy-${worker.name}`}>
          {busyText(loadFor(worker.name), scheduler.isPending)}
        </span>
      ),
      usedBy: (
        <span className="text-muted" data-testid={`runner-used-${worker.name}`}>
          —
        </span>
      ),
    },
  }));

  const replica = useReplicaName();
  return (
    <div className="flex flex-col gap-[18px]" data-testid="manage-runners">
      {/* No org-admin gate: `GET /api/v1/workers` and
        `GET /api/v1/system/scheduler` are session-only by contract, which is
        what OperationsBody relied on as well — its one admin decision was the
        ModelsPanel's secret labels, and models are Agents & models now. */}
      <SectionHeader title="Runners" blurb="Machines that run agents and workflows." />

      {workers.isPending ? <Spinner label="Loading runners" /> : null}
      {workers.error ? (
        <ProblemBanner
          error={workers.error}
          fallback="The worker list could not be loaded."
          subject="the fleet"
          retry={{ onClick: () => void workers.refetch(), pending: workers.isFetching }}
        />
      ) : null}

      <ManageTable
        columns={COLUMNS}
        rows={rows}
        empty={
          all.length === 0
            ? "No runners have registered. Start one with communication worker."
            : "No runner is online. A new one may still be starting."
        }
        testid="manage-runners-table"
      />
      {recentOffline.length > 0 ? (
        <p className="-mt-[8px] text-[12.5px] text-muted" data-testid="manage-runners-offline-line">
          {recentOffline.length} {recentOffline.length === 1 ? "runner" : "runners"} offline in the
          last day
          <button
            type="button"
            onClick={() => setShowOffline((current) => !current)}
            aria-expanded={showOffline}
            className="ml-[6px] text-[12.5px] text-accent-text underline underline-offset-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
            data-testid="manage-runners-offline-toggle"
          >
            {showOffline ? "Hide" : "Show"}
          </button>
        </p>
      ) : null}
      {staleCount > 0 ? (
        <p className="-mt-[8px] text-[12px] text-muted" data-testid="manage-runners-stale-note">
          {staleCount} {staleCount === 1 ? "runner" : "runners"} offline for more than a day{" "}
          {staleCount === 1 ? "is" : "are"} not listed.
        </p>
      ) : null}

      {/* The rest of what Operations showed: health, the queue, the sandbox
        verdicts, what each agent can do, identity & storage, about. */}
      <div>
        <SectionLabel testid="manage-runners-server-label">This server</SectionLabel>
        {/* Which API replica answered the last request (it came off the old
          Settings page with the rest of this surface). */}
        <p className="mb-[10px] font-mono text-[11px] text-muted" data-testid="replica-badge">
          replica: {replica}
        </p>
        <OperationsBody embedded />
      </div>
    </div>
  );
}
