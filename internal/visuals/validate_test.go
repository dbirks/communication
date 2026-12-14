package visuals

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	validGraphJSON = `{"schema":"visual-doc/v1","lens":"graph","title":"Checkout auth flow",` +
		`"graph":{"kind":"flow","direction":"LR",` +
		`"groups":[{"id":"api","label":"API"}],` +
		`"nodes":[{"id":"login","label":"Login","group":"api","state":"existing","note":"posts credentials",` +
		`"refs":[{"path":"internal/api/auth.go","line":42}]},` +
		`{"id":"token","label":"Token","state":"added"}],` +
		`"edges":[{"id":"e1","from":"login","to":"token","label":"issues","state":"proposed"}]}}`

	validTreeJSON = `{"schema":"visual-doc/v1","lens":"tree","title":"Visuals package layout",` +
		`"tree":{"root":"communication","entries":[` +
		`{"path":"internal/visuals/doc.go","type":"file","state":"added"},` +
		`{"path":"internal/visuals/validate.go","type":"file","state":"added","note":"validator"}]}}`
)

func readTestdata(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		tb.Fatalf("read testdata/%s: %v", name, err)
	}
	return b
}

func TestParseGraphTestdata(t *testing.T) {
	doc, problems := Parse(readTestdata(t, "graph-flow.json"))
	if len(problems) != 0 {
		t.Fatalf("problems = %+v, want none", problems)
	}
	if doc == nil {
		t.Fatal("doc = nil, want a parsed document")
	}
	if doc.Schema != SchemaV1 || doc.Lens != LensGraph || doc.Title != "Checkout auth flow" {
		t.Errorf("header = %q/%q/%q", doc.Schema, doc.Lens, doc.Title)
	}
	if doc.Graph == nil || doc.Tree != nil {
		t.Fatalf("graph = %v, tree = %v", doc.Graph, doc.Tree)
	}
	if doc.Graph.Direction != "LR" {
		t.Errorf("direction = %q, want LR", doc.Graph.Direction)
	}
	if len(doc.Graph.Groups) != 2 || len(doc.Graph.Nodes) != 3 || len(doc.Graph.Edges) != 2 {
		t.Fatalf("sizes = %d groups, %d nodes, %d edges",
			len(doc.Graph.Groups), len(doc.Graph.Nodes), len(doc.Graph.Edges))
	}
	if got := doc.Graph.Nodes[0].Refs[0]; got.Path != "internal/api/auth.go" || got.Line != 42 {
		t.Errorf("first ref = %+v", got)
	}
	if !strings.Contains(doc.Summary, "\n") {
		t.Error("summary lost its newline; free text may contain one")
	}
	if !strings.Contains(doc.Graph.Nodes[0].Note, "\n") {
		t.Error("note lost its newline; free text may contain one")
	}
	last := doc.Graph.Edges[len(doc.Graph.Edges)-1]
	if last.State != StateProposed {
		t.Errorf("dashed edge state = %q, want %q", last.State, StateProposed)
	}
}

func TestParseTreeTestdata(t *testing.T) {
	doc, problems := Parse(readTestdata(t, "tree-added.json"))
	if len(problems) != 0 {
		t.Fatalf("problems = %+v, want none", problems)
	}
	if doc.Tree == nil || doc.Graph != nil {
		t.Fatalf("tree = %v, graph = %v", doc.Tree, doc.Graph)
	}
	if doc.Tree.Root != "communication" || len(doc.Tree.Entries) != 8 {
		t.Fatalf("tree = %+v", doc.Tree)
	}
	added := 0
	for _, e := range doc.Tree.Entries {
		if e.State == StateAdded {
			added++
		}
	}
	if added != 7 {
		t.Errorf("added entries = %d, want 7", added)
	}
}

func TestParseDefaultsAndRoundTrip(t *testing.T) {
	doc, problems := Parse([]byte(strings.Replace(validGraphJSON, `"direction":"LR",`, ``, 1)))
	if len(problems) != 0 {
		t.Fatalf("problems = %+v, want none", problems)
	}
	if doc.Graph.Direction != "LR" {
		t.Errorf("direction = %q, want the LR default", doc.Graph.Direction)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	again, problems := Parse(out)
	if len(problems) != 0 {
		t.Fatalf("re-parse problems = %+v", problems)
	}
	if again.Graph.Direction != "LR" || again.Title != doc.Title {
		t.Errorf("round trip changed the document: %+v", again)
	}
}

// TestParseValidExtras covers valid shapes the fixtures do not use: a tree
// whose directories are only implied by children, a graph with no optional
// sections at all, and the empty arrays the schema allows.
func TestParseValidExtras(t *testing.T) {
	cases := map[string]string{
		"implied dirs": `{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[` +
			`{"path":"a/b/c.go","type":"file","state":"removed"}]}}`,
		"minimal graph": `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"tests","nodes":[` +
			`{"id":"a","label":"A","state":"existing"}]}}`,
		"every kind": `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"rules","direction":"TB","nodes":[` +
			`{"id":"a","label":"A","state":"changed"}]}}`,
		"empty nodes": `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[]}}`,
		"empty groups and edges": `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","groups":[],"nodes":[` +
			`{"id":"a","label":"A","state":"existing","refs":[]}],"edges":[]}}`,
		"empty entries": `{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[]}}`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, problems := Parse([]byte(src)); len(problems) != 0 {
				t.Fatalf("problems = %+v, want none", problems)
			}
		})
	}
}

// TestParseEmptyArraysAreNil is the normalisation half of the round-trip rule:
// an empty optional array and an absent one must give the same document, since
// omitempty drops the empty array on marshal. The fuzz property depends on it.
func TestParseEmptyArraysAreNil(t *testing.T) {
	src := `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow",` +
		`"groups":[],"nodes":[{"id":"a","label":"A","state":"existing","refs":[]}],"edges":[]}}`
	doc, problems := Parse([]byte(src))
	if len(problems) != 0 {
		t.Fatalf("problems = %+v, want none", problems)
	}
	if doc.Graph.Groups != nil {
		t.Errorf("groups = %#v, want nil for an empty array", doc.Graph.Groups)
	}
	if doc.Graph.Edges != nil {
		t.Errorf("edges = %#v, want nil for an empty array", doc.Graph.Edges)
	}
	if doc.Graph.Nodes[0].Refs != nil {
		t.Errorf("refs = %#v, want nil for an empty array", doc.Graph.Nodes[0].Refs)
	}
	if doc.Graph.Nodes[0].Label != "A" {
		t.Errorf("label = %q", doc.Graph.Nodes[0].Label)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	again, problems := Parse(out)
	if len(problems) != 0 {
		t.Fatalf("re-parse problems = %+v\n%s", problems, out)
	}
	if !reflect.DeepEqual(doc, again) {
		t.Fatalf("empty arrays broke the round trip:\n%#v\n%#v", doc, again)
	}
}

// TestParseEmptyRequiredArraysRoundTrip checks the arrays that must be present:
// an empty one is kept, not folded into nil, so it survives a round trip.
func TestParseEmptyRequiredArraysRoundTrip(t *testing.T) {
	for _, src := range []string{
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[]}}`,
		`{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[]}}`,
	} {
		doc, problems := Parse([]byte(src))
		if len(problems) != 0 {
			t.Fatalf("problems = %+v for %s", problems, src)
		}
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		again, problems := Parse(out)
		if len(problems) != 0 {
			t.Fatalf("re-parse problems = %+v\n%s", problems, out)
		}
		if !reflect.DeepEqual(doc, again) {
			t.Fatalf("round trip changed the document:\n%#v\n%#v", doc, again)
		}
	}
}

// TestParseRawBad feeds bytes the tamper helper cannot produce: a duplicate
// object key, a lone surrogate escape, a huge unknown field name and "."
// segments. Each must be reported, not silently normalised.
func TestParseRawBad(t *testing.T) {
	longName := strings.Repeat("k", 200)
	cases := []badCase{
		{
			name: "duplicate top-level key",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"A","title":"B","graph":{"kind":"flow","nodes":[]}}`,
			path: "/title", msg: "duplicate object key",
		},
		{
			name: "duplicate key in a node",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","id":"b","label":"A","state":"existing"}]}}`,
			path: "/graph/nodes/0/id", msg: "duplicate object key",
		},
		{
			name: "lone surrogate in title",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"a\ud800b","graph":{"kind":"flow","nodes":[]}}`,
			path: "/title", msg: "U+FFFD",
		},
		{
			name: "lone surrogate in a note",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing","note":"a\ud800b"}]}}`,
			path: "/graph/nodes/0/note", msg: "U+FFFD",
		},
		{
			name: "unknown field name is never echoed in the message",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","` + longName + `":1,"graph":{"kind":"flow","nodes":[]}}`,
			path: "/" + longName, msg: "unknown field",
		},
		{
			name: "ref path dot segment",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing","refs":[{"path":"./x"}]}]}}`,
			path: "/graph/nodes/0/refs/0/path", msg: `"."`,
		},
		{
			name: "ref path drive letter",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing","refs":[{"path":"C:/x"}]}]}}`,
			path: "/graph/nodes/0/refs/0/path", msg: "drive letter",
		},
		{
			name: "entry path dot segment",
			src:  `{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[{"path":"a/./b","type":"file","state":"added"}]}}`,
			path: "/tree/entries/0/path", msg: `"."`,
		},
		{
			name: "nodes null",
			src:  `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":null}}`,
			path: "/graph/nodes", msg: "must be a JSON array",
		},
		{
			name: "entries null",
			src:  `{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":null}}`,
			path: "/tree/entries", msg: "must be a JSON array",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, problems := Parse([]byte(tc.src))
			if doc != nil {
				t.Fatalf("doc = %+v, want nil", doc)
			}
			if len(problems) != 1 {
				t.Fatalf("problems = %+v, want 1", problems)
			}
			if problems[0].Path != tc.path {
				t.Fatalf("path = %q, want %q", problems[0].Path, tc.path)
			}
			if !strings.Contains(problems[0].Message, tc.msg) {
				t.Errorf("message = %q, want it to contain %q", problems[0].Message, tc.msg)
			}
			if tc.name == "unknown field name is never echoed in the message" {
				// The pointer carries the whole name (that is what locates the
				// member); the message carries none of it, so its length says so.
				if strings.Contains(problems[0].Message, longName) {
					t.Errorf("message echoes the %d-rune field name: %q", len(longName), problems[0].Message)
				}
				if n := utf8.RuneCountInString(problems[0].Message); n > 120 {
					t.Errorf("message is %d runes, want a rule short enough to log", n)
				}
			}
		})
	}
}

type badCase struct {
	name string
	src  string // base document; empty selects the valid graph
	mut  func(t *testing.T, doc map[string]any)
	path string // exact pointer of the expected problem
	msg  string // substring of its message
	// valid asserts the mutation stays acceptable: path and msg are unused.
	valid bool
	// wantN is how many problems the case reports, 1 unless set. A mutation
	// that breaks a reference (deleting a node an edge names) reports the
	// cause and its consequences; the case states the cause it set out to hit.
	wantN int
}

func TestParseBadDocuments(t *testing.T) {
	longLabel := `"` + strings.Repeat("é", 81) + `"`
	longTitle := `"` + strings.Repeat("ü", 121) + `"`
	longNote := `"` + strings.Repeat("n", 201) + `"`
	longPath := `"` + strings.Repeat("p", 513) + `"`

	cases := []badCase{
		{
			name: "schema missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(d, "schema") },
			path: "/schema", msg: "required",
		},
		{
			name: "schema value",
			mut:  func(_ *testing.T, d map[string]any) { d["schema"] = "visual-doc/v2" },
			path: "/schema", msg: `must be "visual-doc/v1"`,
		},
		{
			name: "lens missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(d, "lens") },
			path: "/lens", msg: "required",
		},
		{
			name: "lens value",
			mut:  func(_ *testing.T, d map[string]any) { d["lens"] = "map" },
			path: "/lens", msg: "must be one of",
		},
		{
			name: "title missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(d, "title") },
			path: "/title", msg: "required",
		},
		{
			name: "title empty",
			mut:  func(_ *testing.T, d map[string]any) { d["title"] = "" },
			path: "/title", msg: "must not be empty",
		},
		{
			name: "title too long",
			mut:  jsonMut(t, "title", longTitle),
			path: "/title", msg: "must be at most 120 characters",
		},
		{
			name: "title newline",
			mut:  jsonMut(t, "title", `"a\nb"`),
			path: "/title", msg: "control character",
		},
		{
			name: "unknown top-level field",
			mut:  func(_ *testing.T, d map[string]any) { d["colour"] = "red" },
			path: "/colour", msg: "unknown field",
		},
		{
			name: "summary empty",
			mut:  func(_ *testing.T, d map[string]any) { d["summary"] = "" },
			path: "/summary", msg: "must be non-empty when present",
		},
		{
			name: "summary too long",
			mut:  jsonMut(t, "summary", `"`+strings.Repeat("s", 501)+`"`),
			path: "/summary", msg: "must be at most 500 characters",
		},
		{
			name: "summary tab",
			mut:  jsonMut(t, "summary", `"a\tb"`),
			path: "/summary", msg: "control character",
		},
		{
			name: "graph missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(d, "graph") },
			path: "/graph", msg: `required when lens is "graph"`,
		},
		{
			name: "graph not an object",
			mut:  func(_ *testing.T, d map[string]any) { d["graph"] = "nope" },
			path: "/graph", msg: "must be a JSON object",
		},
		{
			name: "tree forbidden with graph lens",
			mut: func(_ *testing.T, d map[string]any) {
				d["tree"] = map[string]any{"root": "r", "entries": []any{}}
			},
			path: "/tree", msg: `must be absent when lens is "graph"`,
		},
		{
			name: "graph kind missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(graph(d), "kind") },
			path: "/graph/kind", msg: "required",
		},
		{
			name: "graph kind value",
			mut:  func(_ *testing.T, d map[string]any) { graph(d)["kind"] = "squiggle" },
			path: "/graph/kind", msg: "must be one of",
		},
		{
			name: "graph direction value",
			mut:  func(_ *testing.T, d map[string]any) { graph(d)["direction"] = "RL" },
			path: "/graph/direction", msg: "must be one of",
		},
		{
			name: "graph unknown field",
			mut:  func(_ *testing.T, d map[string]any) { graph(d)["layout"] = "dagre" },
			path: "/graph/layout", msg: "unknown field",
		},
		{
			name: "groups not an array",
			mut:  func(_ *testing.T, d map[string]any) { graph(d)["groups"] = "api" },
			path: "/graph/groups", msg: "must be a JSON array",
			wantN: 2,
		},
		{
			name: "group id bad",
			mut: func(_ *testing.T, d map[string]any) {
				groups(d)[0]["id"] = "API"
				delete(nodes(d)[0], "group")
			},
			path: "/graph/groups/0/id", msg: "must match",
		},
		{
			name: "group label too long",
			mut: func(_ *testing.T, d map[string]any) {
				groups(d)[0]["label"] = jsonVal(t, longLabel)
			},
			path: "/graph/groups/0/label", msg: "must be at most 80 characters",
		},
		{
			name: "duplicate group id",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["groups"] = append(groups(d), map[string]any{"id": "api", "label": "API again"})
			},
			path: "/graph/groups/1/id", msg: "duplicate group id",
		},
		{
			name: "too many groups",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["groups"] = groupsOf(51)
			},
			path: "/graph/groups", msg: "must have at most 50 groups",
		},
		{
			name: "group unknown field",
			mut:  func(_ *testing.T, d map[string]any) { groups(d)[0]["colour"] = "red" },
			path: "/graph/groups/0/colour", msg: "unknown field",
		},
		{
			name: "group label missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(groups(d)[0], "label") },
			path: "/graph/groups/0/label", msg: "required",
		},
		{
			name: "group label empty",
			mut:  func(_ *testing.T, d map[string]any) { groups(d)[0]["label"] = "" },
			path: "/graph/groups/0/label", msg: "must not be empty",
		},
		{
			name: "nodes missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(graph(d), "nodes") },
			path: "/graph/nodes", msg: "required",
			wantN: 3,
		},
		{
			name: "nodes empty is allowed",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["nodes"] = []any{}
				delete(graph(d), "edges")
			},
			path: "", msg: "",
			valid: true,
		},
		{
			name: "too many nodes",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["nodes"] = nodesOf(201)
			},
			path: "/graph/nodes", msg: "must have at most 200 nodes",
		},
		{
			name: "node unknown field",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["colour"] = "blue" },
			path: "/graph/nodes/0/colour", msg: "unknown field",
		},
		{
			name: "node id missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(nodes(d)[0], "id") },
			path: "/graph/nodes/0/id", msg: "required",
			wantN: 2,
		},
		{
			name: "node id bad start",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["id"] = "-login" },
			path: "/graph/nodes/0/id", msg: "must match",
			wantN: 2,
		},
		{
			name: "node id too long",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["id"] = "a" + strings.Repeat("b", 64) },
			path: "/graph/nodes/0/id", msg: "must match",
			wantN: 2,
		},
		{
			name: "duplicate node id",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[1]["id"] = "login" },
			path: "/graph/nodes/1/id", msg: "duplicate node id",
			wantN: 2,
		},
		{
			name: "node label missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(nodes(d)[0], "label") },
			path: "/graph/nodes/0/label", msg: "required",
		},
		{
			name: "node label empty",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["label"] = "" },
			path: "/graph/nodes/0/label", msg: "must not be empty",
		},
		{
			name: "node label too long",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["label"] = jsonVal(t, longLabel) },
			path: "/graph/nodes/0/label", msg: "must be at most 80 characters",
		},
		{
			name: "node label control char",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["label"] = jsonVal(t, `"a\tb"`) },
			path: "/graph/nodes/0/label", msg: "control character",
		},
		{
			name: "node state missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(nodes(d)[0], "state") },
			path: "/graph/nodes/0/state", msg: "required",
		},
		{
			name: "node state value",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["state"] = "maybe" },
			path: "/graph/nodes/0/state", msg: "must be one of",
		},
		{
			name: "node group unknown",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["group"] = "nostore" },
			path: "/graph/nodes/0/group", msg: "names a group that is not defined",
		},
		{
			name: "node group empty",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["group"] = "" },
			path: "/graph/nodes/0/group", msg: "must be non-empty when present",
		},
		{
			name: "node note empty",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["note"] = "" },
			path: "/graph/nodes/0/note", msg: "must be non-empty when present",
		},
		{
			name: "node note too long",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["note"] = jsonVal(t, longNote) },
			path: "/graph/nodes/0/note", msg: "must be at most 200 characters",
		},
		{
			name: "too many refs",
			mut:  func(_ *testing.T, d map[string]any) { nodes(d)[0]["refs"] = refsOf(9) },
			path: "/graph/nodes/0/refs", msg: "must have at most 8 refs",
		},
		{
			name: "ref unknown field",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["url"] = "https://x" },
			path: "/graph/nodes/0/refs/0/url", msg: "unknown field",
		},
		{
			name: "ref missing path",
			mut:  func(_ *testing.T, d map[string]any) { delete(refs(nodes(d)[0])[0], "path") },
			path: "/graph/nodes/0/refs/0/path", msg: "required",
		},
		{
			name: "ref path absolute",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["path"] = "/etc/passwd" },
			path: "/graph/nodes/0/refs/0/path", msg: `no leading "/"`,
		},
		{
			name: "ref path dotdot",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["path"] = "../secrets" },
			path: "/graph/nodes/0/refs/0/path", msg: `must not contain ".."`,
		},
		{
			name: "ref path backslash",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["path"] = `internal\api` },
			path: "/graph/nodes/0/refs/0/path", msg: "backslash",
		},
		{
			name: "ref path empty segment",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["path"] = "internal//api" },
			path: "/graph/nodes/0/refs/0/path", msg: "empty path segment",
		},
		{
			name: "ref path too long",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["path"] = jsonVal(t, longPath) },
			path: "/graph/nodes/0/refs/0/path", msg: "must be at most 512 bytes",
		},
		{
			name: "ref line zero",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["line"] = 0 },
			path: "/graph/nodes/0/refs/0/line", msg: "must be at least 1",
		},
		{
			name: "ref line not whole",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["line"] = jsonVal(t, "1.5") },
			path: "/graph/nodes/0/refs/0/line", msg: "must be a whole number",
		},
		{
			name: "ref line wrong type",
			mut:  func(_ *testing.T, d map[string]any) { refs(nodes(d)[0])[0]["line"] = "42" },
			path: "/graph/nodes/0/refs/0/line", msg: "must be a number",
		},
		{
			name: "edge unknown field",
			mut:  func(_ *testing.T, d map[string]any) { edges(d)[0]["dashed"] = true },
			path: "/graph/edges/0/dashed", msg: "unknown field",
		},
		{
			name: "edge id missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(edges(d)[0], "id") },
			path: "/graph/edges/0/id", msg: "required",
		},
		{
			name: "duplicate edge id",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["edges"] = append(edges(d), map[string]any{
					"id": "e1", "from": "token", "to": "login", "state": "existing",
				})
			},
			path: "/graph/edges/1/id", msg: "duplicate edge id",
		},
		{
			name: "edge from unknown",
			mut:  func(_ *testing.T, d map[string]any) { edges(d)[0]["from"] = "ghost" },
			path: "/graph/edges/0/from", msg: "names a node that is not defined",
		},
		{
			name: "edge to unknown",
			mut:  func(_ *testing.T, d map[string]any) { edges(d)[0]["to"] = "ghost" },
			path: "/graph/edges/0/to", msg: "names a node that is not defined",
		},
		{
			name: "edge state missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(edges(d)[0], "state") },
			path: "/graph/edges/0/state", msg: "required",
		},
		{
			name: "edge from missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(edges(d)[0], "from") },
			path: "/graph/edges/0/from", msg: "required",
		},
		{
			name: "edge to missing",
			mut:  func(_ *testing.T, d map[string]any) { delete(edges(d)[0], "to") },
			path: "/graph/edges/0/to", msg: "required",
		},
		{
			name: "edge label empty",
			mut:  func(_ *testing.T, d map[string]any) { edges(d)[0]["label"] = "" },
			path: "/graph/edges/0/label", msg: "must be non-empty when present",
		},
		{
			name: "edge label too long",
			mut:  func(_ *testing.T, d map[string]any) { edges(d)[0]["label"] = jsonVal(t, longLabel) },
			path: "/graph/edges/0/label", msg: "must be at most 80 characters",
		},
		{
			name: "too many edges",
			mut: func(_ *testing.T, d map[string]any) {
				graph(d)["edges"] = edgesOf(401)
			},
			path: "/graph/edges", msg: "must have at most 400 edges",
		},

		// tree lens
		{
			name: "tree missing", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { delete(d, "tree") },
			path: "/tree", msg: `required when lens is "tree"`,
		},
		{
			name: "graph forbidden with tree lens", src: validTreeJSON,
			mut: func(_ *testing.T, d map[string]any) {
				d["graph"] = map[string]any{"kind": "flow", "nodes": []any{}}
			},
			path: "/graph", msg: `must be absent when lens is "tree"`,
		},
		{
			name: "tree root missing", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { delete(tree(d), "root") },
			path: "/tree/root", msg: "required",
		},
		{
			name: "tree root empty", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["root"] = "" },
			path: "/tree/root", msg: "must not be empty",
		},
		{
			name: "tree root too long", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["root"] = jsonVal(t, longLabel) },
			path: "/tree/root", msg: "must be at most 80 characters",
		},
		{
			name: "tree unknown field", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["depth"] = 2 },
			path: "/tree/depth", msg: "unknown field",
		},
		{
			name: "entries missing", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { delete(tree(d), "entries") },
			path: "/tree/entries", msg: "required",
		},
		{
			name: "entries empty is allowed", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["entries"] = []any{} },
			path: "", msg: "",
			valid: true,
		},
		{
			name: "entries not an array", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["entries"] = 3 },
			path: "/tree/entries", msg: "must be a JSON array",
		},
		{
			name: "too many entries", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { tree(d)["entries"] = entriesOf(2001) },
			path: "/tree/entries", msg: "must have at most 2000 entries",
		},
		{
			name: "entry unknown field", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["mode"] = "0644" },
			path: "/tree/entries/0/mode", msg: "unknown field",
		},
		{
			name: "entry path missing", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { delete(entries(d)[0], "path") },
			path: "/tree/entries/0/path", msg: "required",
		},
		{
			name: "entry path absolute", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = "/tmp/x" },
			path: "/tree/entries/0/path", msg: `no leading "/"`,
		},
		{
			name: "entry path dotdot", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = "a/../b" },
			path: "/tree/entries/0/path", msg: `must not contain ".."`,
		},
		{
			name: "entry path backslash", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = `internal\visuals` },
			path: "/tree/entries/0/path", msg: "backslash",
		},
		{
			name: "entry path empty segment", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = "internal//visuals" },
			path: "/tree/entries/0/path", msg: "empty path segment",
		},
		{
			name: "entry path too long", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = jsonVal(t, longPath) },
			path: "/tree/entries/0/path", msg: "must be at most 512 bytes",
		},
		{
			name: "entry path newline", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["path"] = "a\nb" },
			path: "/tree/entries/0/path", msg: "control character",
		},
		{
			name: "entry duplicate path", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[1]["path"] = "internal/visuals/doc.go" },
			path: "/tree/entries/1/path", msg: "duplicate path",
		},
		{
			name: "entry type value", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["type"] = "symlink" },
			path: "/tree/entries/0/type", msg: "must be one of",
		},
		{
			name: "entry state missing", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { delete(entries(d)[0], "state") },
			path: "/tree/entries/0/state", msg: "required",
		},
		{
			name: "entry note empty", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[0]["note"] = "" },
			path: "/tree/entries/0/note", msg: "must be non-empty when present",
		},
		{
			name: "entry note too long", src: validTreeJSON,
			mut:  func(_ *testing.T, d map[string]any) { entries(d)[1]["note"] = jsonVal(t, longNote) },
			path: "/tree/entries/1/note", msg: "must be at most 200 characters",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, problems := Parse(tamper(t, tc.src, tc.mut))
			if tc.valid {
				if len(problems) != 0 {
					t.Fatalf("problems = %+v, want none", problems)
				}
				if doc == nil {
					t.Fatal("doc = nil, want a parsed document")
				}
				return
			}
			if doc != nil {
				t.Fatalf("doc = %+v, want nil", doc)
			}
			want := tc.wantN
			if want == 0 {
				want = 1
			}
			if len(problems) != want {
				t.Fatalf("problems = %+v, want %d", problems, want)
			}
			var found *Problem
			for i := range problems {
				if problems[i].Path == tc.path {
					found = &problems[i]
				}
			}
			if found == nil {
				t.Fatalf("no problem at %q in %+v", tc.path, problems)
			}
			if !strings.Contains(found.Message, tc.msg) {
				t.Errorf("message at %q = %q, want it to contain %q", tc.path, found.Message, tc.msg)
			}
		})
	}
}

func TestParseOversizedDocument(t *testing.T) {
	pad := bytes.Repeat([]byte(" "), MaxBytes)
	doc, problems := Parse(append([]byte(validGraphJSON), pad...))
	if doc != nil {
		t.Fatal("oversized document parsed")
	}
	if len(problems) != 1 || problems[0].Path != "" ||
		!strings.Contains(problems[0].Message, "the limit is 262144 bytes") {
		t.Fatalf("problems = %+v", problems)
	}
	// A document of exactly MaxBytes parses fine, so the check is on the whole
	// document and not on the JSON the padding sits outside of.
	exact := append([]byte(validGraphJSON), bytes.Repeat([]byte(" "), MaxBytes-len(validGraphJSON))...)
	if len(exact) != MaxBytes {
		t.Fatalf("seed padding is off: %d bytes", len(exact))
	}
	if _, problems := Parse(exact); len(problems) != 0 {
		t.Fatalf("just-under-limit document rejected: %+v", problems)
	}
}

func TestParseInvalidUTF8(t *testing.T) {
	bad := bytes.Replace([]byte(validGraphJSON), []byte("Login"), []byte{'L', 0xff, 0xfe, 0x00}, 1)
	doc, problems := Parse(bad)
	if doc != nil {
		t.Fatal("invalid UTF-8 parsed")
	}
	if len(problems) != 1 || problems[0].Path != "" ||
		!strings.Contains(problems[0].Message, "not valid UTF-8") {
		t.Fatalf("problems = %+v", problems)
	}
}

func TestParseBadJSON(t *testing.T) {
	for _, tc := range []struct{ name, src, msg string }{
		{"not json", `{"lens":`, "invalid JSON"},
		{"array", `[{"schema":"visual-doc/v1"}]`, "invalid JSON"},
		{"null", `null`, "must be a JSON object"},
		{"empty", ``, "invalid JSON"},
		{"trailing data", validGraphJSON + ` {}`, "unexpected data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, problems := Parse([]byte(tc.src))
			if doc != nil {
				t.Fatal("malformed input parsed")
			}
			if len(problems) != 1 || problems[0].Path != "" ||
				!strings.Contains(problems[0].Message, tc.msg) {
				t.Fatalf("problems = %+v, want one containing %q", problems, tc.msg)
			}
		})
	}
}

// TestParseProblemsAreSortedAndCapped feeds a document that breaks the same
// rule many times and checks the report contract: pointer order, at most 50.
// TestParseMessagesNeverQuoteInput is ADR-0097 § 2's rule on the validator's own
// side: a refusal names the rule and the pointer, never the text at them, so the
// answer a route forwards cannot carry a caller's document (or a credential it
// hid behind an escape) back to it.
func TestParseMessagesNeverQuoteInput(t *testing.T) {
	canary := "CANARY-never-quoted-0123456789"
	cases := []struct {
		name string
		src  string
		want string // the rule the report must name
	}{
		{
			name: "duplicate node id",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[` +
				`{"id":"` + canary + `","label":"A","state":"existing"},` +
				`{"id":"` + canary + `","label":"B","state":"existing"}]}}`,
			want: "duplicate node id",
		},
		{
			name: "duplicate group id",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","groups":[` +
				`{"id":"` + canary + `","label":"G"},{"id":"` + canary + `","label":"H"}],` +
				`"nodes":[{"id":"a","label":"A","state":"existing"}]}}`,
			want: "duplicate group id",
		},
		{
			name: "duplicate edge id",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[` +
				`{"id":"a","label":"A","state":"existing"},{"id":"b","label":"B","state":"existing"}],` +
				`"edges":[{"id":"` + canary + `","from":"a","to":"b","state":"proposed"},` +
				`{"id":"` + canary + `","from":"b","to":"a","state":"proposed"}]}}`,
			want: "duplicate edge id",
		},
		{
			name: "duplicate tree path",
			src: `{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[` +
				`{"path":"` + canary + `","type":"file","state":"added"},` +
				`{"path":"` + canary + `","type":"file","state":"modified"}]}}`,
			want: "duplicate path",
		},
		{
			name: "unknown field name",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","` + canary + `":1,` +
				`"graph":{"kind":"flow","nodes":[]}}`,
			want: "unknown field",
		},
		{
			name: "duplicate object key name",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[` +
				`{"id":"a","label":"A","state":"existing","` + canary + `":1,"` + canary + `":2}]}}`,
			want: "duplicate object key",
		},
		{
			name: "a label that breaks a rule",
			src: `{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[` +
				`{"id":"a","label":"` + strings.Repeat("x", 200) + `","state":"existing"}]}}`,
			want: "must be at most 80 characters",
		},
		{
			name: "bytes that are not JSON at all",
			src:  `{"schema":"` + canary,
			want: "invalid JSON",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, problems := Parse([]byte(tc.src))
			if doc != nil {
				t.Fatal("document accepted, want refused")
			}
			if len(problems) == 0 {
				t.Fatal("no problems reported")
			}
			hit := false
			for _, p := range problems {
				if !strings.Contains(p.Message, tc.want) {
					continue
				}
				hit = true
				if strings.Contains(p.Message, canary) {
					t.Errorf("message %q quotes the input at %q", p.Message, p.Path)
				}
			}
			if !hit {
				t.Errorf("problems = %+v, want one naming %q", problems, tc.want)
			}
			// The whole report is what a route forwards: no message may carry the
			// canary, whatever pointer it names.
			for _, p := range problems {
				if strings.Contains(p.Message, canary) {
					t.Errorf("message %q at %q carries document text", p.Message, p.Path)
				}
			}
		})
	}
}

func TestParseProblemsAreSortedAndCapped(t *testing.T) {
	mut := func(_ *testing.T, d map[string]any) {
		g := graph(d)
		delete(g, "edges")
		g["nodes"] = unlabeledNodes(300)
	}
	_, problems := Parse(tamper(t, validGraphJSON, mut))
	if len(problems) != maxProblems {
		t.Fatalf("got %d problems, want the cap of %d", len(problems), maxProblems)
	}
	for i := 1; i < len(problems); i++ {
		if problems[i-1].Path > problems[i].Path {
			t.Fatalf("problems not sorted by path: %q before %q",
				problems[i-1].Path, problems[i].Path)
		}
	}
	for _, p := range problems {
		if !strings.HasPrefix(p.Path, "/graph/nodes") {
			t.Fatalf("problem outside the nodes array: %+v", p)
		}
	}
}

func TestProblemJSONShape(t *testing.T) {
	_, problems := Parse([]byte(`{"lens":"diagram"}`))
	b, err := json.Marshal(problems)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"path":"/lens"`, `"path":"/schema"`, `"path":"/title"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("problems JSON %s lacks %s", b, want)
		}
	}
	if !sortedByPath(problems) {
		t.Errorf("problems not sorted: %+v", problems)
	}
}

func sortedByPath(problems []Problem) bool {
	for i := 1; i < len(problems); i++ {
		if problems[i-1].Path > problems[i].Path {
			return false
		}
	}
	return true
}

// --- helpers ---

func tamper(t *testing.T, src string, mut func(*testing.T, map[string]any)) []byte {
	t.Helper()
	if src == "" {
		src = validGraphJSON
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("seed document is not valid JSON: %v", err)
	}
	if mut != nil {
		mut(t, doc)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	return b
}

// jsonMut replaces a top-level field with raw JSON, so escapes and numbers
// survive exactly as written.
func jsonMut(t *testing.T, field, raw string) func(*testing.T, map[string]any) {
	return func(t *testing.T, d map[string]any) {
		d[field] = jsonVal(t, raw)
	}
}

func jsonVal(t *testing.T, raw string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("bad raw JSON %s: %v", raw, err)
	}
	return v
}

func tree(d map[string]any) map[string]any { return d["tree"].(map[string]any) }

func graph(d map[string]any) map[string]any { return d["graph"].(map[string]any) }

func groups(d map[string]any) []map[string]any  { return fieldList(graph(d), "groups") }
func nodes(d map[string]any) []map[string]any   { return fieldList(graph(d), "nodes") }
func edges(d map[string]any) []map[string]any   { return fieldList(graph(d), "edges") }
func entries(d map[string]any) []map[string]any { return fieldList(tree(d), "entries") }

func fieldList(obj map[string]any, field string) []map[string]any {
	items, _ := obj[field].([]any)
	out := make([]map[string]any, len(items))
	for i, e := range items {
		out[i], _ = e.(map[string]any)
	}
	return out
}

func refs(node map[string]any) []map[string]any { return fieldList(node, "refs") }

// groupsOf keeps the seed group id "api" first so node references hold.
func groupsOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		if i == 0 {
			out[i] = map[string]any{"id": "api", "label": "API"}
			continue
		}
		out[i] = map[string]any{"id": fmt.Sprintf("g%d", i), "label": fmt.Sprintf("Group %d", i)}
	}
	return out
}

// nodesOf keeps the seed node ids so the seed edges still resolve.
func nodesOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		switch i {
		case 0:
			out[i] = map[string]any{"id": "login", "label": "Login", "group": "api", "state": "existing"}
			continue
		case 1:
			out[i] = map[string]any{"id": "token", "label": "Token", "state": "existing"}
			continue
		}
		out[i] = map[string]any{
			"id":    fmt.Sprintf("n%d", i),
			"label": fmt.Sprintf("Node %d", i),
			"state": "existing",
		}
	}
	return out
}

// unlabeledNodes breaks exactly one rule, 300 times.
func unlabeledNodes(n int) []any {
	out := nodesOf(n)
	for _, node := range out {
		node.(map[string]any)["label"] = ""
	}
	return out
}

// edgesOf joins the first two nodes of the seed document n times with unique
// ids, so only the count rule is broken.
func edgesOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{
			"id":    fmt.Sprintf("e%d", i),
			"from":  "login",
			"to":    "token",
			"state": "existing",
		}
	}
	return out
}

func refsOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"path": fmt.Sprintf("internal/f%d.go", i), "line": i + 1}
	}
	return out
}

func entriesOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{
			"path":  fmt.Sprintf("internal/visuals/file%04d.go", i),
			"type":  "file",
			"state": "added",
		}
	}
	return out
}
