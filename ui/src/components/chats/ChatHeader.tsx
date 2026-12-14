/**
 * ChatHeader — 54px thread header with title, repo chip, participants,
 * control actions and details/artifacts/shows access behind the "…" menu
 * (redesign R3; the Shows row is ADR-0097 § 4's reader entry).
 *
 * Desktop is the one 54px row; below 768px it breaks into two: row 1 = back
 * arrow · title (full width) · "…" menu, row 2 = repo chip · status line.
 */
import { Fragment, useRef, useState } from "react";
import { Link } from "react-router";
import { IconArrowLeft, IconDots } from "@tabler/icons-react";
import { routes } from "../../lib/routes";
import { FormError } from "../Feedback";
import { Menu, type MenuEntry } from "../ds/Menu";
import { STATES, TURN_STATE, stateOf } from "../ds/states";
import type { ConversationSession } from "../conversation/useConversationSession";

function headerTurnBadge(session: ConversationSession): {
  label: string;
  className: string;
} | null {
  const described = session.described;
  if (!described || (!described.record && !described.active)) return null;
  const spec = STATES[stateOf(TURN_STATE[described.status])];
  switch (described.status) {
    case "running":
    case "leased":
      return { label: "● running", className: spec.tagFg };
    case "completed":
      return { label: "✓ done", className: spec.tagFg };
    case "cancelled":
      return { label: "⊘ cancelled", className: spec.tagFg };
    case "failed":
      return { label: "× failed", className: spec.tagFg };
    case "interrupted":
      return { label: "⊘ interrupted", className: spec.tagFg };
    case "queued":
      return { label: "· queued", className: spec.tagFg };
    default:
      return { label: `${spec.glyph} ${described.status}`, className: spec.tagFg };
  }
}

function headerControllerText(session: ConversationSession): string | null {
  const { control, isController, nameOf } = session;
  if (!control) return null;
  if (isController) return "you control";
  if (control.kind === "human") {
    const owner =
      control.display_name ??
      (control.user_id ? nameOf?.(control.user_id) : undefined) ??
      "someone";
    return `${owner} controls`;
  }
  if (control.kind === "run_attempt") return "run controls";
  return "no controller";
}

export interface ChatHeaderProps {
  session: ConversationSession;
  projectId: string;
  scope: string | null;
  repositoryName: string | null;
  wholeProject: boolean;
  participants: readonly string[];
  showBack?: boolean;
  onOpenDetails: () => void;
  onOpenArtifacts: () => void;
  /** The "Shows" entry, when the thread has drawn anything (ADR-0097 § 4). Omit
   * it and the menu does not carry the row: a thread with no visuals has no
   * Shows to open, and the caller knows that from the conversation's own list
   * read, not from a guess. */
  onOpenShows?: () => void;
}

export function ChatHeader({
  session,
  projectId,
  scope,
  repositoryName,
  wholeProject,
  participants,
  showBack = false,
  onOpenDetails,
  onOpenArtifacts,
  onOpenShows,
}: ChatHeaderProps) {
  const [menuOpen, setMenuOpen] = useState(false);
  const menuTriggerRef = useRef<HTMLButtonElement>(null);

  const {
    data,
    control,
    isController,
    roleKnown,
    canRequestControl,
    status,
    takeControl,
    returnControl,
  } = session;

  if (!data) return null;

  const agentName = data.agent_profile_name ?? "agent";
  const peopleLabel =
    participants.length > 0 ? `${participants.join(", ")} · ${agentName}` : agentName;
  const controlError = takeControl.error ?? returnControl.error ?? null;
  const turnBadge = headerTurnBadge(session);
  const controllerText = headerControllerText(session);
  const sessionLauncher = data.agent_session?.launcher_id ?? null;

  const statusParts: { key: string; node: React.ReactNode }[] = [];
  if (turnBadge) {
    statusParts.push({
      key: "turn",
      node: (
        <span
          data-testid="turn-status"
          className={`shrink-0 whitespace-nowrap ${turnBadge.className}`}
        >
          {turnBadge.label}
        </span>
      ),
    });
  }
  if (controllerText) {
    statusParts.push({
      key: "controller",
      node: (
        <span data-testid="controller-badge" className="shrink-0 whitespace-nowrap text-muted">
          {controllerText}
        </span>
      ),
    });
  }
  if (sessionLauncher) {
    statusParts.push({
      key: "session",
      node: (
        // The last part of the meta row, so the one that gives way at 390:
        // it shrinks and ends in an ellipsis instead of being cut mid-word by
        // the row's overflow-hidden (screenshot review, 2026-12-09).
        <span data-testid="agent-session" className="min-w-0 truncate whitespace-nowrap text-muted">
          agent: {sessionLauncher}
        </span>
      ),
    });
  }

  const menuItems: MenuEntry[] = [
    {
      id: "details",
      label: "Details",
      testId: "chat-menu-details",
      onSelect: () => {
        setMenuOpen(false);
        onOpenDetails();
      },
    },
    {
      id: "artifacts",
      label: "Artifacts",
      testId: "chat-menu-artifacts",
      onSelect: () => {
        setMenuOpen(false);
        onOpenArtifacts();
      },
    },
  ];

  // ADR-0097 § 4: what an agent drew in this chat is a second kind of agent
  // output beside its artifacts, so it rides the same menu, beside the same row.
  if (onOpenShows) {
    menuItems.push({
      id: "shows",
      label: "Shows",
      testId: "chat-menu-shows",
      onSelect: () => {
        setMenuOpen(false);
        onOpenShows();
      },
    });
  }

  if (control) {
    menuItems.push({ separator: true });
    if (isController) {
      menuItems.push({
        id: "return-control",
        label: returnControl.isPending ? "Returning control…" : "Return control",
        testId: "return-control",
        disabled: returnControl.isPending || control.kind !== "human",
        onSelect: () => {
          setMenuOpen(false);
          returnControl.mutate({ version: control.version });
        },
      });
    } else {
      menuItems.push({
        id: "take-control",
        label: takeControl.isPending ? "Taking control…" : "Take control",
        testId: "take-control",
        disabled: takeControl.isPending || !roleKnown || !canRequestControl,
        title: !canRequestControl
          ? "Viewers cannot take control of a chat."
          : "Take control to send prompts",
        onSelect: () => {
          setMenuOpen(false);
          takeControl.mutate({ version: control.version });
        },
      });
    }
  }

  return (
    <>
      <header
        data-testid="chat-header"
        className="flex min-h-[54px] shrink-0 flex-wrap items-center gap-x-[10px] gap-y-[2px] border-b border-line-soft bg-surface px-[20px] max-md:py-[6px] md:h-[54px] md:flex-nowrap"
      >
        {showBack ? (
          <Link
            to={routes.chats(scope)}
            data-testid="chat-back"
            aria-label="Back to chats"
            className="inline-flex shrink-0 items-center justify-center rounded-[8px] p-[6px] text-ink-2 hover:bg-rail focus-visible:outline-2 focus-visible:outline-accent max-md:order-1 max-md:min-h-[44px] max-md:min-w-[44px]"
          >
            <IconArrowLeft size={18} stroke={1.5} aria-hidden="true" />
          </Link>
        ) : null}

        <h1
          data-testid="chat-title"
          className="min-w-0 truncate text-[15px] font-bold text-ink max-md:order-2 max-md:flex-1"
        >
          {data.title}
        </h1>

        {repositoryName || wholeProject || statusParts.length > 0 ? (
          /* Phone: the chip and the status line drop to their own second row
           * so the title gets the full width of row 1. Desktop: `contents`
           * dissolves the wrapper and both stay header flex items in the one
           * 54px row. */
          <div className="md:contents max-md:order-4 max-md:flex max-md:w-full max-md:min-w-0 max-md:items-center max-md:gap-[6px]">
            {repositoryName ? (
              <Link
                to={routes.repository(projectId, repositoryName)}
                data-testid="chat-repo-chip"
                className="shrink-0 rounded-[6px] border border-line px-[7px] py-[2px] font-mono text-[11.5px] text-ink-2 hover:border-line-strong hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
              >
                {repositoryName}
              </Link>
            ) : wholeProject ? (
              <span
                data-testid="chat-repo-chip"
                className="shrink-0 rounded-[6px] border border-line px-[7px] py-[2px] font-mono text-[11.5px] text-muted"
              >
                Whole project
              </span>
            ) : null}

            {statusParts.length > 0 ? (
              <div
                data-testid="chat-header-status"
                className="flex min-w-0 items-center gap-[6px] overflow-hidden font-mono text-[12px] text-muted max-md:h-[24px] max-md:flex-1 md:shrink-0 md:overflow-visible"
              >
                {statusParts.map((part, index) => (
                  <Fragment key={part.key}>
                    {index > 0 ? (
                      <span aria-hidden="true" className="shrink-0 text-faint">
                        ·
                      </span>
                    ) : null}
                    {part.node}
                  </Fragment>
                ))}
              </div>
            ) : null}
          </div>
        ) : null}

        <div className="hidden min-w-0 flex-1 md:block" />

        {status === "live" ? (
          <span data-testid="stream-status" role="status" className="sr-only">
            live
          </span>
        ) : (
          <span
            data-testid="stream-status"
            role="status"
            className="shrink-0 font-mono text-[11px] text-st-retrying-tag-fg max-md:order-5"
          >
            ↻ {status}
          </span>
        )}

        <span
          data-testid="chat-people"
          className="hidden min-w-0 max-w-[220px] shrink-0 truncate text-[12.5px] text-muted lg:inline"
        >
          {peopleLabel}
        </span>

        <span className="relative inline-flex shrink-0 max-md:order-3">
          <button
            ref={menuTriggerRef}
            type="button"
            data-testid="chat-menu"
            aria-label="Chat actions"
            aria-haspopup="menu"
            aria-expanded={menuOpen}
            onClick={() => setMenuOpen((open) => !open)}
            className="inline-flex h-[30px] w-[30px] items-center justify-center rounded-[8px] border border-transparent text-ink-2 hover:border-line hover:bg-rail focus-visible:outline-2 focus-visible:outline-accent max-md:min-h-[44px] max-md:min-w-[44px]"
          >
            <IconDots size={16} stroke={1.5} aria-hidden="true" />
          </button>
          <Menu
            open={menuOpen}
            onClose={() => setMenuOpen(false)}
            triggerRef={menuTriggerRef}
            side="bottom"
            align="end"
            width={190}
            ariaLabel="Chat actions"
            data-testid="chat-menu-popover"
            items={menuItems}
          />
        </span>
      </header>
      {controlError ? (
        <div className="border-b border-line-soft bg-surface px-[20px] py-[6px]">
          <FormError error={controlError} testid="chat-control-error" />
        </div>
      ) : null}
    </>
  );
}
