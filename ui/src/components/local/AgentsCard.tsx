/**
 * AgentsCard — the local profile's first-run block (ADR-0096 L-D5): what
 * coding agents THIS computer has, whether each is signed in, and what to run
 * next. It renders on Home only when `GET /auth/providers` said `local: true`,
 * i.e. only against a `communication local` server — a team deployment has many
 * machines and no honest answer to the question, so its server does not mount
 * the endpoint at all (404) and this component draws nothing.
 *
 * The rows are `GET /api/v1/local/agents` verbatim, which is
 * `internal/agent/discovery` verbatim — the same probe and the same hint
 * strings `communication doctor --agents` prints. Nothing here infers an
 * install from a guess, and nothing here upgrades discovery's honest "we could
 * not tell" into either good or bad news:
 *
 * - `Ready` is exactly `acp_ok` plus a conclusive `signed_in: true`.
 * - a harness discovery found on disk, with no adapter, is "Installed, adapter
 *   missing" — not broken, and not the guess any other row would be;
 * - `acp_unknown` is "Couldn't check", not failed;
 * - a null `signed_in` never becomes "Not signed in".
 *
 * Layout follows the redesigned Home's right column (handoff README §2,
 * CONTRACT.md): a mono section label, flat rows, state as glyph + word, tokens
 * only. The rows wrap rather than scroll at 390, and the two controls reach 44px
 * there.
 */
import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { apiFetch, problemOf } from "../../api/client";
import type { components } from "../../api/schema";
import { Alert } from "../ds/Alert";
import { Button } from "../ds/Button";
import { Row, StatusChip } from "../ds/Row";
import type { StateName } from "../ds/states";
import { Spinner } from "../Feedback";
import { SectionLabel } from "../home/SectionLabel";
import { formatAge } from "../../lib/format";
import { useAuthProviders } from "../../lib/authProviders";

type LocalAgent = components["schemas"]["LocalAgent"];
type LocalAgentList = components["schemas"]["LocalAgentList"];

/**
 * Whether this replica is a local one, read through the one `useAuthProviders`
 * definition the sign-in page shares (`ui/src/lib/authProviders.ts`) so the two
 * screens never hold two answers to one question.
 *
 * `false` while the read is in flight or has failed: the card is an addition to
 * Home, never a blocker, and it must never flash onto a team deployment between
 * the request and its answer.
 */
export function useIsLocalProfile(): boolean {
  return useAuthProviders().data?.local === true;
}

/**
 * Query key for the agent rows. The nonce is part of it so a "Check again" both
 * bypasses the server's 60 s cache (`?refresh=1`) and cannot be answered from
 * this client's cache of the previous probe.
 */
export function localAgentsKey(nonce: number) {
  return ["local", "agents", nonce] as const;
}

/** `GET /api/v1/local/agents` — the same machine's catalog. */
export function useLocalAgents(nonce: number) {
  return useQuery<LocalAgentList>({
    queryKey: localAgentsKey(nonce),
    queryFn: () =>
      apiFetch<LocalAgentList>(
        nonce > 0 ? "/api/v1/local/agents?refresh=1" : "/api/v1/local/agents",
      ),
  });
}

/** One row's verdict: the chip it gets and whether anything is still to do. */
export interface AgentRowStatus {
  state: StateName;
  label: string;
  /** True only for a row with nothing left to fix — which shows no hint. */
  ready: boolean;
  /**
   * True when the honest next step is another look rather than a command: a row
   * nobody finished probing has not proved what, if anything, is missing, so
   * "Check again" is the only action the card can offer it.
   */
  recheck: boolean;
}

/**
 * The row's tag, decided by the state first and by the paths only afterwards.
 *
 * The four labels the first-run screen promises — Ready, Installed, adapter
 * missing, Not signed in, Not installed — are the four facts discovery can
 * establish; the rest are what the same fields say when the story is less tidy,
 * spelled as the weak claim they are rather than as a failure.
 *
 * The order is not cosmetic. `adapter_path: null` means "nobody saw an
 * adapter", which is only evidence about the adapter when somebody looked: the
 * timeout path reports every row `acp_unknown` with both paths null, and a card
 * that read that as "Installed, adapter missing" would be claiming an install
 * nobody observed. So the state — the one field that says who looked — is
 * consulted before any path.
 *
 * The state names below are the `ds/states` set, one glyph per state, and only
 * one of them is a letter: `info`'s "i", which the tag's own `uppercase` renders
 * as a bare "I" — a stray capital, not a glyph. Nothing here is information at
 * that strength, so the one row that would have taken `info` (`acp_ok` with an
 * unproven sign-in) takes `queued`: the honest "not settled yet", and the
 * difference from "Not installed" rides on the word, which is what the state set
 * is for (rule 06: glyph + word + colour, never colour alone).
 */
export function agentRowStatus(agent: LocalAgent): AgentRowStatus {
  if (agent.state === "not_installed") {
    return { state: "queued", label: "Not installed", ready: false, recheck: false };
  }
  // A probe that ran out of time, or was cancelled, proved nothing — not that
  // the agent works, not that it is broken, and not whether it is installed at
  // all. Its action is another look, not a command.
  if (agent.state === "acp_unknown") {
    return { state: "queued", label: "Couldn't check", ready: false, recheck: true };
  }
  // The adapter was spawned and answered badly. That is the one state that is
  // a fault, and the row that may carry an install or sign-in hint to fix it.
  if (agent.state === "acp_failed") {
    return { state: "failed", label: "Adapter failed to start", ready: false, recheck: false };
  }
  // `found` is the state whose whole meaning is "the harness, no adapter"; the
  // one null path below that state is the gap discovery named.
  if (agent.state === "found" && agent.adapter_path === null) {
    return {
      state: "waiting",
      label: "Installed, adapter missing",
      ready: false,
      recheck: false,
    };
  }
  if (agent.signed_in === false) {
    return { state: "waiting", label: "Not signed in", ready: false, recheck: false };
  }
  if (agent.state === "acp_ok") {
    if (agent.signed_in === true) {
      return { state: "done", label: "Ready", ready: true, recheck: false };
    }
    // acp_ok with an unknown credential state: the adapter answers, nobody
    // proved the sign-in either way. Not "Ready", and not "Not signed in" — and
    // not the `info` tag either, whose glyph renders as a bare "I".
    return {
      state: "queued",
      label: "Installed, sign-in unknown",
      ready: false,
      recheck: false,
    };
  }
  // `found` with an adapter on disk nobody handshook: the state and the path
  // disagree, and the weaker claim wins.
  return { state: "queued", label: "Couldn't check", ready: false, recheck: true };
}

/** The card's copy-button classes: 44px on phone, inline chip above it. */

const COPY_CLASS =
  "shrink-0 rounded-[3px] border border-line px-[6px] py-[2px] font-mono text-[10px] text-muted hover:border-line-strong hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent min-h-[44px] min-[560px]:min-h-[20px]";

/**
 * The block itself. Mounted by Home only when `useIsLocalProfile()` is true, so
 * every read below is a read a local server can answer.
 */
export function AgentsCard() {
  const [nonce, setNonce] = useState(0);
  const agents = useLocalAgents(nonce);
  const list = agents.data?.agents ?? [];
  const busy = agents.isFetching;
  // An error always says so, even when rows from an earlier probe are still on
  // screen: rows that may be minutes old must not be allowed to look like the
  // answer to a check that just failed.
  const failed = agents.isError;
  const checkedAgo = agents.data ? formatAge(agents.data.checked_at) : null;

  return (
    <section data-testid="local-agents">
      <div className="flex items-center gap-[10px]">
        <SectionLabel testid="local-agents-label">Agents on this computer</SectionLabel>
        <button
          type="button"
          data-testid="local-agents-refresh"
          disabled={busy}
          onClick={() => setNonce((n) => n + 1)}
          className="ml-auto shrink-0 font-mono text-[10.5px] text-accent-text underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent disabled:text-faint min-h-[44px] min-[560px]:min-h-[20px]"
        >
          {busy ? "checking…" : "Check again"}
        </button>
      </div>

      {checkedAgo && !busy ? (
        <p
          data-testid="local-agents-checked"
          className="-mt-[6px] mb-[8px] font-mono text-[10.5px] text-faint"
        >
          checked {checkedAgo} ago
        </p>
      ) : null}

      {agents.isPending && agents.data === undefined ? (
        <div data-testid="local-agents-loading">
          <Spinner label="Checking this computer" />
        </div>
      ) : null}

      {failed ? (
        <div data-testid="local-agents-error">
          <Alert
            state="failed"
            label="CHECK FAILED"
            role="alert"
            testid="local-agents-error-alert"
            action={
              <Button
                variant="secondary"
                compact
                onClick={() => setNonce((n) => n + 1)}
                className="min-h-[44px] min-[560px]:min-h-[26px]"
              >
                Try again
              </Button>
            }
          >
            {(() => {
              const problem = problemOf(agents.error);
              return problem.detail ? `${problem.title}: ${problem.detail}` : problem.title;
            })()}
          </Alert>
        </div>
      ) : null}

      {agents.data ? (
        <ul className="flex flex-col gap-[8px]" data-testid="local-agents-rows">
          {list.map((agent) => {
            const status = agentRowStatus(agent);
            return (
              <li key={agent.id} data-testid={`local-agent-${agent.id}`}>
                {/* One box per agent, and every part of the row inside it. The
                    ROW-I base is a 34px single line; a row with a command under
                    it is two lines, so the box is `h-auto items-stretch flex-col`
                    and keeps the 34px floor (44px on a phone) as its MINIMUM.
                    The version was the one part that used to be printed on a
                    third line under the box's own border — a fact outside the
                    box that reports it is a fact the box does not own. */}
                <Row
                  data-testid={`local-agent-row-${agent.id}`}
                  className="h-auto min-h-[34px] flex-col items-stretch gap-[4px] py-[7px]"
                >
                  <span className="flex min-w-0 flex-wrap items-center gap-x-[9px] gap-y-[3px]">
                    <span className="min-w-0 text-[13px] font-semibold text-ink">{agent.name}</span>
                    <StatusChip
                      state={status.state}
                      label={status.label}
                      labelProps={{ "data-testid": `local-agent-tag-${agent.id}` }}
                    />
                    {/* No version is an unobserved version, and "no version" was
                        read as a verdict. Nothing stands where a version nobody
                        saw would go. */}
                    {agent.version !== null ? (
                      <span
                        data-testid={`local-agent-version-${agent.id}`}
                        className="ml-auto shrink-0 self-center font-mono text-[11px] text-muted"
                      >
                        {agent.version}
                      </span>
                    ) : null}
                  </span>
                  {status.recheck ? (
                    // No server hint is rendered on a row nobody probed: the one
                    // command discovery would offer here is an install, and an
                    // unprobed row has not shown anything is missing. The honest
                    // action for it is the same look the caller just missed.
                    <div
                      data-testid={`local-agent-hint-${agent.id}`}
                      className="flex min-w-0 items-start gap-[6px]"
                    >
                      <span className="min-w-0 flex-1 font-mono text-[11.5px] text-faint">
                        Nobody finished checking this one.
                      </span>
                      <button
                        type="button"
                        aria-label={`Check ${agent.name} again`}
                        data-testid={`local-agent-check-again-${agent.id}`}
                        disabled={busy}
                        onClick={() => setNonce((n) => n + 1)}
                        className={COPY_CLASS}
                      >
                        Check again
                      </button>
                    </div>
                  ) : !status.ready && agent.hint !== null ? (
                    <div
                      data-testid={`local-agent-hint-${agent.id}`}
                      className="flex min-w-0 items-start gap-[6px]"
                    >
                      <code className="min-w-0 flex-1 break-all font-mono text-[11.5px] text-ink-2 [user-select:all]">
                        {agent.hint}
                      </code>
                      <CopyHint value={agent.hint} testid={`local-agent-hint-copy-${agent.id}`} />
                    </div>
                  ) : null}
                </Row>
              </li>
            );
          })}
        </ul>
      ) : null}
    </section>
  );
}

/**
 * jsdom has no clipboard and a non-secure context may lack one: the button is a
 * no-op there, and the command stays on screen as selectable text either way —
 * the card's point is the command, the button only saves typing it.
 */
function CopyHint({ value, testid }: { value: string; testid: string }) {
  return (
    <button
      type="button"
      aria-label={`Copy the command to install or sign in: ${value}`}
      data-testid={testid}
      data-clipboard-value={value}
      className={COPY_CLASS}
      onClick={(event) => {
        const clip = navigator.clipboard;
        if (!clip) return;
        // Captured before the await: the promise may land after the card has
        // unmounted (a Home re-render, a route change), and writing into a
        // detached button would be both a no-op and an unhandled rejection.
        const node = event.currentTarget;
        void clip.writeText(value).then(
          () => {
            if (!node.isConnected) return;
            node.textContent = "copied";
            window.setTimeout(() => {
              if (node.isConnected) node.textContent = "copy";
            }, 2000);
          },
          () => {},
        );
      }}
    >
      copy
    </button>
  );
}

/** The card's default export, for Home's import. */
export default AgentsCard;
