/**
 * fixtures.ts — the two `internal/visuals/testdata` documents, verbatim, as
 * typed values for the visuals tests. These are the validator's own fixtures
 * (`internal/visuals/testdata/graph-flow.json` and
 * `internal/visuals/testdata/tree-added.json`): a real `visual-doc/v1` body a
 * real `visuals.Parse` accepts, not made-up screen data. `node
 * e2e/emulator/mockdata-scan.mjs` still scans this file — the strings below are
 * the Go fixtures', not a design mock's.
 */
import type { VisualDoc } from "./types";

/** `internal/visuals/testdata/graph-flow.json`. */
export const graphFlowDoc: VisualDoc = {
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

/** The same document with the `TB` layout hint, for the direction test. */
export const graphFlowDocTB: VisualDoc = {
  ...graphFlowDoc,
  graph: graphFlowDoc.graph ? { ...graphFlowDoc.graph, direction: "TB" } : undefined,
};

/** `internal/visuals/testdata/tree-added.json`. */
export const treeAddedDoc: VisualDoc = {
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
      { path: "internal/visuals/fuzz_test.go", type: "file", state: "added" },
      { path: "internal/visuals/testdata/graph-flow.json", type: "file", state: "added" },
      { path: "internal/visuals/testdata/tree-added.json", type: "file", state: "added" },
      {
        path: "internal/api/visuals.go",
        type: "file",
        state: "proposed",
        note: "Endpoint lands with the storage migration.",
      },
    ],
  },
};
