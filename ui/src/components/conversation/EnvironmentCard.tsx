/**
 * The turn's repository-declared environment, in the transcript (ADR-0093
 * point 6, TODO Dogfood D3).
 *
 * The worker journals three phases per turn (`conversation.environment.*`),
 * and the fold (`api/transcript.ts`) keeps them as ONE item that changes
 * state in place. This file renders that item:
 *
 * - `preparing` — a card the shape of `MailCard`'s frame (border, radius,
 *   padding tokens): what is being installed, the file it comes from, and the
 *   honest "first run, this can take a few minutes", then the install's last
 *   lines as the worker repeats the preparing row with its log tail (every
 *   few seconds, only when the log moved) — progress, not a silent spinner.
 * - `prepared` — NO card. One muted system-style line, the same
 *   `font-mono text-[11px] text-muted` shape the fold's system rows wear:
 *   the environment and its versions. A cached hit ends `· cached`; a cold
 *   run ends `· ready in <seconds> s` with the worker's own measured time,
 *   and its install log tail sits under the line behind a collapsed `Log`.
 *   The full version list rides the `title` tooltip — the reading line shows
 *   at most six tools, because eight pinned tools are a table, not a line.
 * - `failed` — a card in `TurnFailureNotice`'s warning tone: the failure, the
 *   worker's error text, and the log tail behind a collapsed `Log`
 *   disclosure (the error-details-r6 treatment: evidence in the DOM, off the
 *   reading line). One muted sentence says what the failure means to the
 *   turn: the agent runs anyway, on the base image without the tools the
 *   file declares.
 *
 * Nothing here invents a version, a duration or a failure: every field is
 * the worker's own journal row, and an unmapped environment kind prints the
 * wire's word rather than a guessed label.
 */
import type { ReactNode, SyntheticEvent } from "react";
import { Fragment } from "react";
import { STATES } from "../ds/states";
import type { TranscriptItem } from "../../api/transcript";

type EnvironmentItem = Extract<TranscriptItem, { kind: "environment" }>;

/** The environment kind as a person reads it; an unmapped kind keeps the
 * wire's own word rather than a guessed label. */
export function envKindLabel(kind: string): string {
  switch (kind) {
    case "mise":
      return "mise";
    case "tool-versions":
      return "mise (.tool-versions)";
    case "devbox":
      return "devbox";
    case "devenv":
      return "devenv";
    case "flake":
      return "Nix flake";
    default:
      return kind;
  }
}

/**
 * A log disclosure opens at its tail: the last lines are the ones that say
 * how the preparation ended (a review found the failed card's Log opening on
 * "unpacking …" with the error out of sight).
 */
function showLogTail(event: SyntheticEvent<HTMLDetailsElement>) {
  const details = event.currentTarget;
  if (!details.open) return;
  const pre = details.querySelector("pre");
  if (pre) pre.scrollTop = pre.scrollHeight;
}

/** How many tools the reading line shows before `+N more`. */
const MAX_VERSIONS = 6;

/**
 * The tools every Nix dev shell carries (stdenv and its wrappers). A Nix kind
 * reports its whole PATH, so sorted by name these filled the line ("bash ·
 * bash-interactive · binutils …") and the tools the repository declared —
 * java, gradle, go — fell behind `+21 more` (production chat 01a25700-a688).
 * They still count and still sit in the tooltip; they just read last.
 */
const NIX_SHELL_BASE = new Set([
  "bash",
  "bash-interactive",
  "binutils",
  "binutils-wrapper",
  "bzip2",
  "coreutils",
  "diffutils",
  "file",
  "findutils",
  "gawk",
  "gcc",
  "gcc-wrapper",
  "glibc",
  "gnugrep",
  "gnumake",
  "gnused",
  "gnutar",
  "gzip",
  "patch",
  "patchelf",
  "pkg-config-wrapper",
  "xz",
]);

/**
 * The tools devenv adds to every shell it builds (its own CLI, the cachix
 * client, the nixd language server). They are not what the repository
 * declared, so they read after it: the review of production chat 01a2574d's
 * line found "cachix · devenv · gradle · nixd · openjdk" leading with them.
 */
const DEVENV_TOOLING = new Set(["cachix", "devenv", "nixd"]);

/** `name version` pairs: the declared tools by name, then devenv's own
 * tooling, then the Nix shell's standard tools — the order the line reads in. */
export function versionPairs(versions: Record<string, string>): string[] {
  const names = Object.keys(versions).sort();
  const rank = (tool: string) => (NIX_SHELL_BASE.has(tool) ? 2 : DEVENV_TOOLING.has(tool) ? 1 : 0);
  const ordered = [0, 1, 2].flatMap((r) => names.filter((tool) => rank(tool) === r));
  return ordered.map((tool) => `${tool} ${versions[tool]}`);
}

/** The versions segment: pairs joined by ` · `, at most 6 then `+N more`. */
export function environmentVersionsText(versions: Record<string, string>): string {
  const pairs = versionPairs(versions);
  if (pairs.length <= MAX_VERSIONS) return pairs.join(" \u00b7 ");
  return [...pairs.slice(0, MAX_VERSIONS), `+${pairs.length - MAX_VERSIONS} more`].join(" \u00b7 ");
}

/** The worker's measured wall time as the line's tail: one decimal under 10
 * seconds (`5.4 s`), an integer above (`31 s`) — a cold install is not
 * measured in tenths. */
export function environmentDurationText(durationMs: number): string {
  const seconds = durationMs / 1000;
  // A preparation with nothing to install (a tool-less mise.toml) finishes in
  // milliseconds; "0.0 s" read like a missing measurement.
  if (seconds < 0.1) return "under 0.1 s";
  return seconds < 10 ? `${seconds.toFixed(1)} s` : `${Math.round(seconds)} s`;
}

/**
 * The prepared line's whole text:
 * `Environment: <kindLabel> (<file>) · go 1.27.4 · node 24.22.3 · ready in 31 s`.
 */
export function environmentLineText(item: EnvironmentItem): string {
  const parts = [`Environment: ${envKindLabel(item.envKind)} (${item.file})`];
  const versions = environmentVersionsText(item.versions);
  if (versions) parts.push(versions);
  if (item.cached) {
    parts.push("cached");
  } else if (item.durationMs !== null) {
    parts.push(`ready in ${environmentDurationText(item.durationMs)}`);
  }
  return parts.join(" \u00b7 ");
}

/** Hosts a preparation's log shows the egress allowlist refusing (curl's
 * "CONNECT tunnel failed, response 403" through the sandbox proxy). A tool
 * that tries an extra cache (devenv's cachix) and carries on prints these
 * as errors; the card names them so a working preparation does not read as
 * a failing one (ninth screenshot review). */
export function refusedHosts(lines: readonly string[]): string[] {
  const hosts = new Set<string>();
  for (const line of lines) {
    if (!/CONNECT tunnel failed, response 403/.test(line)) continue;
    const url = line.match(/'(https?:\/\/[^'/]+)/);
    if (url) hosts.add(url[1].replace(/^https?:\/\//, ""));
  }
  return [...hosts].sort();
}

function RefusedNote({
  lines,
  testid,
  done = false,
}: {
  lines: readonly string[];
  testid: string;
  /** The finished line speaks in the past tense: the preparation carried on. */
  done?: boolean;
}): ReactNode {
  const hosts = refusedHosts(lines);
  if (hosts.length === 0) return null;
  return (
    <p className="m-0 text-[11.5px] text-muted" data-testid={testid}>
      The egress allowlist refused {hosts.join(", ")}; the preparation{" "}
      {done ? "carried" : "carries"} on without {hosts.length === 1 ? "it" : "them"}.
    </p>
  );
}

export interface EnvironmentCardProps {
  item: EnvironmentItem;
}

/** One environment item, in its phase's treatment. The prepared state is a
 * muted system-style line, not a card — the environment is ready, and a card
 * for a finished fact is a banner the reader has to dismiss. */
export function EnvironmentCard({ item }: EnvironmentCardProps): ReactNode {
  if (item.state === "prepared") {
    const full = versionPairs(item.versions).join(" \u00b7 ");
    const line = (
      <p
        data-testid="environment-line"
        role="status"
        title={full || undefined}
        className="m-0 font-mono text-[11px] text-muted"
      >
        {environmentLineText(item)
          .split(" \u00b7 ")
          .map((segment, index) => (
            // Each "tool version" stays on one line; the line breaks only
            // between segments (a review found "bash / 5.3p20" split).
            <Fragment key={index}>
              {index > 0 ? " \u00b7 " : null}
              <span className="whitespace-nowrap">{segment}</span>
            </Fragment>
          ))}
      </p>
    );
    // A cold run's install log rides under the line, collapsed (the failed
    // card's `Log` treatment); a cached hit has no log and stays one line.
    if (item.cached || item.logTail.length === 0) return line;
    return (
      <div>
        {line}
        <details className="pt-[2px]" data-testid="environment-line-log" onToggle={showLogTail}>
          <summary className="w-fit cursor-pointer font-mono text-[11px] text-muted underline decoration-line-strong underline-offset-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent">
            Log
          </summary>
          <pre
            role="region"
            tabIndex={0}
            aria-label="Environment log tail"
            className="mt-[2px] max-h-[240px] overflow-auto whitespace-pre-wrap break-words font-mono text-[10.5px] text-faint focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
          >
            {item.logTail.join("\n")}
          </pre>
          <RefusedNote lines={item.logTail} testid="environment-line-refused" done />
        </details>
      </div>
    );
  }

  if (item.state === "preparing") {
    return (
      <div
        data-testid="environment-card"
        role="status"
        className="overflow-hidden rounded-[10px] border border-line bg-surface"
      >
        <div className="flex items-center gap-2 px-[10px] py-2">
          <span aria-hidden="true" className="animate-pulse text-st-running-strong">
            {"\u25cf"}
          </span>
          <span className="text-[12.5px] text-ink">Preparing environment</span>
        </div>
        <div className="border-t border-line-soft px-[10px] py-2 font-mono text-[10.5px] text-ink-2">
          {envKindLabel(item.envKind)} {"\u00b7"} {item.file}
        </div>
        <p className="m-0 border-t border-line-soft px-[10px] py-2 text-[12.5px] text-muted">
          First run for this file — installing tools. This can take a few minutes.
        </p>
        {item.logTail.length > 0 ? (
          // The live tail, shown (not collapsed): while preparing it is the
          // only sign of progress. aria-live off — the card's status role
          // already announced the preparation; a line every few seconds
          // would drown the reader.
          <pre
            data-testid="environment-card-log"
            aria-live="off"
            aria-label="Environment log tail"
            // A flex column packed to the end: when wrapped lines overflow
            // the box (long Nix URLs at 390), the oldest clip at the top and
            // the newest line stays whole at the bottom (review: the box
            // showed the oldest lines and cut the newest off).
            className="m-0 flex max-h-[148px] flex-col justify-end overflow-hidden whitespace-pre-wrap break-words border-t border-line-soft px-[10px] py-2 font-mono text-[10.5px] text-faint"
          >
            {item.logTail.map((line, index) => (
              <span key={index} className="block shrink-0">
                {line}
              </span>
            ))}
          </pre>
        ) : null}
        {refusedHosts(item.logTail).length > 0 ? (
          <div className="border-t border-line-soft px-[10px] py-[6px]">
            <RefusedNote lines={item.logTail} testid="environment-card-refused" />
          </div>
        ) : null}
      </div>
    );
  }

  // Failed: the same warning frame `TurnFailureNotice` wears — the turn kept
  // going, so this is a journal fact on the transcript's terms, not an alarm.
  const failed = STATES.failed;
  return (
    <div
      data-testid="environment-card-failed"
      role="status"
      className="rounded-[10px] border border-st-failed-pale-edge bg-st-failed-pale-body px-[12px] py-[10px] text-st-failed-pale-fg"
    >
      <div className="flex items-baseline gap-2 text-[12.5px]">
        <span className={`shrink-0 font-mono text-[10.5px] ${failed.tagFg}`}>
          <span aria-hidden="true">{failed.glyph} </span>
          <span className="sr-only">Environment failed. </span>
        </span>
        <span>Environment could not be prepared</span>
      </div>
      <div className="pt-[2px] font-mono text-[10.5px] text-muted">
        {envKindLabel(item.envKind)} {"\u00b7"} {item.file}
      </div>
      <p className="m-0 wrap-anywhere pt-[2px] text-[12.5px]">
        {item.error ?? "The worker reported no detail."}
      </p>
      {item.logTail.length > 0 ? (
        // Collapsed by default, exactly as `TurnFailureNotice`'s `Details`:
        // the log is evidence — in the DOM, keyboard-reachable, and off the
        // reading line until someone asks for it.
        <details
          className="pt-[4px]"
          data-testid="environment-card-failed-log"
          onToggle={showLogTail}
        >
          <summary className="w-fit cursor-pointer text-[11px] font-semibold text-muted underline decoration-line-strong underline-offset-2 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent">
            Log
          </summary>
          <pre
            role="region"
            tabIndex={0}
            aria-label="Environment log tail"
            className="mt-[2px] max-h-[240px] overflow-auto whitespace-pre-wrap break-words font-mono text-[10.5px] text-faint focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
          >
            {item.logTail.join("\n")}
          </pre>
        </details>
      ) : null}
      <p className="m-0 pt-[4px] text-[11px] text-muted">
        The agent runs on the base image, without the tools {item.file} declares.
      </p>
    </div>
  );
}

/**
 * A run's items with every environment item cut out and printed in its place.
 * Same shape as `renderSplitAtTurnFailures`: a run with no environment item
 * returns exactly one call to `renderItems`, so an unaffected conversation
 * renders the identical tree. Exported for tests: it is pure, and it is the
 * whole behaviour of this surface's cut.
 */
export function renderItemsWithEnvironment(
  items: TranscriptItem[],
  keyBase: string,
  renderItems: (items: TranscriptItem[]) => ReactNode,
): ReactNode {
  if (!items.some((item) => item.kind === "environment")) return renderItems(items);
  const blocks: ReactNode[] = [];
  let run: TranscriptItem[] = [];
  const flush = (index: number) => {
    if (run.length > 0) {
      blocks.push(<Fragment key={`${keyBase}-envrun-${index}`}>{renderItems(run)}</Fragment>);
      run = [];
    }
  };
  let runIndex = 0;
  let envIndex = 0;
  for (const item of items) {
    if (item.kind === "environment") {
      flush(runIndex++);
      blocks.push(<EnvironmentCard key={`${keyBase}-env-${envIndex++}-${item.id}`} item={item} />);
    } else {
      run.push(item);
    }
  }
  flush(runIndex);
  return <>{blocks}</>;
}
