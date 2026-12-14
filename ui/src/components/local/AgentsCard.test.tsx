/**
 * AgentsCard (ADR-0096 L-D5): the local first-run rows. What is tested is the
 * honesty of the mapping — Ready only when the probe and the sign-in both said
 * yes, the hint only on a row that is not ready, the refresh bypass, and an
 * error that names the failed read instead of drawing empty rows.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { AgentsCard, agentRowStatus } from "./AgentsCard";
import { mockFetch, type FetchMock, type RouteStub } from "../../test/fakes";
import type { components } from "../../api/schema";

type LocalAgent = components["schemas"]["LocalAgent"];
type LocalAgentList = components["schemas"]["LocalAgentList"];

function agent(overrides: Partial<LocalAgent> & Pick<LocalAgent, "id">): LocalAgent {
  return {
    name: overrides.id,
    state: "acp_ok",
    version: "1.0.0",
    signed_in: true,
    harness_path: `/usr/local/bin/${overrides.id}`,
    adapter_path: `/usr/local/bin/${overrides.id}-acp`,
    hint: null,
    ...overrides,
  };
}

function list(...agents: LocalAgent[]): LocalAgentList {
  return { agents, checked_at: "2026-12-13T12:00:00Z" };
}

/** The catalog as a machine with one agent ready, one half-installed and one absent. */
const catalog = list(
  agent({ id: "claude", name: "Claude Code", version: "2.0.63" }),
  agent({
    id: "codex",
    name: "Codex",
    state: "found",
    version: "0.46.0",
    signed_in: false,
    adapter_path: null,
    hint: "npm i -g @agentclientprotocol/codex-acp",
  }),
  agent({
    id: "pi",
    name: "Pi",
    state: "not_installed",
    version: null,
    signed_in: null,
    harness_path: null,
    adapter_path: null,
    hint: "npm i -g pi-acp",
  }),
);

const localProviders: RouteStub = {
  path: "/auth/providers",
  body: { providers: [], local: true },
};

function agentsRoute(body: unknown): RouteStub {
  return { path: "/api/v1/local/agents", body };
}

/** Render the card over a query client and the fetch stub of the caller's routes. */
function renderCard(routes: RouteStub[]): { fetchMock: FetchMock } {
  const { fetchMock } = mockFetch(routes);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  render(<AgentsCard />, { wrapper });
  return { fetchMock };
}

/** Requests the fetch stub saw for one URL, query included. */
function calledUrls(fetchMock: FetchMock): string[] {
  return fetchMock.mock.calls.map((call) => String(call[0]));
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("agentRowStatus", () => {
  it("calls a probed, signed-in agent Ready and nothing else", () => {
    expect(agentRowStatus(agent({ id: "claude" }))).toEqual({
      state: "done",
      label: "Ready",
      ready: true,
      recheck: false,
    });
    // acp_ok with an unknown credential state is not Ready: nobody proved it.
    expect(agentRowStatus(agent({ id: "claude", signed_in: null })).label).toBe(
      "Installed, sign-in unknown",
    );
  });

  it("names a harness discovery found without its adapter as the gap it is", () => {
    // `found` is the one state whose meaning is "harness, no adapter", so the
    // null path is evidence here — and only here.
    expect(
      agentRowStatus(agent({ id: "codex", state: "found", adapter_path: null, signed_in: true })),
    ).toEqual({
      state: "waiting",
      label: "Installed, adapter missing",
      ready: false,
      recheck: false,
    });
  });

  it("says Not signed in only when the probe was conclusive", () => {
    expect(agentRowStatus(agent({ id: "codex", state: "acp_ok", signed_in: false })).label).toBe(
      "Not signed in",
    );
    expect(agentRowStatus(agent({ id: "pi", signed_in: null })).label).not.toBe("Not signed in");
  });

  it("reports a missing agent as Not installed", () => {
    expect(agentRowStatus(agent({ id: "pi", state: "not_installed" }))).toEqual({
      state: "queued",
      label: "Not installed",
      ready: false,
      recheck: false,
    });
  });

  it("never spells a probe that ran out of time as a failure — or as an install", () => {
    expect(agentRowStatus(agent({ id: "pi", state: "acp_unknown", signed_in: null }))).toEqual({
      state: "queued",
      label: "Couldn't check",
      ready: false,
      recheck: true,
    });
    // The row the endpoint's own timeout path produces (discovery.probe cancels
    // before resolving either path, so both are null): the absence of an adapter
    // was never observed, so the card may not claim one.
    expect(
      agentRowStatus(
        agent({
          id: "claude",
          state: "acp_unknown",
          version: null,
          signed_in: null,
          harness_path: null,
          adapter_path: null,
        }),
      ).label,
    ).toBe("Couldn't check");
  });

  it("spells a badly-answered handshake as the fault it is, with the hint left on screen", () => {
    // `acp_failed` means the adapter was spawned, so it is on disk: this is the
    // one row whose label says something broke.
    expect(
      agentRowStatus(
        agent({ id: "codex", state: "acp_failed", signed_in: false, hint: "codex login" }),
      ),
    ).toEqual({
      state: "failed",
      label: "Adapter failed to start",
      ready: false,
      recheck: false,
    });
  });

  it("reads a state/path disagreement as the weaker claim", () => {
    // `found` with an adapter path, and `acp_ok` without one: the two fields
    // contradict each other, and the card reports what nobody proved.
    expect(agentRowStatus(agent({ id: "pi", state: "found" })).label).toBe("Couldn't check");
    expect(
      agentRowStatus(agent({ id: "pi", state: "acp_ok", signed_in: true, adapter_path: null })),
    ).toEqual({ state: "done", label: "Ready", ready: true, recheck: false });
  });
});

describe("AgentsCard", () => {
  it("draws one row per agent with its tag, version and hint", async () => {
    renderCard([localProviders, agentsRoute(catalog)]);
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());

    expect(screen.getByTestId("local-agent-claude").textContent).toContain("Claude Code");
    expect(screen.getByTestId("local-agent-tag-claude").textContent).toBe("Ready");
    expect(screen.getByTestId("local-agent-version-claude").textContent).toBe("2.0.63");
    expect(screen.queryByTestId("local-agent-hint-claude")).toBeNull();

    expect(screen.getByTestId("local-agent-tag-codex").textContent).toBe(
      "Installed, adapter missing",
    );
    expect(screen.getByTestId("local-agent-hint-codex").textContent).toContain(
      "npm i -g @agentclientprotocol/codex-acp",
    );
    expect(screen.getByTestId("local-agent-tag-pi").textContent).toBe("Not installed");
    // No version is not a fact about the agent, it is the absence of one: the row
    // prints no version slot at all rather than the words "no version".
    expect(screen.queryByTestId("local-agent-version-pi")).toBeNull();
    // The command belongs INSIDE the row box it explains: the first live run drew
    // it under the border, where it read as a third line of a row that had already
    // ended.
    expect(
      screen.getByTestId("local-agent-row-pi").contains(screen.getByTestId("local-agent-hint-pi")),
    ).toBe(true);
    // Every hint command sits in a <code> the reader can select, with a copy
    // button beside it carrying the same text.
    expect(screen.getByTestId("local-agent-hint-pi").tagName).toBe("DIV");
    expect(screen.getByTestId("local-agent-hint-pi").querySelector("code")?.textContent).toBe(
      "npm i -g pi-acp",
    );
    expect(
      screen.getByTestId("local-agent-hint-copy-pi").getAttribute("data-clipboard-value"),
    ).toBe("npm i -g pi-acp");
  });

  it("tells the truth about the rows the timeout path produces", async () => {
    // Exactly what `TestLocalAgentsTimeoutAnswersUnknownNotFiveHundred` proves
    // the route returns when the probe is cancelled before it resolves: every
    // row acp_unknown, both paths null. Such a row has not shown an agent to be
    // installed, so the card may not say "adapter missing" about it — and may
    // not offer the install command either, since nobody saw what is absent.
    const unknowns = list(
      agent({
        id: "claude",
        name: "Claude Code",
        state: "acp_unknown",
        version: null,
        signed_in: null,
        harness_path: null,
        adapter_path: null,
        hint: "npm i -g @agentclientprotocol/claude-agent-acp",
      }),
    );
    const { fetchMock } = renderCard([localProviders, agentsRoute(unknowns)]);
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());

    expect(screen.getByTestId("local-agent-tag-claude").textContent).toBe("Couldn't check");
    expect(screen.getByTestId("local-agent-tag-claude").textContent).not.toContain(
      "Installed, adapter missing",
    );
    // The hint slot carries the only action the row supports: another look.
    expect(screen.getByTestId("local-agent-hint-claude").querySelector("code")).toBeNull();

    fireEvent.click(screen.getByTestId("local-agent-check-again-claude"));
    await waitFor(() =>
      expect(
        calledUrls(fetchMock).some((url) => url.includes("/api/v1/local/agents?refresh=1")),
      ).toBe(true),
    );
  });

  it("names every discovery state the way the doctor lane reports it", () => {
    // `communication doctor --agents` prints discovery's own state token per row
    // (`internal/agent/discovery`: not_installed | found | acp_ok | acp_failed |
    // acp_unknown, plus the orthogonal sign_in), and the live local run checked the
    // card against `02-doctor-agents.json` row by row: claude `not_installed`, codex
    // `found` with no adapter, pi `acp_ok` with `sign_in: unknown`. The card may put
    // those facts into a person's words, but it may not put them into a different
    // fact — so one expected label per state, from the same three rows.
    const rows: Array<[LocalAgent, string]> = [
      [
        agent({ id: "claude", state: "not_installed", version: null, signed_in: null }),
        "Not installed",
      ],
      [
        agent({
          id: "codex",
          state: "found",
          version: "0.172.0",
          signed_in: false,
          adapter_path: null,
        }),
        "Installed, adapter missing",
      ],
      [agent({ id: "pi", state: "acp_failed", signed_in: false }), "Adapter failed to start"],
      [agent({ id: "pi", state: "acp_unknown", signed_in: null }), "Couldn't check"],
      [agent({ id: "pi", state: "acp_ok", signed_in: true }), "Ready"],
      [agent({ id: "pi", state: "acp_ok", signed_in: false }), "Not signed in"],
      [agent({ id: "pi", state: "acp_ok", signed_in: null }), "Installed, sign-in unknown"],
    ];
    for (const [row, label] of rows) {
      expect(agentRowStatus(row).label, `${row.state} signed_in=${String(row.signed_in)}`).toBe(
        label,
      );
    }
  });

  it("gives the sign-in-unknown row a glyph, not a letter", () => {
    // `info`'s glyph is the letter "i", which the tag's own uppercase renders as a
    // bare "I" — the first live run showed "I INSTALLED, SIGN-IN UNKNOWN" and read
    // it as a truncated word. The state set has seven non-letter glyphs; this row
    // takes the one that says "not settled yet".
    expect(agentRowStatus(agent({ id: "pi", signed_in: null }))).toEqual({
      state: "queued",
      label: "Installed, sign-in unknown",
      ready: false,
      recheck: false,
    });
  });

  it("keeps one tag on the name line and the version at its right", async () => {
    // The bad wrap at 1280 put the tag on the name's line and the version under
    // the box. Every row is now: name + tag (+ version right) inside one flex line
    // that is allowed to wrap, inside a box that grows.
    renderCard([localProviders, agentsRoute(catalog)]);
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());
    const row = screen.getByTestId("local-agent-row-claude");
    const line = row.firstElementChild as HTMLElement;
    expect(line.textContent).toContain("Claude Code");
    expect(line.textContent).toContain("Ready");
    expect(line.textContent).toContain("2.0.63");
    expect(row.className).toContain("h-auto");
    expect(row.className).toContain("min-h-[34px]");
    expect(screen.queryByText("no version")).toBeNull();
  });

  it("shows the loading sentence before the rows arrive", () => {
    renderCard([localProviders, agentsRoute(catalog)]);
    expect(screen.getByTestId("local-agents-loading").textContent).toContain(
      "Checking this computer",
    );
    expect(screen.queryByTestId("local-agents-rows")).toBeNull();
  });

  it("shows the failure and retries through the same read", async () => {
    const { fetchMock } = renderCard([
      localProviders,
      {
        path: "/api/v1/local/agents",
        status: 503,
        body: {
          type: "https://communication.dev/errors/unavailable",
          title: "Service Unavailable",
          status: 503,
          detail: "the agent probe did not finish",
        },
      },
    ]);
    await waitFor(() => expect(screen.getByTestId("local-agents-error")).toBeTruthy());
    expect(screen.getByTestId("local-agents-error-alert").textContent).toContain(
      "the agent probe did not finish",
    );
    expect(screen.queryByTestId("local-agents-rows")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() =>
      expect(
        calledUrls(fetchMock).some((url) => url.includes("/api/v1/local/agents?refresh=1")),
      ).toBe(true),
    );
  });

  it("recovers: a failed first check leaves the card retrying, and the rows replace the alert", async () => {
    renderCard([
      localProviders,
      {
        path: "/api/v1/local/agents",
        flaky: { failures: 1, status: 503 },
        body: catalog,
      },
    ]);
    await waitFor(() => expect(screen.getByTestId("local-agents-error")).toBeTruthy());
    expect(screen.queryByTestId("local-agents-rows")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());
    expect(screen.queryByTestId("local-agents-error")).toBeNull();
    expect(screen.getByTestId("local-agent-tag-codex").textContent).toBe(
      "Installed, adapter missing",
    );
  });

  it("bypasses the server's cache when asked to check again", async () => {
    const { fetchMock } = renderCard([localProviders, agentsRoute(catalog)]);
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());

    fireEvent.click(screen.getByTestId("local-agents-refresh"));
    await waitFor(() =>
      expect(
        calledUrls(fetchMock).some((url) => url.includes("/api/v1/local/agents?refresh=1")),
      ).toBe(true),
    );
    // The label comes back when the probe does: it read "checking…" while it ran.
    await waitFor(() =>
      expect(screen.getByTestId("local-agents-refresh").textContent).toBe("Check again"),
    );
  });

  it("copies a hint command without leaving the page", async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
      writable: true,
    });
    renderCard([localProviders, agentsRoute(catalog)]);
    await waitFor(() => expect(screen.getByTestId("local-agents-rows")).toBeTruthy());

    fireEvent.click(screen.getByTestId("local-agent-hint-copy-pi"));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("npm i -g pi-acp"));
  });

  it("says when the rows were checked", async () => {
    renderCard([localProviders, agentsRoute(list(agent({ id: "claude" })))]);
    await waitFor(() => expect(screen.getByTestId("local-agents-checked")).toBeTruthy());
    expect(screen.getByTestId("local-agents-checked").textContent).toContain("checked");
  });
});
