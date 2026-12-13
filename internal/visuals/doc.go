// Package visuals defines visual-doc/v1: the typed JSON documents agents
// publish to show their work (V-D1, V-D3 in docs/goals/local-first-and-visuals.md).
//
// A document is either a graph lens (flow, architecture, domain, auth, rules
// or tests) or a tree lens (a folder view of added/changed/removed files). The
// app renders these documents with its own components and never renders
// agent-authored HTML, SVG or Mermaid, so the schema is the security boundary:
// Parse rejects unknown fields anywhere, rejects an object that repeats a key
// (the decoder would keep only the last value), and every string is checked for
// control characters and for U+FFFD before anything stores or draws it. A lone
// surrogate escape decodes to U+FFFD, so rejecting U+FFFD is what keeps the
// returned document byte-faithful to the input.
//
// Optional strings must be non-empty when present ("note":"" says nothing and
// disappears on the next marshal), and optional arrays are normalised: an empty
// "groups", "edges" or "refs" comes back as nil, the same value an absent field
// has, so an accepted document survives a marshal/re-parse round trip. The two
// required arrays, graph "nodes" and tree "entries", must be present but may be
// empty: an empty array is how a document says "there is nothing here", which
// is not the same as the field being missing.
//
// This package is pure Go and standard library only: it defines the wire
// shapes and a strict validator. Storage, API and events are a later package
// (work package V1).
package visuals

// SchemaV1 is the only schema value accepted by Parse.
const SchemaV1 = "visual-doc/v1"

// MaxBytes is the size limit for a whole document, checked before parsing.
const MaxBytes = 256 << 10

// Limits on the size of one document's parts.
const (
	MaxGroups      = 50
	MaxNodes       = 200
	MaxEdges       = 400
	MaxEntries     = 2000
	MaxRefsPerNode = 8
)

// Lens values.
const (
	LensGraph = "graph"
	LensTree  = "tree"
)

// Node, edge and entry states. "proposed" renders dashed; the rest describe
// what the agent believes already exists in the world.
const (
	StateExisting = "existing"
	StateAdded    = "added"
	StateChanged  = "changed"
	StateRemoved  = "removed"
	StateProposed = "proposed"
)

// Problem is one validation failure. Path is a RFC 6901 JSON pointer into the
// document ("" for a problem with the document as a whole), so a client can
// highlight the offending value.
//
// The API layer answers with RFC 9457 problem+json and carries a stable machine
// code with every diagnostic (internal/pipelines/diag, internal/api). Wiring
// these problems to the API in V1 needs a "code" member here, which is a wire
// change to this shape — raise it with the owner before the first API caller.
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Doc is a parsed visual document. Exactly one of Graph and Tree is set, the
// one matching Lens.
type Doc struct {
	Schema  string `json:"schema"`
	Lens    string `json:"lens"`
	Title   string `json:"title"`
	Summary string `json:"summary,omitempty"`

	Graph *Graph `json:"graph,omitempty"`
	Tree  *Tree  `json:"tree,omitempty"`
}

// Graph is the graph lens: labelled nodes in optional groups, joined by edges.
type Graph struct {
	// Kind selects the reading of the graph, not its shape.
	Kind string `json:"kind"`
	// Direction is the layout hint, LR or TB. Parse defaults it to LR.
	Direction string `json:"direction,omitempty"`
	// Groups may be absent or empty; Parse reports an empty array as nil.
	Groups []Group `json:"groups,omitempty"`
	// Nodes must be present and may be empty (an empty graph is a real answer).
	Nodes []Node `json:"nodes"`
	// Edges may be absent or empty; Parse reports an empty array as nil.
	Edges []Edge `json:"edges,omitempty"`
}

// Group is a titled box that nodes belong to (a subsystem, a boundary).
type Group struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Node is one box in the graph. IDs are stable across revisions so the UI can
// animate what moved rather than redraw everything.
type Node struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Group string `json:"group,omitempty"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
	// Refs may be absent or empty; Parse reports an empty array as nil.
	Refs []Ref `json:"refs,omitempty"`
}

// Ref points at the source that backs a node. Paths are repository-relative
// slash paths; the document carries no URLs and no absolute paths.
type Ref struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
}

// Edge joins two nodes. A Proposed edge is a claim about what the agent plans
// to build, drawn dashed.
type Edge struct {
	ID    string `json:"id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label,omitempty"`
	State string `json:"state"`
}

// Tree is the tree lens: a root label and a flat list of entries whose paths
// are relative to that root. A directory may be implied by its children; it
// does not need its own entry. Entries must be present and may be empty, which
// reads as "nothing here".
type Tree struct {
	Root    string  `json:"root"`
	Entries []Entry `json:"entries"`
}

// Entry is one file or directory in the tree.
type Entry struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
}

// Graph kinds.
const (
	KindFlow         = "flow"
	KindArchitecture = "architecture"
	KindDomain       = "domain"
	KindAuth         = "auth"
	KindRules        = "rules"
	KindTests        = "tests"
)

// Entry types.
const (
	EntryFile = "file"
	EntryDir  = "dir"
)
