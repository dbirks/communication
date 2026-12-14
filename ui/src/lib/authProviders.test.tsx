/**
 * The one `GET /auth/providers` definition (ADR-0083 + ADR-0096 L-D4). What
 * matters here is that the two screens which need the answer — the sign-in page
 * and Home's local first-run card — read it through this module and so share one
 * cached value: a duplicated query is where one screen's "local" silently stops
 * matching the other's.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { normalizeProviderList, providerListKey, useAuthProviders } from "./authProviders";
import { useIsLocalProfile } from "../components/local/AgentsCard";
import { mockFetch, type FetchMock, type RouteStub } from "../test/fakes";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("normalizeProviderList", () => {
  it("reads a bare array as team mode", () => {
    expect(normalizeProviderList([])).toEqual({ items: [], local: false });
    expect(normalizeProviderList([{ id: "tsidp", label: "Dev IdP" }]).local).toBe(false);
  });

  it("reads the local object as local mode", () => {
    expect(normalizeProviderList({ providers: [], local: true })).toEqual({
      items: [],
      local: true,
    });
  });

  it("degrades an unreadable body to team mode", () => {
    expect(normalizeProviderList(null).local).toBe(false);
    expect(normalizeProviderList("nonsense").local).toBe(false);
  });
});

describe("useAuthProviders", () => {
  function ProvidersProbe() {
    const providers = useAuthProviders();
    return (
      <p data-testid="probe">
        {`local=${String(providers.data?.local === true)} items=${String(
          providers.data?.items.length ?? -1,
        )}`}
      </p>
    );
  }

  function CardGateProbe() {
    return <p data-testid="card-gate">{String(useIsLocalProfile())}</p>;
  }

  function renderTwoReaders(routes: RouteStub[]): { fetchMock: FetchMock; cacheKeys: string[] } {
    const { fetchMock } = mockFetch(routes);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    // The sign-in page's hook and the card's gate, mounted together: the point of
    // this file is that these two are one read.
    render(
      <>
        <ProvidersProbe />
        <CardGateProbe />
      </>,
      { wrapper },
    );
    return {
      fetchMock,
      cacheKeys: queryClient
        .getQueryCache()
        .getAll()
        .map((q) => String(q.queryKey[0])),
    };
  }

  const urls = (fetchMock: FetchMock) => fetchMock.mock.calls.map((call) => String(call[0]));

  it("answers both readers from one request, under one key", async () => {
    const { fetchMock } = renderTwoReaders([
      { path: "/auth/providers", body: { providers: [], local: true } },
    ]);
    await waitFor(() => expect(screen.getByTestId("probe").textContent).toContain("local=true"));
    expect(screen.getByTestId("card-gate").textContent).toBe("true");

    const seen = urls(fetchMock).filter((url) => url.includes("/auth/providers"));
    expect(seen).toHaveLength(1);
  });

  it("never retries a failed read, and leaves both readers on team mode", async () => {
    const { fetchMock } = renderTwoReaders([
      { path: "/auth/providers", status: 500, body: { type: "about:blank", title: "Boom" } },
    ]);
    await waitFor(() => expect(urls(fetchMock).length).toBeGreaterThan(0));
    await waitFor(() => expect(screen.getByTestId("card-gate").textContent).toBe("false"));
    expect(screen.getByTestId("probe").textContent).toContain("local=false");
    // `retry: false` is the sign-in page's rule and now the card's too: buttons
    // must not change under a person's cursor, and the card stays off Home.
    expect(urls(fetchMock).filter((url) => url.includes("/auth/providers"))).toHaveLength(1);
  });

  it("caches under the one key both screens use", async () => {
    const { cacheKeys } = renderTwoReaders([
      { path: "/auth/providers", body: [{ id: "default", label: "OIDC" }] },
    ]);
    await waitFor(() => expect(screen.getByTestId("probe").textContent).toContain("items=1"));
    expect(cacheKeys).toContain(providerListKey[0]);
  });
});
