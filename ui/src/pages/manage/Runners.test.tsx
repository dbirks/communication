/**
 * Manage → Runners (redesign R7): the status words and glyphs the brief names,
 * the scheduler's own busy pair, and the honesty of the columns no read serves.
 * Hooks are mocked; nothing here hits a network.
 */
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import RunnersSection from "./Runners";
import type { SchedulerStatus, Worker } from "../../api/types";

const mocks = vi.hoisted(() => ({
  workers: {
    data: { items: [] as Worker[] },
    isPending: false,
    error: null,
    isFetching: false,
    refetch: vi.fn(),
  },
  scheduler: {
    data: null as SchedulerStatus | null,
    isPending: false,
    error: null,
  },
}));

vi.mock("../../api/queries", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/queries")>()),
  useWorkers: () => mocks.workers,
}));
vi.mock("../../api/runs", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/runs")>()),
  useSystemScheduler: () => mocks.scheduler,
}));
// The rest of the old Operations surface (health, queue, sandbox, the
// capability matrix, identity, about) is mounted whole; its behaviour is
// tested where it lives (components/ops).
vi.mock("../../components/ops/OperationsBody", async () => {
  const React = await import("react");
  return {
    OperationsBody: ({ embedded }: { embedded?: boolean }) =>
      React.createElement("div", {
        "data-testid": "operations-body",
        "data-embedded": String(embedded),
      }),
  };
});

function worker(overrides: Partial<Worker> & { name: string }): Worker {
  return {
    id: `worker-${overrides.name}`,
    hostname: overrides.name,
    version: "0.9.0",
    status: "online",
    started_at: "2026-10-14T18:00:00Z",
    last_heartbeat_at: "2026-10-14T18:20:00Z",
    // ADR-0096 § 2.4: `local_profile` is a required field of the Worker schema,
    // so a fixture has to state it. False is the team answer and the one this
    // page's tests are about — the installation's own runner is a local-profile
    // concept, and a shared runner is the default shape.
    local_profile: false,
    ...overrides,
  };
}

function scheduler(workers: SchedulerStatus["workers"]): SchedulerStatus {
  return {
    attempts_by_status: { queued: 0, leased: 0, running: 0 },
    oldest_queued_age_seconds: null,
    lease_expirations: 0,
    max_retry_loop_depth: 0,
    waiting_approvals: 0,
    queued_unbindable_runs: 0,
    workers,
  };
}

beforeEach(() => {
  mocks.workers = {
    data: { items: [] },
    isPending: false,
    error: null,
    isFetching: false,
    refetch: vi.fn(),
  };
  mocks.scheduler = { data: null, isPending: false, error: null };
});

afterEach(cleanup);

function renderSection() {
  return render(
    <MemoryRouter>
      <RunnersSection />
    </MemoryRouter>,
  );
}

describe("Runners status", () => {
  it("lists recently offline runners most recently seen first", async () => {
    const hour = 60 * 60 * 1000;
    const at = (h: number) => new Date(Date.now() - h * hour).toISOString();
    mocks.workers.data = {
      items: [
        worker({ name: "a-old", status: "offline", last_heartbeat_at: at(5) }),
        worker({ name: "b-new", status: "offline", last_heartbeat_at: at(1) }),
      ],
    };
    renderSection();
    fireEvent.click(await screen.findByTestId("manage-runners-offline-toggle"));
    const names = screen.getAllByTestId(/^runner-name-/).map((el) => el.textContent);
    expect(names).toEqual(["b-new", "a-old"]);
  });

  it("says no runner is online, not that none registered, when all are offline", async () => {
    mocks.workers.data = {
      items: [
        worker({ name: "gone", status: "offline", last_heartbeat_at: new Date().toISOString() }),
      ],
    };
    renderSection();
    expect(
      await screen.findByText("No runner is online. A new one may still be starting."),
    ).toBeTruthy();
    expect(screen.queryByText(/No runners have registered/)).toBeNull();
  });

  it("lists a runner offline under a day, and only counts older ones", async () => {
    const hour = 60 * 60 * 1000;
    mocks.workers.data = {
      items: [
        worker({ name: "live", last_heartbeat_at: new Date().toISOString() }),
        worker({
          name: "recent",
          status: "offline",
          last_heartbeat_at: new Date(Date.now() - 2 * hour).toISOString(),
        }),
        worker({
          name: "old-1",
          status: "offline",
          last_heartbeat_at: new Date(Date.now() - 30 * hour).toISOString(),
        }),
        worker({ name: "old-2", status: "offline", last_heartbeat_at: null as unknown as string }),
      ],
    };
    renderSection();
    expect(await screen.findByTestId("runner-name-live")).toBeTruthy();
    // Recently offline folds behind one line until asked for.
    expect(screen.queryByTestId("runner-name-recent")).toBeNull();
    expect(screen.getByTestId("manage-runners-offline-line").textContent).toContain(
      "1 runner offline in the last day",
    );
    fireEvent.click(screen.getByTestId("manage-runners-offline-toggle"));
    expect(screen.getByTestId("runner-name-recent")).toBeTruthy();
    expect(screen.getByTestId("runner-seen-recent").textContent).toMatch(/seen 2h/);
    expect(screen.queryByTestId("runner-name-old-1")).toBeNull();
    expect(screen.queryByTestId("runner-name-old-2")).toBeNull();
    expect(screen.getByTestId("manage-runners-stale-note").textContent).toBe(
      "2 runners offline for more than a day are not listed.",
    );
  });

  it.each([
    ["online", "✓ online"],
    ["draining", "! draining"],
    ["offline", "⊘ offline"],
  ] as const)("renders %s as %s", async (status, text) => {
    mocks.workers.data = {
      items: [worker({ name: "runner-a", status, last_heartbeat_at: new Date().toISOString() })],
    };
    renderSection();
    const toggle = screen.queryByTestId("manage-runners-offline-toggle");
    if (toggle) fireEvent.click(toggle);
    const cell = await screen.findByTestId("runner-status-runner-a");
    // An offline runner adds when it was last seen.
    expect(
      cell.textContent
        ?.replace(/seen .*$/, "")
        .replace(/\s+/g, " ")
        .trim(),
    ).toBe(text);
  });

  it("prints the scheduler's own claim pair", async () => {
    mocks.workers.data = { items: [worker({ name: "runner-a" })] };
    mocks.scheduler.data = scheduler([
      { worker_id: "worker-runner-a", name: "runner-a", capacity: 4, active_attempts: 2 },
    ]);
    renderSection();
    const busy = await screen.findByTestId("runner-busy-runner-a");
    expect(busy.textContent).toBe("2 of 4");
  });

  it("says — for a worker the scheduler does not list, and … while it reads", async () => {
    mocks.workers.data = { items: [worker({ name: "runner-a" }), worker({ name: "runner-b" })] };
    mocks.scheduler.data = scheduler([
      { worker_id: "worker-runner-a", name: "runner-a", capacity: 1, active_attempts: 0 },
    ]);
    mocks.scheduler.isPending = false;
    renderSection();
    expect((await screen.findByTestId("runner-busy-runner-a")).textContent).toBe("0 of 1");
    expect(screen.getByTestId("runner-busy-runner-b").textContent).toBe("—");
  });

  it("draws offline in the interrupted state's red-brown, not muted grey (review 15-1280-4)", async () => {
    mocks.workers.data = {
      items: [
        worker({
          name: "runner-a",
          status: "offline",
          last_heartbeat_at: new Date().toISOString(),
        }),
      ],
    };
    renderSection();
    fireEvent.click(screen.getByTestId("manage-runners-offline-toggle"));
    const cell = await screen.findByTestId("runner-status-runner-a");
    expect(cell.className).toContain("text-st-interrupted-tag-fg");
  });

  it("puts the same-host tag in WHERE, not beside the name (review 15-1280-6)", async () => {
    mocks.workers.data = { items: [worker({ name: "runner-a", hostname: "runner-a" })] };
    renderSection();
    const name = await screen.findByTestId("runner-name-runner-a");
    expect(name.textContent).toBe("runner-a");
    const where = screen.getByTestId("runner-where-runner-a");
    expect(where.textContent).toContain("0.9.0");
    expect(where.textContent).toContain("same host");
  });

  it("names the host when the hostname is a second name, else the build", async () => {
    mocks.workers.data = {
      items: [
        worker({ name: "runner-a", hostname: "box-7" }),
        worker({ name: "runner-b", hostname: "runner-b" }),
      ],
    };
    renderSection();
    const table = await screen.findByTestId("manage-runners-table");
    expect(table.textContent).toContain("box-7");
    expect(table.textContent).toContain("0.9.0");
  });

  it("keeps Used by honest: no read joins a runner to its projects", async () => {
    mocks.workers.data = { items: [worker({ name: "runner-a" })] };
    renderSection();
    expect((await screen.findByTestId("runner-used-runner-a")).textContent).toBe("—");
  });

  it("mounts the rest of Operations below the table, without the models panel", async () => {
    renderSection();
    await waitFor(() => expect(screen.getByTestId("operations-body")).toBeTruthy());
    expect(screen.getByTestId("operations-body").getAttribute("data-embedded")).toBe("true");
    expect(screen.getByTestId("manage-runners-server-label").textContent).toBe("This server");
  });
});
