/**
 * The environment fold (ADR-0093 point 6): the worker's three
 * `conversation.environment.*` phases are ONE transcript item per turn that
 * changes state in place — a cold preparation opens it, `prepared`/`failed`
 * close it, and a cached hit (a `prepared` with no preparing row) creates it
 * already prepared.
 */
import { describe, expect, it } from "vitest";
import { projectTranscript } from "./transcript";
import { conversationEvent } from "../test/fakes";
import type { EventEnvelope } from "./types";

type EnvironmentItem = Extract<
  ReturnType<typeof projectTranscript>["items"][number],
  { kind: "environment" }
>;

const TURN_A = "01987a99-9999-7000-8000-aaaaaaaaaaa1";
const TURN_B = "01987a99-9999-7000-8000-aaaaaaaaaaa2";

function envFrame(
  phase: string,
  payload: Record<string, unknown>,
  seq: number,
  turnId: string = TURN_A,
): EventEnvelope {
  return conversationEvent(
    `conversation.environment.${phase}`,
    { turn_id: turnId, ...payload },
    {
      global_seq: seq,
    },
  );
}

describe("projectTranscript: conversation.environment.*", () => {
  it("folds preparing→prepared into ONE item in state prepared, with versions", () => {
    const transcript = projectTranscript([
      envFrame("preparing", { kind: "flake", file: "flake.nix" }, 1),
      envFrame(
        "prepared",
        {
          kind: "flake",
          file: "flake.nix",
          versions: { node: "24.22.3", go: "1.27.4", pnpm: "12.9.0" },
          cached: false,
          duration_ms: 31000,
          log_tail: ["installing go", "installing node"],
        },
        2,
      ),
    ]);

    const env = transcript.items.filter((item) => item.kind === "environment");
    expect(env).toHaveLength(1);
    const item = env[0] as EnvironmentItem;
    expect(item.state).toBe("prepared");
    expect(item.envKind).toBe("flake");
    expect(item.file).toBe("flake.nix");
    expect(item.versions).toEqual({ node: "24.22.3", go: "1.27.4", pnpm: "12.9.0" });
    expect(item.cached).toBe(false);
    expect(item.durationMs).toBe(31000);
    expect(item.logTail).toEqual(["installing go", "installing node"]);
    expect(item.error).toBeNull();
  });

  it("repeated preparing rows update the same item's live log tail", () => {
    const transcript = projectTranscript([
      envFrame("preparing", { kind: "flake", file: "flake.nix" }, 1),
      envFrame("preparing", { kind: "flake", file: "flake.nix", log_tail: ["copying go"] }, 2),
      envFrame(
        "preparing",
        { kind: "flake", file: "flake.nix", log_tail: ["copying go", "copying node"] },
        3,
      ),
    ]);
    const env = transcript.items.filter((item) => item.kind === "environment");
    expect(env).toHaveLength(1);
    const item = env[0] as EnvironmentItem;
    expect(item.state).toBe("preparing");
    expect(item.logTail).toEqual(["copying go", "copying node"]);
    expect(item.error).toBeNull();
  });

  it("creates a prepared item on its own for a cached hit (no preparing row)", () => {
    const transcript = projectTranscript([
      envFrame(
        "prepared",
        {
          kind: "mise",
          file: "mise.toml",
          versions: { go: "1.27.4" },
          cached: true,
          duration_ms: 120,
          log_tail: [],
        },
        1,
      ),
    ]);

    const env = transcript.items.filter((item) => item.kind === "environment");
    expect(env).toHaveLength(1);
    const item = env[0] as EnvironmentItem;
    expect(item.state).toBe("prepared");
    expect(item.cached).toBe(true);
    expect(item.envKind).toBe("mise");
    expect(item.versions).toEqual({ go: "1.27.4" });
  });

  it("folds preparing→failed into the failed state with the log tail", () => {
    const transcript = projectTranscript([
      envFrame("preparing", { kind: "devbox", file: "devbox.json" }, 1),
      envFrame(
        "failed",
        {
          kind: "devbox",
          file: "devbox.json",
          error: "devbox install exited 1",
          log_tail: ["downloading packages", "error: package php@8.3 not found"],
        },
        2,
      ),
    ]);

    const env = transcript.items.filter((item) => item.kind === "environment");
    expect(env).toHaveLength(1);
    const item = env[0] as EnvironmentItem;
    expect(item.state).toBe("failed");
    expect(item.error).toBe("devbox install exited 1");
    expect(item.logTail).toEqual(["downloading packages", "error: package php@8.3 not found"]);
  });

  it("keeps one environment item per turn — two turns give two items", () => {
    const transcript = projectTranscript([
      envFrame("preparing", { kind: "flake", file: "flake.nix" }, 1, TURN_A),
      envFrame(
        "prepared",
        { kind: "flake", file: "flake.nix", versions: { go: "1.27.4" } },
        2,
        TURN_A,
      ),
      envFrame("preparing", { kind: "tool-versions", file: ".tool-versions" }, 3, TURN_B),
    ]);

    const env = transcript.items.filter((item) => item.kind === "environment");
    expect(env).toHaveLength(2);
    expect((env[0] as EnvironmentItem).state).toBe("prepared");
    expect((env[1] as EnvironmentItem).state).toBe("preparing");
    expect((env[1] as EnvironmentItem).turnId).toBe(TURN_B);
  });

  it("does not fold the same frame twice (replay guard)", () => {
    const frame = envFrame("preparing", { kind: "flake", file: "flake.nix" }, 1);
    const transcript = projectTranscript([frame, frame]);
    expect(transcript.items.filter((item) => item.kind === "environment")).toHaveLength(1);
  });
});
