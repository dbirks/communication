/**
 * Every conversation event type the transcript fold handles must be one the
 * conversation stream subscribes to: the EventSource delivers only named
 * types, so a fold arm for an unsubscribed type is dead code in a browser.
 * That is how the environment card never rendered in production (chat
 * 01a25700-a688: the frames were on the wire, M2_EVENT_TYPES lacked them).
 */
import { describe, expect, it } from "vitest";
import transcriptSource from "./transcript.ts?raw";
import { M2_EVENT_TYPES } from "./events";

describe("conversation stream subscription", () => {
  it("subscribes to every type the transcript fold has a case for", () => {
    const handled = [
      ...transcriptSource.matchAll(/case "((?:conversation|agent)\.[a-z_.]+)"/g),
    ].map((m) => m[1]);
    expect(handled.length).toBeGreaterThan(10);
    const subscribed = new Set<string>(M2_EVENT_TYPES);
    expect(handled.filter((type) => !subscribed.has(type))).toEqual([]);
  });

  it("subscribes to the three environment phases", () => {
    for (const type of [
      "conversation.environment.preparing",
      "conversation.environment.prepared",
      "conversation.environment.failed",
    ]) {
      expect(M2_EVENT_TYPES as readonly string[]).toContain(type);
    }
  });
});
