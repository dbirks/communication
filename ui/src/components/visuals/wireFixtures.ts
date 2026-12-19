// wireFixtures.ts — the wire bodies behind the chat's SHOWS rail, shared by the UI vitest and e2e/emulator/visuals.spec.ts.
//
// Why the reads are served from here instead of by the lab: a visual document
// exists only because an agent drew it inside a live turn (ADR-0097 § 1's lease),
// and no journey can order a worker to draw a particular picture on demand. So the
// two cookie reads the rail makes (`GET /conversations/{id}/visuals`,
// `GET /visuals/{id}`) are fulfilled from this file, and everything above them —
// the real React tree, the real routes, the real CSS, both viewports — is the
// real application. Honesty rule: these are NOT screen-invented samples. Both
// bodies are the validator's own fixtures, `internal/visuals/testdata/graph-flow.json`
// and `internal/visuals/testdata/tree-added.json`, i.e. documents
// `internal/visuals.Parse` accepts, spelled the way the Go tests spell them; the
// copy comes from the repository, not from the design mock, which is why
// `node e2e/emulator/mockdata-scan.mjs` stays clean over this directory.
//
// The shapes are the schema's (`api/openapi.yaml`: the list carries closed
// summary rows and no body; the read carries the body, the whole `revisions[]`
// history and the advisory `stale` flag). Three facts the spec depends on are
// built in deliberately:
//
//   - the graph's head revision is 2 and its history holds a *stale* revision 1,
//     so the switcher has somewhere to go and the reader has a reason to know it;
//   - the proposed edge (`token → refresh`) is dashed, which is the one rendering
//     claim ADR-0097 § 4 makes about a graph that no jsdom test can check;
//   - the tree's entries carry `added` states and implied parent directories, the
//     other lens' one visual claim.

/** `internal/visuals/testdata/graph-flow.json`, as the read serves it. */
export const GRAPH_BODY = {
  schema: "visual-doc/v1",
  lens: "graph",
  title: "Checkout auth flow",
  summary:
    "How a checkout request reaches the token service.\nThe refresh step is proposed, not built.",
  graph: {
    kind: "auth",
    direction: "LR",
    groups: [
      { id: "edge-tier", label: "Edge" },
      { id: "api", label: "API" },
    ],
    nodes: [
      {
        id: "login",
        label: "Login form",
        group: "edge-tier",
        state: "existing",
        note: "Posts the credential exchange.\nSends no tokens itself.",
        refs: [{ path: "internal/api/auth.go", line: 42 }],
      },
      {
        id: "token",
        label: "Token service",
        group: "api",
        state: "existing",
        refs: [{ path: "internal/api/auth.go" }],
      },
      {
        id: "refresh",
        label: "Silent refresh",
        group: "api",
        state: "proposed",
        note: "Drawn dashed until the next revision says existing.",
      },
    ],
    edges: [
      { id: "login-token", from: "login", to: "token", label: "exchanges", state: "existing" },
      { id: "token-refresh", from: "token", to: "refresh", label: "would call", state: "proposed" },
    ],
  },
};

/**
 * Revision 1 of the same document: the proposal not yet drawn. The switcher's
 * whole point is that a reader can see what the agent thought before, so the two
 * revisions must genuinely differ — a graph missing the proposed node and edge.
 */
export const GRAPH_BODY_REVISION_1 = {
  ...GRAPH_BODY,
  summary: "How a checkout request reaches the token service.",
  graph: {
    ...GRAPH_BODY.graph,
    nodes: GRAPH_BODY.graph.nodes.filter((node) => node.id !== "refresh"),
    edges: GRAPH_BODY.graph.edges.filter((edge) => edge.id !== "token-refresh"),
  },
};

/** `internal/visuals/testdata/tree-added.json`, as the read serves it. */
export const TREE_BODY = {
  schema: "visual-doc/v1",
  lens: "tree",
  title: "Visuals package layout",
  summary: "What the first visuals commit adds. Parent folders are implied by their children.",
  tree: {
    root: "communication",
    entries: [
      {
        path: "internal/visuals",
        type: "dir",
        state: "added",
        note: "New package: typed documents plus the validator.",
      },
      { path: "internal/visuals/doc.go", type: "file", state: "added" },
      { path: "internal/visuals/validate.go", type: "file", state: "added" },
      { path: "internal/visuals/validate_test.go", type: "file", state: "added" },
      { path: "internal/visuals/testdata/graph-flow.json", type: "file", state: "added" },
      { path: "go.mod", type: "file", state: "existing" },
    ],
  },
};

/** Fixed dates: the rail prints ages, and a journey must not drift as it re-runs. */
const PUBLISHED = "2026-01-05T10:00:00Z";
const REVISED = "2026-01-05T11:00:00Z";

/** Ids the spec uses; they are opaque to the server because the reads are ours. */
export const GRAPH_ID = "01987a7a-1111-7000-8000-abcdef012345";
export const TREE_ID = "01987a7a-2222-7000-8000-abcdef012345";
export const TURN_ID = "01987a73-4444-7000-8000-abcdef012345";

/**
 * `GET /api/v1/conversations/{conversation_id}/visuals` — closed rows, no bodies.
 *
 * The body carries no conversation id, because the schema says it may not: both
 * `VisualList` and `VisualDocument` are `additionalProperties: false` (`api/openapi.yaml`
 * :18443 and :18464), the former's only member is `visuals`, the latter's are
 * `id, title, lens, head_revision, head_stale, updated_at`. The conversation the rows belong to
 * is the URL the reader asked. So the fixture is a function of nothing but its own
 * two documents — and `visuals.spec.ts` intercepts the read by the request's own
 * path rather than by an id it captured from the address bar.
 */
export function visualsList() {
  return {
    visuals: [
      {
        id: GRAPH_ID,
        title: GRAPH_BODY.title,
        lens: "graph",
        head_revision: 2,
        head_stale: false,
        updated_at: REVISED,
      },
      {
        id: TREE_ID,
        title: TREE_BODY.title,
        lens: "tree",
        head_revision: 1,
        head_stale: false,
        updated_at: PUBLISHED,
      },
    ],
  };
}

/**
 * `GET /api/v1/visuals/{visual_id}` — the body, the history, the flag. The query
 * string decides which revision comes back, which is what makes the switcher a
 * read rather than a re-filter: a rail that asked for `?revision=1` and were
 * served revision 2 would fail the spec's own assertion.
 */
export function visualRead(visualId: string, url: string) {
  const summary = (
    id: string,
    title: string,
    lens: string,
    headRevision: number,
    updatedAt: string,
  ) => ({
    id,
    title,
    lens,
    head_revision: headRevision,
    head_stale: false,
    updated_at: updatedAt,
  });
  if (visualId === TREE_ID) {
    return {
      document: summary(TREE_ID, TREE_BODY.title, "tree", 1, PUBLISHED),
      revision: {
        revision: 1,
        turn_id: TURN_ID,
        body: TREE_BODY,
        stale: false,
        created_at: PUBLISHED,
      },
      revisions: [{ revision: 1, stale: false, created_at: PUBLISHED }],
    };
  }
  const asked = new URL(url).searchParams.get("revision");
  const revision = asked === null ? 2 : Number(asked);
  return {
    document: summary(GRAPH_ID, GRAPH_BODY.title, "graph", 2, REVISED),
    revision: {
      revision,
      turn_id: TURN_ID,
      body: revision === 1 ? GRAPH_BODY_REVISION_1 : GRAPH_BODY,
      // § 4's flag: the files behind revision 1 moved; the head did not.
      stale: revision === 1,
      created_at: revision === 1 ? PUBLISHED : REVISED,
    },
    // `revisions[]` is the closed history row: `revision`, `created_at`, `stale`
    // and nothing else (`api/openapi.yaml:18580` — `additionalProperties: false`),
    // so the turn that wrote each revision rides `revision.turn_id` on the body
    // read alone.
    revisions: [
      { revision: 1, stale: true, created_at: PUBLISHED },
      { revision: 2, stale: false, created_at: REVISED },
    ],
  };
}
