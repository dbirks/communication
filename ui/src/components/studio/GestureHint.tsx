/**
 * GestureHint.tsx — one-line gesture hint on the canvas (editor interactions 1b).
 *
 * A small floating note in the top-left of the canvas listing the primary
 * gestures: drag empty space to select, space + drag to pan, drag a node port
 * to connect, or press N to drop a note (or the touch equivalents). It is
 * dismissible: closing it persists a flag in localStorage so the hint stays
 * gone across sessions.
 */

import { IconX } from "@tabler/icons-react";
import type { JSX } from "react";

export const GESTURE_HINT_KEY = "communication.editor.gestureHintDismissed";

/** True when the user has dismissed the hint (false on any storage error). */
export function gestureHintDismissed(): boolean {
  try {
    return window.localStorage.getItem(GESTURE_HINT_KEY) === "1";
  } catch {
    return false;
  }
}

/** Persist the dismissal; storage failures are ignored. */
export function dismissGestureHint(): void {
  try {
    window.localStorage.setItem(GESTURE_HINT_KEY, "1");
  } catch {
    /* storage unavailable — nothing to persist */
  }
}

interface GestureHintProps {
  touch?: boolean;
  onDismiss(): void;
}

/** A bold key/gesture followed by its action; separators are " · ". */
function Gesture({ keys, action }: { keys: string; action: string }) {
  return (
    <>
      <span className="font-semibold text-ink">{keys}</span> <span>{action}</span>
    </>
  );
}

export function GestureHint({ touch = false, onDismiss }: GestureHintProps): JSX.Element {
  return (
    <div
      data-testid="gesture-hint"
      role="note"
      // Board 1b: plain one-line text on the canvas, no box. It never takes a
      // pointer (a click on it is a click on the canvas) except its ×.
      // Desktop: the canvas's top-left. Touch: centred just above the add bar,
      // clear of the toolbar, whose height changes with the draft's state.
      className={`pointer-events-none absolute z-20 flex items-center gap-[8px] whitespace-nowrap font-mono text-[10.5px] text-muted ${
        touch ? "bottom-[78px] left-1/2 -translate-x-1/2" : "left-[16px] top-[16px]"
      }`}
    >
      {touch ? (
        <span className="flex items-center gap-[8px]">
          <Gesture keys="long-press" action="select" />
          <span aria-hidden>·</span>
          <Gesture keys="drag" action="move" />
          <span aria-hidden>·</span>
          <Gesture keys="tap a step" action="open" />
        </span>
      ) : (
        <span className="flex items-center gap-[8px]">
          <Gesture keys="drag empty space" action="select" />
          <span aria-hidden>·</span>
          <Gesture keys="space + drag" action="move" />
          <span aria-hidden>·</span>
          <Gesture keys="drag a dot" action="connect" />
          <span aria-hidden>·</span>
          <Gesture keys="N" action="note" />
        </span>
      )}
      <button
        type="button"
        aria-label="Dismiss hint"
        data-testid="gesture-hint-close"
        onClick={() => {
          dismissGestureHint();
          onDismiss();
        }}
        className="pointer-events-auto inline-flex items-center justify-center text-muted hover:text-ink focus-visible:outline-2 focus-visible:outline-accent max-md:min-h-[44px] max-md:min-w-[44px]"
      >
        <IconX size={12} aria-hidden />
      </button>
    </div>
  );
}
