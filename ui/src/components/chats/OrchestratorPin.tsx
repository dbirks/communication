/**
 * OrchestratorPin — the project orchestrator (ADR-0095) pinned at the top of a
 * project's chats inside ChatList.
 *
 * Shown only when ChatList is scoped to ONE project that carries an
 * `orchestrator_profile_id`. When the caller's orchestrator conversation is in
 * the list (`kind: orchestrator`), the pin is a link to that conversation like
 * any chat row — status badge included, computed by the caller from
 * ChatList's `chatRowStatus`. When none exists yet, the pin is the button that
 * opens it (`POST /api/v1/projects/{projectId}/orchestrator`) and navigates to
 * the returned conversation; a `409 orchestrator_off` says the project simply
 * has none.
 */
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { IconRobot } from "@tabler/icons-react";
import { Link, useNavigate } from "react-router";
import { ApiError, apiFetch, problemCauseOf } from "../../api/client";
import { prefetchConversation } from "../../api/queries";
import type { Conversation, ConversationSummary, Project } from "../../api/types";
import { routes } from "../../lib/routes";

/** The status badge shape ChatList's `chatRowStatus` returns. */
export interface PinRowStatus {
  text: string;
  className: string;
}

export interface OrchestratorPinProps {
  /** The project the list is scoped to; must carry an orchestrator profile. */
  project: Project;
  /** The project scope id, threaded into chat routes like ChatList's rows. */
  scope: string;
  selectedId?: string;
  /** The caller's orchestrator conversation in the list, when one exists. */
  orchestrator: ConversationSummary | null;
  /** The running / pending-prompt badge for `orchestrator`, or null. */
  status: PinRowStatus | null;
}

export function OrchestratorPin({
  project,
  scope,
  selectedId = "",
  orchestrator,
  status,
}: OrchestratorPinProps) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();

  const open = useMutation({
    mutationFn: () =>
      apiFetch<Conversation>(`/api/v1/projects/${encodeURIComponent(project.id)}/orchestrator`, {
        method: "POST",
      }),
    onSuccess: (conversation) => {
      // ChatList reads the project's conversations under this key family
      // (`["project", id, "conversations", …]`); refetch it so the pin turns
      // into a link to the conversation the server just answered with.
      void queryClient.invalidateQueries({ queryKey: ["project", project.id, "conversations"] });
      navigate(routes.chat(conversation.id, scope));
    },
  });

  const cause = problemCauseOf(open.error);
  const errorMessage =
    cause === "orchestrator_off"
      ? "This project has no orchestrator."
      : open.error instanceof ApiError && open.error.detail
        ? open.error.detail
        : "The orchestrator could not be opened.";

  const subtitle = project.orchestrator_profile_name
    ? `${project.orchestrator_profile_name} · talks to this project's chats`
    : "talks to this project's chats";

  if (orchestrator) {
    const selected = orchestrator.id === selectedId;
    return (
      <div
        data-testid="orchestrator-pin"
        className="mb-[10px] border-b border-line-soft px-[8px] pb-[10px]"
      >
        <Link
          to={routes.chat(orchestrator.id, scope)}
          onPointerEnter={() => prefetchConversation(queryClient, orchestrator.id)}
          data-testid="orchestrator-pin-link"
          aria-current={selected ? "page" : undefined}
          className={`flex flex-col justify-center gap-[2px] rounded-[8px] px-[8px] py-[7px] focus-visible:outline-2 focus-visible:outline-accent max-md:min-h-[44px] ${
            selected ? "bg-accent-wash" : "bg-transparent hover:bg-rail"
          }`}
        >
          <span className="flex items-center gap-[8px]">
            <IconRobot
              size={14}
              stroke={1.5}
              aria-hidden="true"
              className="shrink-0 text-accent-text"
            />
            <span className="min-w-0 flex-1 truncate text-[13.5px] font-semibold text-ink">
              Project orchestrator
            </span>
            {status ? (
              <span
                data-testid="orchestrator-pin-status"
                className={`shrink-0 font-mono text-[11.5px] font-semibold ${status.className}`}
              >
                {status.text}
              </span>
            ) : null}
          </span>
          <span className="block truncate pl-[22px] text-[12px] text-muted">{subtitle}</span>
        </Link>
      </div>
    );
  }

  return (
    <div
      data-testid="orchestrator-pin"
      className="mb-[10px] border-b border-line-soft px-[8px] pb-[10px]"
    >
      <button
        type="button"
        data-testid="orchestrator-pin-open"
        onClick={() => open.mutate()}
        disabled={open.isPending}
        className="flex w-full flex-col justify-center gap-[2px] rounded-[8px] px-[8px] py-[7px] text-left hover:bg-rail focus-visible:outline-2 focus-visible:outline-accent disabled:cursor-default disabled:hover:bg-transparent max-md:min-h-[44px]"
      >
        <span className="flex items-center gap-[8px]">
          <IconRobot
            size={14}
            stroke={1.5}
            aria-hidden="true"
            className="shrink-0 text-accent-text"
          />
          <span className="min-w-0 flex-1 truncate text-[13.5px] font-semibold text-ink">
            Project orchestrator
          </span>
        </span>
        <span className="block truncate pl-[22px] text-[12px] text-muted">{subtitle}</span>
        <span
          data-testid="orchestrator-pin-action"
          className="block truncate pl-[22px] text-[12px] font-semibold text-accent-text"
        >
          {open.isPending ? "Opening…" : "Open the project orchestrator"}
        </span>
      </button>
      {open.error ? (
        <p
          data-testid="orchestrator-pin-error"
          role="alert"
          className="pl-[30px] pt-[2px] text-[12px] text-st-failed-tag-fg"
        >
          {errorMessage}
        </p>
      ) : null}
    </div>
  );
}
