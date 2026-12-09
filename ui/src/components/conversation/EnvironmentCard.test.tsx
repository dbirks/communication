/**
 * The environment card and prepared line (ADR-0093 point 6): the preparing
 * card says what is being installed and that the first run takes minutes;
 * the prepared state is ONE muted line with the versions and the worker's
 * own timing; the failed card carries the error, a closed `Log` disclosure
 * and the sentence that says the agent ran anyway.
 */
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import {
  EnvironmentCard,
  envKindLabel,
  environmentDurationText,
  environmentVersionsText,
  refusedHosts,
  versionPairs,
} from "./EnvironmentCard";
import type { TranscriptItem } from "../../api/transcript";

type EnvironmentItem = Extract<TranscriptItem, { kind: "environment" }>;

afterEach(cleanup);

function envItem(overrides: Partial<EnvironmentItem> = {}): EnvironmentItem {
  return {
    kind: "environment",
    id: "env-item-1",
    turnId: "turn-1",
    at: "2026-11-20T10:00:00Z",
    state: "prepared",
    envKind: "flake",
    file: "flake.nix",
    versions: {},
    cached: false,
    durationMs: null,
    logTail: [],
    error: null,
    ...overrides,
  };
}

describe("envKindLabel", () => {
  it("maps the wire vocabulary and keeps an unknown kind's own word", () => {
    expect(envKindLabel("mise")).toBe("mise");
    expect(envKindLabel("tool-versions")).toBe("mise (.tool-versions)");
    expect(envKindLabel("devbox")).toBe("devbox");
    expect(envKindLabel("devenv")).toBe("devenv");
    expect(envKindLabel("flake")).toBe("Nix flake");
    expect(envKindLabel("future-env")).toBe("future-env");
  });
});

describe("EnvironmentCard: prepared", () => {
  it("renders the versions line exactly, with the ready time", () => {
    render(
      <EnvironmentCard
        item={envItem({
          versions: { go: "1.27.4", node: "24.22.3", pnpm: "12.9.0" },
          durationMs: 31000,
        })}
      />,
    );
    const line = screen.getByTestId("environment-line");
    expect(line.textContent).toBe(
      "Environment: Nix flake (flake.nix) · go 1.27.4 · node 24.22.3 · pnpm 12.9.0 · ready in 31 s",
    );
    // The tooltip carries the full version list, sorted by tool name.
    expect(line.getAttribute("title")).toBe("go 1.27.4 · node 24.22.3 · pnpm 12.9.0");
    expect(screen.queryByTestId("environment-card")).toBeNull();
  });

  it("ends a cached line ' · cached'", () => {
    render(
      <EnvironmentCard
        item={envItem({
          envKind: "mise",
          file: "mise.toml",
          versions: { go: "1.27.4" },
          cached: true,
          durationMs: 120,
        })}
      />,
    );
    expect(screen.getByTestId("environment-line").textContent).toBe(
      "Environment: mise (mise.toml) · go 1.27.4 · cached",
    );
  });

  it("shows at most 6 tools then +N more", () => {
    render(
      <EnvironmentCard
        item={envItem({
          versions: {
            go: "1",
            node: "2",
            pnpm: "3",
            ruby: "4",
            python: "5",
            rust: "6",
            java: "7",
          },
        })}
      />,
    );
    const line = screen.getByTestId("environment-line");
    expect(line.textContent).toContain(
      "go 1 · java 7 · node 2 · pnpm 3 · python 5 · ruby 4 · +1 more",
    );
    expect(line.getAttribute("title")).toContain("java 7");
  });
});

describe("EnvironmentCard: preparing", () => {
  it("says what is being installed and that the first run takes minutes", () => {
    render(<EnvironmentCard item={envItem({ state: "preparing" })} />);
    const card = screen.getByTestId("environment-card");
    expect(card.textContent).toContain("Preparing environment");
    expect(card.textContent).toContain("Nix flake · flake.nix");
    expect(card.textContent).toContain(
      "First run for this file — installing tools. This can take a few minutes.",
    );
    // The first preparing row carries no log: nothing to show yet.
    expect(card.querySelector("pre")).toBeNull();
  });

  it("shows the live log tail once the worker repeats the row with one", () => {
    render(
      <EnvironmentCard
        item={envItem({
          state: "preparing",
          logTail: [
            "copying path '/nix/store/abc-go-1.27.4'",
            "copying path '/nix/store/def-nodejs-24'",
          ],
        })}
      />,
    );
    const log = screen.getByTestId("environment-card-log");
    expect([...log.children].map((line) => line.textContent)).toEqual([
      "copying path '/nix/store/abc-go-1.27.4'",
      "copying path '/nix/store/def-nodejs-24'",
    ]);
    // Packed to the end, so overflow clips the oldest line, not the newest.
    expect(log.className).toContain("justify-end");
    expect(log.className).toContain("flex-col");
    expect(log.getAttribute("aria-live")).toBe("off");
    // Still the preparing card, not the line.
    expect(screen.queryByTestId("environment-line")).toBeNull();
  });
});

describe("EnvironmentCard: failed", () => {
  it("shows the error, a closed Log disclosure with the tail, and the base-image line", () => {
    render(
      <EnvironmentCard
        item={envItem({
          state: "failed",
          envKind: "devbox",
          file: "devbox.json",
          error: "devbox install exited 1",
          logTail: ["downloading packages", "error: package php@8.3 not found"],
        })}
      />,
    );
    const card = screen.getByTestId("environment-card-failed");
    expect(card.textContent).toContain("Environment could not be prepared");
    expect(card.textContent).toContain("devbox · devbox.json");
    expect(card.textContent).toContain("devbox install exited 1");
    expect(card.textContent).toContain(
      "The agent runs on the base image, without the tools devbox.json declares.",
    );

    const details = within(card).getByTestId("environment-card-failed-log");
    expect(details.tagName).toBe("DETAILS");
    expect((details as HTMLDetailsElement).open).toBe(false);
    expect(details.querySelector("summary")?.textContent).toBe("Log");
    const pre = details.querySelector("pre");
    expect(pre?.textContent).toBe("downloading packages\nerror: package php@8.3 not found");
  });
});

describe("environmentVersionsText: Nix shells", () => {
  it("reads the declared tools before the shell's standard tools", () => {
    // The production devenv JVM chat's versions (01a25700-a688), abridged.
    const versions = {
      bash: "5.3p20",
      "bash-interactive": "5.3p20",
      binutils: "2.46",
      bzip2: "1.0.8",
      cachix: "1.15.0",
      coreutils: "9.12",
      devenv: "2.4.0",
      gcc: "16.2.0",
      glibc: "2.44-57",
      gradle: "9.9.3",
      openjdk: "25.0.5.1+2",
      xz: "5.8.4",
    };
    expect(environmentVersionsText(versions)).toBe(
      "gradle 9.9.3 · openjdk 25.0.5.1+2 · cachix 1.15.0 · devenv 2.4.0 · bash 5.3p20 · bash-interactive 5.3p20 · +6 more",
    );
  });
});

describe("EnvironmentCard: prepared log", () => {
  it("puts a cold run's log tail under the line, collapsed", () => {
    render(
      <EnvironmentCard
        item={envItem({
          versions: { go: "1.27.4" },
          durationMs: 17000,
          cached: false,
          logTail: ["• Downloading go-1.27.4", "✓ Building shell"],
        })}
      />,
    );
    const log = screen.getByTestId("environment-line-log");
    expect(log.hasAttribute("open")).toBe(false);
    expect(within(log).getByText("Log")).toBeTruthy();
    expect(log.textContent).toContain("✓ Building shell");
  });

  it("keeps a cached hit to one line, with no log", () => {
    render(
      <EnvironmentCard
        item={envItem({ versions: { go: "1.27.4" }, cached: true, logTail: ["stale"] })}
      />,
    );
    expect(screen.getByTestId("environment-line")).toBeTruthy();
    expect(screen.queryByTestId("environment-line-log")).toBeNull();
  });
});

describe("versionPairs: devenv tooling", () => {
  it("reads the declared tools before devenv's own and the shell base", () => {
    expect(
      versionPairs({
        cachix: "1.9",
        devenv: "2.4.0",
        gradle: "9.9.3",
        nixd: "2.7",
        openjdk: "25",
        bash: "5.3",
      }),
    ).toEqual(["gradle 9.9.3", "openjdk 25", "cachix 1.9", "devenv 2.4.0", "nixd 2.7", "bash 5.3"]);
  });
});

describe("environmentDurationText", () => {
  it("says 'under 0.1 s' instead of '0.0 s'", () => {
    expect(environmentDurationText(40)).toBe("under 0.1 s");
    expect(environmentDurationText(5400)).toBe("5.4 s");
    expect(environmentDurationText(31000)).toBe("31 s");
  });
});

describe("EnvironmentCard: Log opens at its tail", () => {
  it("scrolls the failed card's log to the end when opened", () => {
    render(
      <EnvironmentCard
        item={envItem({
          state: "failed",
          error: "error: unable to download",
          logTail: ["unpacking", "copying", "error: unable to download"],
        })}
      />,
    );
    const details = screen.getByTestId("environment-card-failed-log") as HTMLDetailsElement;
    const pre = details.querySelector("pre") as HTMLPreElement;
    Object.defineProperty(pre, "scrollHeight", { configurable: true, value: 480 });
    details.open = true;
    fireEvent(details, new Event("toggle"));
    expect(pre.scrollTop).toBe(480);
  });
});

describe("EnvironmentCard: line breaks only between segments", () => {
  it("keeps each tool and its version in one unbreakable span", () => {
    render(
      <EnvironmentCard
        item={envItem({
          state: "prepared",
          versions: { bash: "5.3p20", go: "1.27.4" },
          durationMs: 9000,
        })}
      />,
    );
    const line = screen.getByTestId("environment-line");
    const spans = [...line.querySelectorAll("span.whitespace-nowrap")].map((s) => s.textContent);
    expect(spans).toContain("go 1.27.4");
    expect(spans).toContain("bash 5.3p20");
    expect(line.textContent).toContain("go 1.27.4 \u00b7 bash 5.3p20");
  });
});

describe("EnvironmentCard: hosts the egress allowlist refused", () => {
  const refused =
    "\u2716 error: unable to download 'https://devenv.cachix.org/nix-cache-info': Could not connect to server (7) CONNECT tunnel failed, response 403";

  it("names a refused host under the live log, and says the preparation carries on", () => {
    render(
      <EnvironmentCard
        item={envItem({ state: "preparing", logTail: [refused, "\u2022 Evaluating shell"] })}
      />,
    );
    expect(screen.getByTestId("environment-card-refused").textContent).toBe(
      "The egress allowlist refused devenv.cachix.org; the preparation carries on without it.",
    );
  });

  it("speaks in the past tense on the finished line", () => {
    render(
      <EnvironmentCard
        item={envItem({ state: "prepared", durationMs: 21000, logTail: [refused] })}
      />,
    );
    expect(screen.getByTestId("environment-line-refused").textContent).toBe(
      "The egress allowlist refused devenv.cachix.org; the preparation carried on without it.",
    );
  });

  it("says nothing when no line was refused", () => {
    render(
      <EnvironmentCard
        item={envItem({ state: "preparing", logTail: ["\u2022 Evaluating shell"] })}
      />,
    );
    expect(screen.queryByTestId("environment-card-refused")).toBeNull();
  });

  it("never says a failed preparation carries on", () => {
    render(
      <EnvironmentCard
        item={envItem({ state: "failed", error: "error: unable to download", logTail: [refused] })}
      />,
    );
    expect(screen.queryByTestId("environment-line-refused")).toBeNull();
    expect(screen.queryByTestId("environment-card-refused")).toBeNull();
    expect(document.body.textContent).not.toContain("carries on");
  });

  it("lists each refused host once, sorted", () => {
    expect(
      refusedHosts([
        refused,
        refused.replace("devenv.cachix.org", "b.example"),
        refused,
        "warning: unable to download 'https://example.com': timed out",
      ]),
    ).toEqual(["b.example", "devenv.cachix.org"]);
  });
});
