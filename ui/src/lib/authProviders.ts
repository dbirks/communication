/**
 * `GET /auth/providers` in one place: the key it is cached under, the rule that
 * reads its two body shapes, and the one hook that fetches it.
 *
 * The read answers a question two screens ask — the sign-in page (which button
 * to draw, ADR-0083) and Home's local first-run card (whether this replica is a
 * `communication local` server at all, ADR-0096 L-D4/L-D5). Two `useQuery`
 * definitions on one cache key drift apart by construction — one caller's
 * `staleTime` silently becomes the other's cache behaviour — so there is now one
 * definition, with the options the sign-in page has always needed: never retry
 * (the buttons a person is about to click must not change under them), and a
 * ten-minute freshness window (the list changes only when the deployment
 * restarts, so a refetch is a courtesy, not a requirement).
 */
import { useQuery } from "@tanstack/react-query";
import { apiFetch } from "../api/client";
import type { components } from "../api/schema";

type LoginProvider = components["schemas"]["LoginProvider"];

/**
 * What the read normalises to: the providers to draw, and whether this is a
 * local server with no identity provider and so no working sign-in link.
 */
export interface ProviderList {
  items: LoginProvider[];
  local: boolean;
}

/** The one key both the sign-in page and the local card read under. */
export const providerListKey = ["auth", "providers"] as const;

/**
 * The one rule the two shapes obey: a bare array is a team deployment's
 * provider list (ADR-0083), and the object carrying `local: true` is a local
 * server with no identity provider to list (ADR-0096 L-D4). A client that
 * cannot read the body reads team — the shape that asks nothing of it.
 */
export function normalizeProviderList(body: unknown): ProviderList {
  if (Array.isArray(body)) {
    return { items: body as LoginProvider[], local: false };
  }
  if (!body || typeof body !== "object") return { items: [], local: false };
  const record = body as { providers?: unknown; local?: unknown };
  const items = Array.isArray(record.providers) ? (record.providers as LoginProvider[]) : [];
  return { items, local: record.local === true };
}

/**
 * The providers this replica offers, read once and kept. Read-only shared state
 * like this has no second writer, so a failed read simply leaves every consumer
 * on its safe default: no buttons beyond the plain one, and no local card.
 */
export function useAuthProviders() {
  return useQuery<ProviderList>({
    queryKey: providerListKey,
    queryFn: async () => normalizeProviderList(await apiFetch<unknown>("/auth/providers")),
    retry: false,
    staleTime: 600_000,
  });
}
