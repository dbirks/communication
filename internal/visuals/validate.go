package visuals

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxProblems caps what one Parse call reports; the document is rejected as a
// whole either way, so the first problems in pointer order are enough.
const maxProblems = 50

// idPattern is the shape of every id in a document (group, node, edge).
const idPattern = `^[a-z0-9][a-z0-9._-]{0,63}$`

var idRE = regexp.MustCompile(idPattern)

var (
	lenses      = []string{LensGraph, LensTree}
	kinds       = []string{KindFlow, KindArchitecture, KindDomain, KindAuth, KindRules, KindTests}
	states      = []string{StateExisting, StateAdded, StateChanged, StateRemoved, StateProposed}
	directions  = []string{"LR", "TB"}
	entryTypes  = []string{EntryFile, EntryDir}
	docFields   = []string{"schema", "lens", "title", "summary", "graph", "tree"}
	graphFields = []string{"kind", "direction", "groups", "nodes", "edges"}
	groupFields = []string{"id", "label"}
	nodeFields  = []string{"id", "label", "group", "state", "note", "refs"}
	refFields   = []string{"path", "line"}
	edgeFields  = []string{"id", "from", "to", "label", "state"}
	treeFields  = []string{"root", "entries"}
	entryFields = []string{"path", "type", "state", "note"}
)

// Limits on string lengths, in runes, and on path length in bytes.
const (
	maxTitle     = 120
	maxSummary   = 500
	maxLabel     = 80
	maxNote      = 200
	maxEdgeLabel = 80
	maxRoot      = 80
	maxPathBytes = 512
)

// Parse decodes and validates a visual-doc/v1 document. It returns the parsed
// document and no problems, or a nil document and the problems that explain
// why it was rejected. Problems are sorted by JSON pointer path and capped at
// maxProblems; a document with any problem is rejected whole.
//
// Unknown fields are rejected at every level, so a misspelled key is reported
// at its own pointer rather than silently dropped.
//
// A message names the rule and nothing else. It never quotes the key, id, path
// or label it refused — the pointer locates the value, the message says what is
// wrong with it — because this list is echoed to a caller that may have typed a
// credential into its document, and ADR-0097 § 2 says a refusal may not carry
// document text back.
func Parse(b []byte) (*Doc, []Problem) {
	p := &parser{}
	if len(b) > MaxBytes {
		p.addf("", "document is %d bytes, the limit is %d bytes", len(b), MaxBytes)
		return nil, p.finish()
	}
	if !utf8.Valid(b) {
		p.addf("", "document is not valid UTF-8")
		return nil, p.finish()
	}
	p.duplicateKeys(b)
	if len(p.problems) > 0 {
		return nil, p.finish()
	}
	top, err := objectOf(b)
	if err != nil {
		p.addf("", "%s", err)
		return nil, p.finish()
	}
	p.document(top)
	if len(p.problems) > 0 {
		return nil, p.finish()
	}
	// The walk above proved the document is well formed; decode it with the
	// standard decoder as a cross-check that the walked fields really are the
	// declared struct, and hand that value back to the caller.
	strict := json.NewDecoder(bytes.NewReader(b))
	strict.DisallowUnknownFields()
	var typed Doc
	if err := strict.Decode(&typed); err != nil {
		p.addf("", "%s", decodeRule(err))
		return nil, p.finish()
	}
	if typed.Graph != nil && typed.Graph.Direction == "" {
		typed.Graph.Direction = directions[0]
	}
	normalise(&typed)
	return &typed, nil
}

// normalise collapses an empty optional array to nil, because "groups": [] and
// no groups at all are the same document and encoding/json cannot tell them
// apart again: omitempty drops the empty array on marshal, so the re-parse of a
// parsed document must see nil. Without this the value an accepted document
// hands back differs from the value the same bytes decode to a second time.
func normalise(doc *Doc) {
	if doc.Graph != nil {
		doc.Graph.Groups = nilIfEmpty(doc.Graph.Groups)
		doc.Graph.Edges = nilIfEmpty(doc.Graph.Edges)
		for i := range doc.Graph.Nodes {
			doc.Graph.Nodes[i].Refs = nilIfEmpty(doc.Graph.Nodes[i].Refs)
		}
	}
}

// nilIfEmpty returns nil for an array with no elements in it.
func nilIfEmpty[S ~[]E, E any](s S) S {
	if len(s) == 0 {
		return nil
	}
	return s
}

// keyFrame is one open object or array in the duplicate-key scan.
type keyFrame struct {
	path    string // pointer to the container itself
	isArray bool
	keys    map[string]bool // object members seen so far
	key     string          // member whose value has not arrived yet
	pending bool            // an object read its key and awaits the value
	idx     int             // next element index, for arrays
}

// duplicateKeys rejects a repeated key in one JSON object. The decoder keeps
// the last value and drops the earlier one silently, so a document that says
// "title":"A","title":"B" would otherwise mean something other than what the
// author wrote. Malformed JSON is left to the decoder, which reports it better.
func (p *parser) duplicateKeys(b []byte) {
	dec := json.NewDecoder(bytes.NewReader(b))
	var stack []keyFrame
	for {
		tok, err := dec.Token()
		if err != nil {
			return // io.EOF or a syntax error: the strict decode reports it
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				path := ""
				if len(stack) > 0 {
					f := &stack[len(stack)-1]
					if f.isArray {
						path = join(f.path, f.idx)
						f.idx++
					} else {
						if !f.pending {
							return
						}
						path = join(f.path, f.key)
						f.pending = false
					}
				}
				stack = append(stack, keyFrame{path: path, isArray: d == '['})
			default:
				if len(stack) == 0 || stack[len(stack)-1].isArray != (d == ']') {
					return
				}
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if len(stack) == 0 {
			continue // top-level scalar
		}
		f := &stack[len(stack)-1]
		if f.isArray {
			f.idx++
			continue
		}
		if f.pending {
			f.pending = false
			continue
		}
		name, ok := tok.(string)
		if !ok {
			return
		}
		if f.keys == nil {
			f.keys = map[string]bool{}
		}
		if f.keys[name] {
			p.addf(join(f.path, name), "duplicate object key")
		}
		f.keys[name] = true
		f.key, f.pending = name, true
	}
}

// objectOf decodes the top-level JSON object, rejecting trailing data.
func objectOf(b []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	var top map[string]json.RawMessage
	if err := dec.Decode(&top); err != nil {
		return nil, decodeRule(err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("invalid JSON: unexpected data after the top-level value")
		}
		return nil, decodeRule(err)
	}
	if top == nil {
		return nil, errors.New("invalid JSON: the document must be a JSON object")
	}
	return top, nil
}

// decodeRule turns a decoder failure into the rule it broke. The decoder's own
// text is never used: a syntax error quotes the offending input rune and a
// DisallowUnknownFields error quotes the field name, so forwarding it would put
// a caller's text in a refusal — the thing ADR-0097 § 2 and the 422's contract
// forbid, and the reason the pointer list (not the prose) is the agent-facing
// error format. The pointer still locates the value; this names the rule.
func decodeRule(err error) error {
	m := strings.TrimSpace(err.Error())
	switch {
	case strings.Contains(m, "cannot unmarshal"):
		return errors.New("invalid JSON: a value has the wrong type for its field")
	case strings.Contains(m, "unknown field"):
		return errors.New("invalid JSON: an unknown field")
	case strings.Contains(m, "EOF"):
		return errors.New("invalid JSON: the document ends in the middle of a value")
	default:
		return errors.New("invalid JSON: the bytes are not valid JSON")
	}
}

type parser struct {
	problems []Problem
}

func (p *parser) addf(path, format string, args ...any) {
	p.problems = append(p.problems, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (p *parser) finish() []Problem {
	if len(p.problems) == 0 {
		return nil
	}
	slices.SortFunc(p.problems, func(a, b Problem) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Message, b.Message)
	})
	if len(p.problems) > maxProblems {
		p.problems = p.problems[:maxProblems]
	}
	return p.problems
}

// document validates the top level and, from there, the one lens the document
// declares. It records problems and returns whatever it could assemble; Parse
// only hands back a document when it recorded none.
func (p *parser) document(top map[string]json.RawMessage) {
	p.unknown("", top, docFields)
	if raw, ok := top["schema"]; !ok {
		p.addf("/schema", "required")
	} else if s, ok := p.stringAt("/schema", raw, 0, false); ok && s != SchemaV1 {
		p.addf("/schema", "must be %q", SchemaV1)
	}
	lens := ""
	if raw, ok := top["lens"]; !ok {
		p.addf("/lens", "required")
	} else if s, ok := p.stringAt("/lens", raw, 0, false); ok {
		lens = s
		if !slices.Contains(lenses, s) {
			p.addf("/lens", "must be one of %s", quotedList(lenses))
		}
	}
	if raw, ok := top["title"]; !ok {
		p.addf("/title", "required")
	} else {
		p.label("/title", raw, maxTitle, false)
	}
	if raw, ok := top["summary"]; ok {
		p.presentString("/summary", raw, maxSummary, true)
	}

	_, hasGraph := top["graph"]
	_, hasTree := top["tree"]
	switch {
	case lens == LensGraph:
		if !hasGraph {
			p.addf("/graph", "required when lens is %q", LensGraph)
		} else {
			p.graph(top["graph"])
		}
		if hasTree {
			p.addf("/tree", "must be absent when lens is %q", LensGraph)
		}
	case lens == LensTree:
		if !hasTree {
			p.addf("/tree", "required when lens is %q", LensTree)
		} else {
			p.tree(top["tree"])
		}
		if hasGraph {
			p.addf("/graph", "must be absent when lens is %q", LensTree)
		}
	default:
		// Without a usable lens the required/forbidden half is meaningless and
		// the lens problem is already reported; still check what is there.
		if hasGraph {
			p.graph(top["graph"])
		}
		if hasTree {
			p.tree(top["tree"])
		}
	}
}

func (p *parser) graph(raw json.RawMessage) {
	const path = "/graph"
	obj := p.object(path, raw, graphFields)
	if obj == nil {
		return
	}
	if raw, ok := obj["kind"]; !ok {
		p.addf(path+"/kind", "required")
	} else if s, ok := p.stringAt(path+"/kind", raw, 0, false); ok && !slices.Contains(kinds, s) {
		p.addf(path+"/kind", "must be one of %s", strings.Join(kinds, ", "))
	}
	if raw, ok := obj["direction"]; ok {
		if s, ok := p.stringAt(path+"/direction", raw, 0, false); ok && !slices.Contains(directions, s) {
			p.addf(path+"/direction", "must be one of %s", quotedList(directions))
		}
	}

	groups := map[string]bool{}
	for i, item := range p.optionalArray(path, "groups", obj, MaxGroups, "groups") {
		id := p.group(join(path, "groups", i), item)
		if id == "" {
			continue
		}
		if groups[id] {
			p.addf(join(path, "groups", i, "id"), "duplicate group id")
			continue
		}
		groups[id] = true
	}

	nodes := map[string]bool{}
	for i, item := range p.requiredArray(path, "nodes", obj, MaxNodes, "nodes") {
		id := p.node(join(path, "nodes", i), item, groups)
		if id == "" {
			continue
		}
		if nodes[id] {
			p.addf(join(path, "nodes", i, "id"), "duplicate node id")
			continue
		}
		nodes[id] = true
	}

	edges := map[string]bool{}
	for i, item := range p.optionalArray(path, "edges", obj, MaxEdges, "edges") {
		id := p.edge(join(path, "edges", i), item, nodes)
		if id == "" {
			continue
		}
		if edges[id] {
			p.addf(join(path, "edges", i, "id"), "duplicate edge id")
			continue
		}
		edges[id] = true
	}
}

// group validates one group and returns its id (empty when absent or invalid).
func (p *parser) group(path string, item json.RawMessage) string {
	obj := p.object(path, item, groupFields)
	if obj == nil {
		return ""
	}
	p.needLabel(obj, path, "label", maxLabel, false)
	return p.needID(obj, path, "id")
}

// node validates one node against the groups defined so far and returns its id.
func (p *parser) node(path string, item json.RawMessage, groups map[string]bool) string {
	obj := p.object(path, item, nodeFields)
	if obj == nil {
		return ""
	}
	p.needLabel(obj, path, "label", maxLabel, false)
	p.needState(obj, path)
	if group := p.optString(obj, path, "group", maxLabel); group != "" && !groups[group] {
		p.addf(join(path, "group"), "names a group that is not defined")
	}
	p.optString(obj, path, "note", maxNote)
	for i, ref := range p.optionalArray(path, "refs", obj, MaxRefsPerNode, "refs") {
		p.ref(join(path, "refs", i), ref)
	}
	return p.needID(obj, path, "id")
}

func (p *parser) ref(path string, item json.RawMessage) {
	obj := p.object(path, item, refFields)
	if obj == nil {
		return
	}
	if raw, ok := obj["path"]; !ok {
		p.addf(path+"/path", "required")
	} else if s, ok := p.stringAt(path+"/path", raw, 0, false); ok {
		p.checkRelPath(path+"/path", s)
	}
	if raw, ok := obj["line"]; ok {
		if n, ok := p.intAt(path+"/line", raw); ok && n < 1 {
			p.addf(path+"/line", "must be at least 1")
		}
	}
}

// edge validates one edge, including that both ends name a defined node.
func (p *parser) edge(path string, item json.RawMessage, nodes map[string]bool) string {
	obj := p.object(path, item, edgeFields)
	if obj == nil {
		return ""
	}
	id := p.needID(obj, path, "id")
	p.needState(obj, path)
	p.optString(obj, path, "label", maxEdgeLabel)
	for _, end := range []string{"from", "to"} {
		raw, ok := obj[end]
		if !ok {
			p.addf(join(path, end), "required")
			continue
		}
		s, ok := p.stringAt(join(path, end), raw, maxLabel, false)
		if !ok || s == "" {
			continue
		}
		if !nodes[s] {
			p.addf(join(path, end), "names a node that is not defined")
		}
	}
	return id
}

func (p *parser) tree(raw json.RawMessage) {
	const path = "/tree"
	obj := p.object(path, raw, treeFields)
	if obj == nil {
		return
	}
	p.needLabel(obj, path, "root", maxRoot, false)
	seen := map[string]bool{}
	for i, item := range p.requiredArray(path, "entries", obj, MaxEntries, "entries") {
		ep := join(path, "entries", i)
		entryObj := p.object(ep, item, entryFields)
		if entryObj == nil {
			continue
		}
		if raw, ok := entryObj["path"]; !ok {
			p.addf(ep+"/path", "required")
		} else if s, ok := p.stringAt(ep+"/path", raw, 0, false); ok {
			p.checkRelPath(ep+"/path", s)
			if s != "" {
				if seen[s] {
					p.addf(ep+"/path", "duplicate path")
				}
				seen[s] = true
			}
		}
		if raw, ok := entryObj["type"]; !ok {
			p.addf(ep+"/type", "required")
		} else if s, ok := p.stringAt(ep+"/type", raw, 0, false); ok && !slices.Contains(entryTypes, s) {
			p.addf(ep+"/type", "must be one of %s", quotedList(entryTypes))
		}
		p.needState(entryObj, ep)
		p.optString(entryObj, ep, "note", maxNote)
	}
}

// object decodes one JSON object and rejects unknown fields. It returns nil
// (never an empty map) when the value is not an object at all, so callers do
// not report a second problem for the same value.
func (p *parser) object(path string, raw json.RawMessage, allowed []string) map[string]json.RawMessage {
	if kindOf(raw) != '{' {
		p.addf(path, "must be a JSON object")
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		p.addf(path, "must be a JSON object")
		return nil
	}
	p.unknown(path, obj, allowed)
	return obj
}

// unknown reports every field the document holds that the schema does not.
func (p *parser) unknown(path string, obj map[string]json.RawMessage, allowed []string) {
	for name := range obj {
		if !slices.Contains(allowed, name) {
			p.addf(join(path, name), "unknown field")
		}
	}
}

// optionalArray reads an array field that may be absent.
func (p *parser) optionalArray(path, field string, obj map[string]json.RawMessage, max int, noun string) []json.RawMessage {
	raw, ok := obj[field]
	if !ok {
		return nil
	}
	return p.array(join(path, field), raw, max, noun)
}

// requiredArray reads an array field that must be present. An empty array is
// accepted: it is how a document says "nothing here" (no nodes, everything
// removed), which is different from the field being absent.
func (p *parser) requiredArray(path, field string, obj map[string]json.RawMessage, max int, noun string) []json.RawMessage {
	raw, ok := obj[field]
	if !ok {
		p.addf(join(path, field), "required")
		return nil
	}
	return p.array(join(path, field), raw, max, noun)
}

// array decodes one JSON array and enforces its length limit.
func (p *parser) array(path string, raw json.RawMessage, max int, noun string) []json.RawMessage {
	if kindOf(raw) != '[' {
		p.addf(path, "must be a JSON array")
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		p.addf(path, "must be a JSON array")
		return nil
	}
	if len(items) > max {
		p.addf(path, "must have at most %d %s (has %d)", max, noun, len(items))
	}
	return items
}

// needID validates a required identifier field and returns it.
func (p *parser) needID(obj map[string]json.RawMessage, path, field string) string {
	raw, ok := obj[field]
	if !ok {
		p.addf(join(path, field), "required")
		return ""
	}
	s, ok := p.stringAt(join(path, field), raw, 0, false)
	if !ok {
		return ""
	}
	if !idRE.MatchString(s) {
		p.addf(join(path, field), "must match %s", idPattern)
	}
	return s
}

// needLabel validates a required, non-empty, length-bounded string field.
func (p *parser) needLabel(obj map[string]json.RawMessage, path, field string, maxRunes int, allowNewline bool) string {
	raw, ok := obj[field]
	if !ok {
		p.addf(join(path, field), "required")
		return ""
	}
	return p.label(join(path, field), raw, maxRunes, allowNewline)
}

// needState validates the required state enum shared by nodes, edges and entries.
func (p *parser) needState(obj map[string]json.RawMessage, path string) {
	raw, ok := obj["state"]
	if !ok {
		p.addf(join(path, "state"), "required")
		return
	}
	s, ok := p.stringAt(join(path, "state"), raw, 0, false)
	if ok && !slices.Contains(states, s) {
		p.addf(join(path, "state"), "must be one of %s", strings.Join(states, ", "))
	}
}

// optString validates an optional string field.
func (p *parser) optString(obj map[string]json.RawMessage, path, field string, maxRunes int) string {
	raw, ok := obj[field]
	if !ok {
		return ""
	}
	return p.presentString(join(path, field), raw, maxRunes, field == "note")
}

// presentString validates an optional string that must carry content when the
// key is present: "note":"" says nothing, and omitempty erases it on the next
// marshal, so the accepted document would not be the document that round trips.
func (p *parser) presentString(path string, raw json.RawMessage, maxRunes int, allowNewline bool) string {
	s, ok := p.stringAt(path, raw, maxRunes, allowNewline)
	if !ok {
		return ""
	}
	if s == "" {
		p.addf(path, "must be non-empty when present")
		return ""
	}
	return s
}

// stringAt validates one string value: type, control characters, replacement
// characters and, when maxRunes is positive, length in runes. A lone surrogate
// escape such as "\ud800" arrives here as U+FFFD, so rejecting U+FFFD is what
// keeps the returned document identical to the bytes that were parsed.
func (p *parser) stringAt(path string, raw json.RawMessage, maxRunes int, allowNewline bool) (string, bool) {
	if kindOf(raw) != '"' {
		p.addf(path, "must be a string")
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		p.addf(path, "must be a string")
		return "", false
	}
	if strings.ContainsRune(s, utf8.RuneError) {
		p.addf(path, "must not contain U+FFFD (a lone surrogate escape is not a character)")
		return "", false
	}
	if r := badControl(s, allowNewline); r >= 0 {
		if allowNewline {
			p.addf(path, "must not contain control character U+%04X (only a newline is allowed)", r)
		} else {
			p.addf(path, "must not contain control character U+%04X", r)
		}
		return "", false
	}
	if maxRunes > 0 {
		if n := utf8.RuneCountInString(s); n > maxRunes {
			p.addf(path, "must be at most %d characters (is %d)", maxRunes, n)
		}
	}
	return s, true
}

// label is stringAt plus the non-empty rule.
func (p *parser) label(path string, raw json.RawMessage, maxRunes int, allowNewline bool) string {
	s, ok := p.stringAt(path, raw, maxRunes, allowNewline)
	if !ok {
		return ""
	}
	if s == "" {
		p.addf(path, "must not be empty")
	}
	return s
}

// intAt validates an integer value without accepting 1.0 or 1e3.
func (p *parser) intAt(path string, raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	n, err := strconv.Atoi(string(trimmed))
	if err == nil {
		return n, true
	}
	if _, e2 := strconv.ParseFloat(string(trimmed), 64); e2 == nil {
		p.addf(path, "must be a whole number")
	} else {
		p.addf(path, "must be a number")
	}
	return 0, false
}

// checkRelPath enforces the shared rules for ref paths and tree entry paths.
// It reports the first rule the value breaks: a leading "/" is also an empty
// segment, and one pointer should carry one message.
func (p *parser) checkRelPath(path, v string) {
	switch {
	case v == "":
		p.addf(path, "must not be empty")
		return
	case strings.HasPrefix(v, "/"):
		p.addf(path, `must be a relative path (no leading "/")`)
		return
	case strings.Contains(v, `\`):
		p.addf(path, "must not contain a backslash")
		return
	case len(v) > maxPathBytes:
		p.addf(path, "must be at most %d bytes (is %d)", maxPathBytes, len(v))
		return
	}
	if r := badControl(v, false); r >= 0 {
		p.addf(path, "must not contain control character U+%04X", r)
		return
	}
	for i, seg := range strings.Split(v, "/") {
		if seg == "" {
			p.addf(path, "must not contain an empty path segment")
			return
		}
		if seg == "." {
			p.addf(path, `must not contain a "." segment`)
			return
		}
		if seg == ".." {
			p.addf(path, `must not contain ".."`)
			return
		}
		if i == 0 && strings.HasSuffix(seg, ":") {
			p.addf(path, "must be a relative repository path (no drive letter)")
			return
		}
	}
}

// join extends a pointer prefix with raw segments, escaping each of them.
// Array indexes are passed as ints and need no escaping.
func join(base string, segments ...any) string {
	var b strings.Builder
	b.WriteString(base)
	for _, seg := range segments {
		b.WriteString("/")
		switch v := seg.(type) {
		case string:
			b.WriteString(escapeToken(v))
		case int:
			b.WriteString(strconv.Itoa(v))
		}
	}
	return b.String()
}

func escapeToken(seg string) string {
	seg = strings.ReplaceAll(seg, "~", "~0")
	return strings.ReplaceAll(seg, "/", "~1")
}

func quotedList(v []string) string {
	parts := make([]string, len(v))
	for i, s := range v {
		parts[i] = strconv.Quote(s)
	}
	return strings.Join(parts, ", ")
}

// badControl returns the first offending rune in s, or -1 when s is clean.
// allowNewline permits U+000A only; every other C0, DEL and C1 rune counts as
// a control character.
func badControl(s string, allowNewline bool) rune {
	for _, r := range s {
		if r == '\n' && allowNewline {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return r
		}
	}
	return -1
}

// kindOf reports the JSON kind of a raw value: '{', '[', '"', 'b', 'n', 'd'
// for a number, or 0 when the value is unusable.
func kindOf(raw json.RawMessage) byte {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 {
		return 0
	}
	switch c := trimmed[0]; c {
	case '{', '[', '"':
		return c
	case 't', 'f':
		return 'b'
	case 'n':
		return 'n'
	default:
		if c == '-' || (c >= '0' && c <= '9') {
			return 'd'
		}
		return 0
	}
}
