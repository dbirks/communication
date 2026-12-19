package api

// Route-level tests for ADR-0097 § 2's visuals surface: what the browser may
// read, what a turn's token may write, and the exact answer each refusal gives.
// The store is faked — a fake that keeps the real one's rules (project-scoped
// reads, a compare-and-swap revise, the token check on the canonical text),
// because what is under test here is the HTTP contract. The SQL, the immutability
// of a revision row and the migration are internal/store/postgres/visuals_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/visuals"
)

const (
	visProjA       = "01987a6c-4d5e-7f1a-9b2c-3d4e5f6a7b80"
	visProjB       = "01987a6c-4d5e-7f1a-9b2c-3d4e5f6a7b81"
	visConvOwn     = "01987a70-1111-7000-8000-abcdef012345" // the token's conversation
	visConvOther   = "01987a70-2222-7000-8000-abcdef012345" // same project, another chat
	visConvForeign = "01987a70-3333-7000-8000-abcdef012345" // another project
	visTurn        = "01987a74-4444-7000-8000-abcdef012345"
	visDocA        = "01987a75-5555-7000-8000-abcdef012345"
	visDocB        = "01987a75-6666-7000-8000-abcdef012345"

	visTokenOK     = "vis_token_material_for_route_tests"
	visTokenBad    = "vis_rejected_token_material_route"
	visTokenGone   = "vis_expired_token_material_route"
	visSessionCook = "communication_session=route-test-session"
)

// --- the fake store --------------------------------------------------------

// visFakeDoc is one document with its revision history.
type visFakeDoc struct {
	head      VisualDoc
	revisions map[int]VisualRevision
}

// visFakeStore keeps the rules the routes' answers depend on: a read is scoped
// by the project it names, a revise is a compare-and-swap that returns the head
// the caller lost against, and the credential refusal runs on the canonical text
// the column would hold.
type visFakeStore struct {
	docs  map[string]*visFakeDoc
	order []string

	leaseDead string // a turn the store refuses a write for, with ErrVisualLeaseLost
	denyScope bool   // the store's own scope check refusing
	storeDown bool   // the datastore being unable to answer
	// bareConflict makes a CAS miss arrive as the bare ErrVisualConflict with no
	// head and no document id, which is what the postgres store actually returns.
	bareConflict bool
	// revisionErr makes the history read fail, so a test can prove the body read
	// answers rather than serving a list with holes.
	revisionErr error

	redactors []func(string) (string, int) // what each write was handed
	nextSeq   int
}

func newVisFakeStore() *visFakeStore {
	return &visFakeStore{docs: map[string]*visFakeDoc{}, nextSeq: 1}
}

func visGraphBody(title, label string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"` + title +
		`","graph":{"kind":"flow","nodes":[{"id":"a","label":"` + label + `","state":"existing"}]}}`)
}

func visTreeBody(title string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"tree","title":"` + title +
		`","tree":{"root":"internal","entries":[{"path":"api/visuals.go","type":"file","state":"added"}]}}`)
}

// visCanonical is what a jsonb column would hold: the parsed document, re-encoded
// with no HTML escaping. The credential check runs on this, not on the request
// bytes, which is the whole point of the store's rule (a `\u0063ot_…` escape
// decodes on the way in).
func visCanonical(t *testing.T, body []byte) []byte {
	t.Helper()
	doc, problems := visuals.Parse(body)
	if doc == nil {
		t.Fatalf("fixture body refused: %+v", problems)
	}
	out, err := visCanonicalOf(doc)
	if err != nil {
		t.Fatalf("canonicalise: %v", err)
	}
	return out
}

func visCanonicalOf(doc *visuals.Doc) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (f *visFakeStore) PublishVisual(_ context.Context, projectID, conversationID, turnID string,
	body []byte, redact func(string) (string, int)) (VisualDoc, int, error) {
	if f.storeDown {
		return VisualDoc{}, 0, ErrVisualUnavailable
	}
	if f.leaseDead != "" && f.leaseDead == turnID {
		return VisualDoc{}, 0, ErrVisualLeaseLost
	}
	if f.denyScope {
		return VisualDoc{}, 0, ErrVisualForbidden
	}
	doc, problems := visuals.Parse(body)
	if doc == nil {
		return VisualDoc{}, 0, fmt.Errorf("fake store: body refused late: %v", problems)
	}
	if redact != nil {
		f.redactors = append(f.redactors, redact)
	}
	stored, n := body, 0
	if redact != nil {
		canonical, err := visCanonicalOf(doc)
		if err != nil {
			return VisualDoc{}, 0, err
		}
		text, count := redact(string(canonical))
		stored, n = []byte(text), count
	}
	if visTokenInText.Match(stored) {
		return VisualDoc{}, 0, ErrVisualCarriesToken
	}
	id := fmt.Sprintf("01987a75-0000-7000-8000-abcdef0123%02d", f.nextSeq)
	f.nextSeq++
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Add(time.Duration(f.nextSeq) * time.Minute)
	head := VisualDoc{
		ID: id, ProjectID: projectID, ConversationID: conversationID, Title: doc.Title,
		Lens: doc.Lens, HeadRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	f.docs[id] = &visFakeDoc{head: head, revisions: map[int]VisualRevision{1: {
		Revision: 1, Body: json.RawMessage(stored), TurnID: turnID, CreatedAt: now,
	}}}
	f.order = append(f.order, id)
	return head, n, nil
}

func (f *visFakeStore) ReviseVisual(_ context.Context, projectID, conversationID, documentID string,
	base int, turnID string, body []byte, redact func(string) (string, int)) (VisualDoc, int, error) {
	if f.storeDown {
		return VisualDoc{}, 0, ErrVisualUnavailable
	}
	if f.leaseDead != "" && f.leaseDead == turnID {
		return VisualDoc{}, 0, ErrVisualLeaseLost
	}
	doc, ok := f.docs[documentID]
	// The real store puts the caller's project and conversation in the WHERE of the
	// statement that locks the row, so an out-of-scope document and an unknown one
	// are one miss here too — the route's own 403/404 split is the route's choice of
	// answer, not a fact this fake leaks.
	if !ok || doc.head.ProjectID != projectID || doc.head.ConversationID != conversationID {
		return VisualDoc{}, 0, ErrVisualNotFound
	}
	if f.bareConflict {
		// The postgres store's shape: the sentinel, no head, no document.
		return VisualDoc{}, 0, ErrVisualConflict
	}
	if doc.head.HeadRevision != base {
		// The loser gets the head it lost against: an agent that has to rebase
		// has to know what to rebase onto.
		return doc.head, 0, &VisualConflict{DocumentID: documentID, HeadRevision: doc.head.HeadRevision}
	}
	parsed, problems := visuals.Parse(body)
	if parsed == nil {
		return doc.head, 0, fmt.Errorf("fake store: body refused late: %v", problems)
	}
	if parsed.Lens != doc.head.Lens {
		return doc.head, 0, fmt.Errorf("%w: this document is %q", ErrVisualLensMismatch, doc.head.Lens)
	}
	if redact != nil {
		f.redactors = append(f.redactors, redact)
	}
	stored, n := body, 0
	if redact != nil {
		canonical, err := visCanonicalOf(parsed)
		if err != nil {
			return doc.head, 0, err
		}
		text, count := redact(string(canonical))
		stored, n = []byte(text), count
	}
	if visTokenInText.Match(stored) {
		return doc.head, 0, ErrVisualCarriesToken
	}
	next := base + 1
	now := doc.head.UpdatedAt.Add(time.Duration(next) * time.Minute)
	doc.revisions[next] = VisualRevision{Revision: next, Body: json.RawMessage(stored), TurnID: turnID, CreatedAt: now}
	doc.head.HeadRevision = next
	doc.head.HeadStale = false
	doc.head.Title = parsed.Title
	doc.head.UpdatedAt = now
	return doc.head, n, nil
}

func (f *visFakeStore) GetVisual(_ context.Context, projectID, documentID string, revision int) (VisualDoc, VisualRevision, error) {
	if f.storeDown {
		return VisualDoc{}, VisualRevision{}, ErrVisualUnavailable
	}
	doc, ok := f.docs[documentID]
	if !ok || doc.head.ProjectID != projectID {
		return VisualDoc{}, VisualRevision{}, ErrVisualNotFound
	}
	want := revision
	if want == 0 {
		want = doc.head.HeadRevision
	}
	rev, ok := doc.revisions[want]
	if !ok {
		return VisualDoc{}, VisualRevision{}, ErrVisualNotFound
	}
	head := doc.head
	head.HeadStale = doc.revisions[head.HeadRevision].Stale
	return head, rev, nil
}

func (f *visFakeStore) ListRevisionSummaries(_ context.Context, projectID, documentID string) ([]VisualRevisionSummary, error) {
	if f.storeDown {
		return nil, ErrVisualUnavailable
	}
	if f.revisionErr != nil {
		return nil, f.revisionErr
	}
	doc, ok := f.docs[documentID]
	if !ok || doc.head.ProjectID != projectID {
		return nil, ErrVisualNotFound
	}
	out := make([]VisualRevisionSummary, 0, len(doc.revisions))
	for n, rev := range doc.revisions {
		out = append(out, VisualRevisionSummary{Revision: n, Stale: rev.Stale, CreatedAt: rev.CreatedAt})
	}
	slices.SortFunc(out, func(a, b VisualRevisionSummary) int { return a.Revision - b.Revision })
	return out, nil
}

func (f *visFakeStore) ListVisuals(_ context.Context, projectID, conversationID string) ([]VisualDoc, error) {
	if f.storeDown {
		return nil, ErrVisualUnavailable
	}
	var out []VisualDoc
	for i := len(f.order) - 1; i >= 0; i-- {
		doc := f.docs[f.order[i]]
		head := doc.head
		head.HeadStale = doc.revisions[head.HeadRevision].Stale
		if head.ProjectID == projectID && head.ConversationID == conversationID {
			out = append(out, head)
		}
	}
	return out, nil
}

func (f *visFakeStore) ScopeOfVisual(_ context.Context, documentID string) (VisualScope, error) {
	doc, ok := f.docs[documentID]
	if !ok {
		return VisualScope{}, ErrVisualNotFound
	}
	return VisualScope{ProjectID: doc.head.ProjectID, ConversationID: doc.head.ConversationID}, nil
}

// --- the fake credential and conversation seams ----------------------------

type visFakeTokens struct{ grants map[string]VisualsGrant }

func (f *visFakeTokens) Verify(_ context.Context, raw string) (VisualsGrant, error) {
	if g, ok := f.grants[raw]; ok {
		return g, nil
	}
	if raw == visTokenGone {
		// The verifier could not decide: 503, never a fake "your token is bad".
		return VisualsGrant{}, errors.New("the token store is unreachable")
	}
	return VisualsGrant{}, ErrUnauthenticated
}

// visFakeThreads is the membership read (a caller may see a conversation iff the
// fixture lists it) and the denial rows the refusals must leave behind.
type visFakeThreads struct {
	members map[string]string // conversation id -> project id
	denied  []string
	denyErr error // RecordDenied failing: the answer must not change over it
}

func (f *visFakeThreads) GetConversation(_ context.Context, _ Caller, conversationID string) (ConversationView, error) {
	projectID, ok := f.members[conversationID]
	if !ok {
		return ConversationView{}, ErrConversationNotFound
	}
	return ConversationView{ID: conversationID, ProjectID: projectID}, nil
}

func (f *visFakeThreads) RecordDenied(_ context.Context, _ Caller, conversationID, action string) error {
	if f.denyErr != nil {
		return f.denyErr
	}
	f.denied = append(f.denied, action+" "+conversationID)
	return nil
}

func visGrantOf(projectID, conversationID string) VisualsGrant {
	return VisualsGrant{
		ProjectID: projectID, ConversationID: conversationID,
		TurnID: visTurn, OwnerUserID: "u-owner",
	}
}

// --- the fixture -----------------------------------------------------------

type visFixture struct {
	server  *Server
	store   *visFakeStore
	tokens  *visFakeTokens
	threads *visFakeThreads

	// The secret scan's seam as the routes use it: which scope each write asked
	// about, whether the provider answers, and whether the handler wiped what it
	// was given (ADR-0097 § 3).
	scopes      []string
	redactorErr error
	noSecrets   bool
	wiped       int
}

// newVisFixture builds the world every test starts from: the token's own
// conversation with one two-revision document (its head marked stale), another
// conversation of the same project, and a conversation in another project with a
// document of its own. The session cookie is what the browser door reads, so the
// fake authenticator only resolves a request that carries it.
func newVisFixture(t *testing.T) *visFixture {
	t.Helper()
	store := newVisFakeStore()
	store.docs[visDocA] = &visFakeDoc{
		head: VisualDoc{
			ID: visDocA, ProjectID: visProjA, ConversationID: visConvOwn, Title: "flow",
			Lens: "graph", HeadRevision: 2, HeadStale: true,
			CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000600, 0).UTC(),
		},
		revisions: map[int]VisualRevision{
			1: {Revision: 1, Body: visGraphBody("flow", "first"), TurnID: visTurn,
				CreatedAt: time.Unix(1700000000, 0).UTC()},
			2: {Revision: 2, Body: visGraphBody("flow", "second"), TurnID: visTurn, Stale: true,
				CreatedAt: time.Unix(1700000600, 0).UTC()},
		},
	}
	store.order = append(store.order, visDocA)
	store.docs[visDocB] = &visFakeDoc{
		head: VisualDoc{
			ID: visDocB, ProjectID: visProjB, ConversationID: visConvForeign, Title: "elsewhere",
			Lens: "tree", HeadRevision: 1,
			CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000000, 0).UTC(),
		},
		revisions: map[int]VisualRevision{1: {
			Revision: 1, Body: visTreeBody("elsewhere"), TurnID: visTurn,
			CreatedAt: time.Unix(1700000000, 0).UTC()}},
	}
	store.order = append(store.order, visDocB)

	fx := &visFixture{
		store:   store,
		tokens:  &visFakeTokens{grants: map[string]VisualsGrant{visTokenOK: visGrantOf(visProjA, visConvOwn)}},
		threads: &visFakeThreads{members: map[string]string{visConvOwn: visProjA, visConvOther: visProjA}},
	}
	auth := AuthenticatorFunc(func(r *http.Request) (*Principal, error) {
		if strings.Contains(r.Header.Get("Cookie"), "communication_session=route-test-session") {
			return testPrincipal(), nil
		}
		return nil, ErrUnauthenticated
	})
	fx.server = New(Config{ReplicaName: "r-1", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 43}, auth, nil)
	RegisterVisuals(fx.server, VisualsDeps{
		Store: store, Tokens: fx.tokens, Conversations: fx.threads,
		// The provider records the scope each write was scanned for, which is the
		// part of ADR-0097 § 3 a static hook could not express.
		Redactor: func(_ context.Context, projectID, conversationID string) (func(string) (string, int), func(), error) {
			fx.scopes = append(fx.scopes, projectID+" "+conversationID)
			if fx.redactorErr != nil {
				return nil, nil, fx.redactorErr
			}
			if fx.noSecrets {
				// The ledger said this conversation holds no values: no hook, and
				// the store writes the body canonical.
				return nil, func() { fx.wiped++ }, nil
			}
			return func(s string) (string, int) {
				return strings.ReplaceAll(s, "secret-value", "[REDACTED]"), 1
			}, func() { fx.wiped++ }, nil
		},
	})
	return fx
}

// call sends one request. A non-empty bearer is an agent call and carries no
// cookie; an empty one is a browser call and carries no bearer — the two doors
// never hold both credentials, which is the rule TestVisualsCredentialsDoNotCross
// Doors is about.
func (fx *visFixture) call(t *testing.T, method, path, body, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	} else {
		r.Header.Set("Cookie", visSessionCook)
	}
	return do(t, fx.server, r)
}

func visPublish(conversationID string, body []byte) string {
	return `{"conversation_id":"` + conversationID + `","body":` + string(body) + `}`
}

func visRevise(base int, body []byte) string {
	return `{"base_revision":` + strconv.Itoa(base) + `,"body":` + string(body) + `}`
}

// visOversizeBody is a syntactically fine JSON object just past the document
// cap and inside the request envelope's own headroom, so the size gate — not the
// envelope cap, not the validator — is what answers.
func visOversizeBody(t *testing.T) []byte {
	t.Helper()
	head := []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"big","pad":"`)
	tail := []byte(`"}`)
	pad := bytes.Repeat([]byte("a"), visuals.MaxBytes+256-len(head)-len(tail))
	body := append(append(append([]byte{}, head...), pad...), tail...)
	if len(body) <= visuals.MaxBytes {
		t.Fatalf("oversize fixture is %d bytes, want past %d", len(body), visuals.MaxBytes)
	}
	if len(body)+len(visPublish(visConvOwn, nil)) > int(visMaxRequestBytes) {
		t.Fatalf("oversize fixture fills the request envelope too: %d bytes", len(body))
	}
	return body
}

// --- the browser's reads ---------------------------------------------------

func TestVisualsBrowserListNeedsProjectMembership(t *testing.T) {
	fx := newVisFixture(t)

	rec := fx.call(t, http.MethodGet, "/api/v1/conversations/"+visConvOwn+"/visuals", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("member list: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var out visListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("list body: %v: %s", err, rec.Body)
	}
	if len(out.Visuals) != 1 || out.Visuals[0].ID != visDocA || out.Visuals[0].HeadRevision != 2 {
		t.Fatalf("list = %+v, want the one document at head 2", out.Visuals)
	}
	if out.Visuals[0].UpdatedAt.IsZero() || out.Visuals[0].Lens != "graph" {
		t.Errorf("list row = %+v, want the lens and updated_at the rail draws", out.Visuals[0])
	}
	if !out.Visuals[0].HeadStale || !strings.Contains(rec.Body.String(), `"head_stale":true`) {
		t.Errorf("list row = %+v, want the required head_stale=true field", out.Visuals[0])
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store on a read of live state", got)
	}

	// A thread outside the caller's projects gets the 404 every conversation read
	// gives — never a 403 that would confirm the thread exists — and the refusal
	// leaves the audit row ADR-0014 § 3 requires.
	rec = fx.call(t, http.MethodGet, "/api/v1/conversations/"+visConvForeign+"/visuals", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-member: status = %d, want 404: %s", rec.Code, rec.Body)
	}
	if len(fx.threads.denied) != 1 || fx.threads.denied[0] != "visuals.list "+visConvForeign {
		t.Errorf("denied = %v, want the denial row for visuals.list", fx.threads.denied)
	}

	// A malformed id is refused before any lookup, so a typo cannot probe.
	rec = fx.call(t, http.MethodGet, "/api/v1/conversations/not-a-uuid/visuals", "", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("malformed id: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if len(fx.threads.denied) != 1 {
		t.Errorf("denied = %v, want a malformed id to reach no lookup at all", fx.threads.denied)
	}
}

func TestVisualsBrowserGetServesTheBodyAndTheStaleFlag(t *testing.T) {
	fx := newVisFixture(t)

	rec := fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocA, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var out visReadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body: %v: %s", err, rec.Body)
	}
	if out.Revision.Revision != 2 || out.Document.HeadRevision != 2 || !out.Document.HeadStale {
		t.Errorf("read = %+v, want the stale head (2) reported in both halves", out)
	}
	// The history travels with the body (ADR-0097 § 2's browser read and its
	// revision list): every revision, ascending, numbers and dates and the stale
	// flag only — the switcher must not need a round trip per revision.
	if len(out.Revisions) != 2 || out.Revisions[0].Revision != 1 || out.Revisions[1].Revision != 2 {
		t.Fatalf("revisions = %+v, want [1 2] ascending", out.Revisions)
	}
	if out.Revisions[0].Stale || !out.Revisions[1].Stale {
		t.Errorf("revisions = %+v, want the flags the rows carry", out.Revisions)
	}
	if out.Revisions[0].CreatedAt.IsZero() {
		t.Error("revisions[0].created_at is zero; a switcher labels its entries with it")
	}
	if !out.Revision.Stale {
		t.Error("stale = false; the fixture's head revision carries the flag")
	}
	if out.Revision.TurnID != visTurn {
		t.Errorf("turn_id = %q, want the turn that wrote it: a diagram is attributable or it is noise",
			out.Revision.TurnID)
	}
	// The body is the JSON object, not a string holding one: the renderer walks
	// it as data, and a quoted document would be a second encoding to unwrap.
	var doc map[string]any
	if err := json.Unmarshal(out.Revision.Body, &doc); err != nil {
		t.Fatalf("revision.body is not a JSON object: %v: %s", err, out.Revision.Body)
	}
	if doc["lens"] != "graph" || doc["schema"] != visuals.SchemaV1 {
		t.Errorf("body = %v, want the visual-doc/v1 graph that was stored", doc)
	}

	// ?revision=N reads history; a revision the history does not hold is the same
	// 404 as an unknown document; a revision that is not a number is refused
	// before a read, never clamped to one.
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocA+"?revision=1", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("revision=1: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body: %v", err)
	}
	if out.Revision.Revision != 1 || out.Revision.Stale {
		t.Errorf("revision 1 = %+v, want revision 1 and not stale", out.Revision)
	}
	for _, q := range []string{"?revision=9", "?revision=abc", "?revision=0", "?revision=-2"} {
		rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocA+q, "", "")
		want := http.StatusNotFound
		if q != "?revision=9" {
			want = http.StatusUnprocessableEntity
		}
		if rec.Code != want {
			t.Errorf("%s: status = %d, want %d: %s", q, rec.Code, want, rec.Body)
		}
	}

	// A revision read answers the whole history, not the slice: asking for
	// revision 1 still names revision 2, or the switcher would hide the head.
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocA+"?revision=1", "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body at revision 1: %v", err)
	}
	if len(out.Revisions) != 2 || out.Revisions[1].Revision != 2 {
		t.Errorf("revisions at ?revision=1 = %+v, want both revisions", out.Revisions)
	}

	// The history is part of the answer, not enrichment: a read that cannot fetch
	// it says so instead of showing a switcher with holes in it.
	fx.store.revisionErr = ErrVisualUnavailable
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocA, "", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("history read failing: status = %d, want 503: %s", rec.Code, rec.Body)
	}
	fx.store.revisionErr = nil

	// A document of another project: 404 through the browser door too, and the
	// membership read is what refused it (the body was never the thing in hand).
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocB, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("another project's document: status = %d, want 404: %s", rec.Code, rec.Body)
	}
	if len(fx.threads.denied) == 0 {
		t.Error("a refused browser read left no denial row (ADR-0014 §3)")
	}
}

// --- the token's writes ----------------------------------------------------

func TestVisualsPublishThenReviseThenConflictThenRefusals(t *testing.T) {
	fx := newVisFixture(t)

	// 1. publish lands revision 1 and names the document back.
	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visTreeBody("what I added")), visTokenOK)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish: status = %d, want 201: %s", rec.Code, rec.Body)
	}
	var created visWriteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("publish body: %v: %s", err, rec.Body)
	}
	if created.Revision != 1 || created.Document.HeadRevision != 1 {
		t.Errorf("publish = %+v, want revision 1", created)
	}
	if created.Document.Lens != "tree" || created.Document.Title != "what I added" {
		t.Errorf("publish = %+v, want the title and lens read out of the body", created.Document)
	}
	id := created.Document.ID

	// 2. revise against that base lands 2 and reports it.
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+id+"/revise",
		visRevise(1, visTreeBody("what I added now")), visTokenOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("revise: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var revised visWriteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &revised); err != nil {
		t.Fatalf("revise body: %v", err)
	}
	if revised.Revision != 2 {
		t.Errorf("revise = %+v, want revision 2", revised)
	}

	// 3. the same base again is a 409 carrying the head: the loser re-reads
	// instead of guessing (ADR-0097 § 2's compare-and-swap).
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+id+"/revise",
		visRevise(1, visTreeBody("would have clobbered")), visTokenOK)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale base: status = %d, want 409: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"code":"base_revision_stale"`) ||
		!strings.Contains(body, `"head_revision":2`) {
		t.Errorf("409 problem = %s, want code base_revision_stale and head_revision 2", body)
	}

	// 4. a body the schema refuses answers 422 with the validator's pointers and
	// writes nothing at all.
	docsBefore := len(fx.store.order)
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, []byte(`{"schema":"visual-doc/v1","lens":"pie","title":"x",`+
			`"graph":{"kind":"flow","nodes":[{"id":"A","label":"x","state":"existing"}]}}`)), visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad lens and bad id: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	var problem struct {
		Type     string `json:"type"`
		Code     string `json:"code"`
		Problems []struct {
			Path    string `json:"path"`
			Message string `json:"message"`
		} `json:"problems"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatalf("422 body: %v: %s", err, rec.Body)
	}
	if problem.Code != "visual_document_invalid" ||
		problem.Type != "https://communication.dev/errors/visual_document_invalid" {
		t.Errorf("422 code/type = %q / %q, want the stable code and its errors:// URI",
			problem.Code, problem.Type)
	}
	joined := strings.Builder{}
	for _, p := range problem.Problems {
		joined.WriteString(p.Path + " ")
	}
	for _, want := range []string{"/lens", "/graph/nodes/0/id"} {
		if !strings.Contains(joined.String(), want) {
			t.Errorf("422 paths = %s, want one naming %s", joined.String(), want)
		}
	}
	if got := len(fx.store.order); got != docsBefore {
		t.Errorf("store holds %d documents after a 422, want the %d it held before: a refused body writes nothing",
			got, docsBefore)
	}

	// 5. an oversized document is 413 before the validator runs, so the answer is
	// the limit rather than complaints about a truncated picture.
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visOversizeBody(t)), visTokenOK)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: status = %d, want 413: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), strconv.Itoa(visuals.MaxBytes)) {
		t.Errorf("413 does not name the limit: %s", rec.Body)
	}

	// 6. the envelope is not optional, and a revise that does not say what it is
	// against is a blind overwrite wearing a compare-and-swap's clothes.
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish", string(visTreeBody("bare")), visTokenOK)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bare document: status = %d, want 400: %s", rec.Code, rec.Body)
	}
	// A publish that names no destination is a 422 pointing at the envelope, not a
	// 403: nothing about the caller's authority was tested yet.
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		`{"body":`+string(visTreeBody("nowhere"))+`}`, visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "/conversation_id") {
		t.Fatalf("missing conversation_id: status = %d, want 422 pointing at it: %s", rec.Code, rec.Body)
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+id+"/revise",
		`{"body":`+string(visTreeBody("no base"))+`}`, visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing base_revision: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "/base_revision") {
		t.Errorf("422 does not point at base_revision: %s", rec.Body)
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		`{"conversation_id":"`+visConvOwn+`","body":`+string(visTreeBody("junk"))+`,"extra":true}`, visTokenOK)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown envelope field: status = %d, want 400: %s", rec.Code, rec.Body)
	}
	// Both documented 400s of this surface are `VisualProblem`s, and that schema
	// requires `code`: an envelope refusal written as a bare about:blank problem
	// would answer a body its own document forbids.
	if body := rec.Body.String(); !strings.Contains(body, `"code":"visual_envelope_invalid"`) ||
		!strings.Contains(body, `"type":"https://communication.dev/errors/visual_envelope_invalid"`) {
		t.Errorf("envelope 400 = %s, want the stable code and its errors:// URI", body)
	}
}

// TestVisualsBareConflictSentinelIs409 covers the store the real database is: one
// that reports a compare-and-swap miss with the bare ErrVisualConflict and no head
// row. The route then answers the same 409 the rich shape gets, with the head it
// re-reads — never the 500 an unclassified error would be.
func TestVisualsBareConflictSentinelIs409(t *testing.T) {
	fx := newVisFixture(t)

	fx.store.bareConflict = true
	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocA+"/revise",
		visRevise(2, visGraphBody("flow", "third")), visTokenOK)
	if rec.Code != http.StatusConflict {
		t.Fatalf("bare conflict sentinel: status = %d, want 409: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"code":"base_revision_stale"`) ||
		!strings.Contains(body, `"head_revision":2`) {
		t.Errorf("409 problem = %s, want the code and the head the route re-read (2)", body)
	}
	// And the write did not land: the loser's body is nowhere in the history.
	if head := fx.store.docs[visDocA].head.HeadRevision; head != 2 {
		t.Errorf("head = %d, want the document untouched at 2", head)
	}
}

// TestVisualsLensChangeIsRefusedByCode is ADR-0097 § 2's "a document keeps its
// lens" answered as a refusal of the caller's body, not as a server failure: a
// store that says so gets 422 `lens_change_refused` and writes nothing.
func TestVisualsLensChangeIsRefusedByCode(t *testing.T) {
	fx := newVisFixture(t)

	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocA+"/revise",
		visRevise(2, visTreeBody("I turned your graph into a tree")), visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("lens change: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"code":"lens_change_refused"`) {
		t.Errorf("422 = %s, want the stable code lens_change_refused", body)
	}
	if head := fx.store.docs[visDocA].head; head.HeadRevision != 2 || head.Lens != "graph" {
		t.Errorf("document = %+v, want it untouched at graph/2", head)
	}
	if strings.Contains(rec.Body.String(), "tree") && strings.Contains(rec.Body.String(), "I turned") {
		t.Errorf("the refusal echoed the body: %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "I turned") {
		t.Errorf("the refusal echoed the body's text: %s", rec.Body)
	}
}

func TestVisualsRedactorRunsBeforeTheRowAndTheServedBodyIsWhatWasStored(t *testing.T) {
	fx := newVisFixture(t)

	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visGraphBody("leaks", "secret-value")), visTokenOK)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish: status = %d, want 201: %s", rec.Code, rec.Body)
	}
	if len(fx.store.redactors) != 1 {
		t.Fatalf("the store was handed %d redactors, want 1: the route may not store an unscrubbed body",
			len(fx.store.redactors))
	}
	var created visWriteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("publish body: %v", err)
	}
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+created.Document.ID, "", visTokenOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("read back: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "secret-value") {
		t.Error("the served body still carries the value the redactor replaces: what a reader sees " +
			"must be what was stored, not what was sent")
	}
	if !strings.Contains(rec.Body.String(), "[REDACTED]") {
		t.Errorf("the served body carries no redaction marker: %s", rec.Body)
	}
	// The scan is the GRANT's scope, not a body field: a publish that names its own
	// conversation still gets the value set the token's conversation holds.
	if len(fx.scopes) != 1 || fx.scopes[0] != visProjA+" "+visConvOwn {
		t.Errorf("the route asked for the secret scan of %v, want [%s %s]",
			fx.scopes, visProjA, visConvOwn)
	}
	// And the plaintext it was handed is gone, not parked in the closure.
	if fx.wiped != 1 {
		t.Errorf("wipe ran %d times, want 1: the handler may not keep a conversation's values alive", fx.wiped)
	}
}

// TestVisualsSecretScanFailureWritesNothing is ADR-0097 § 3's fail-closed half: a
// conversation whose values this replica cannot resolve gets no row at all rather
// than a row that might carry one. It applies to both write doors.
func TestVisualsSecretScanFailureWritesNothing(t *testing.T) {
	fx := newVisFixture(t)
	fx.redactorErr = errors.New("postgres: conversation secret scanner has no keyring")
	docs := len(fx.store.order)

	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visGraphBody("leaks", "secret-value")), visTokenOK)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("publish with a broken scan: status = %d, want 503: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"code":"redaction_unavailable"`) {
		t.Errorf("the refusal names no actionable code: %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "secret-value") || strings.Contains(rec.Body.String(), "keyring") {
		t.Errorf("the refusal echoed the body or the scanner's internals: %s", rec.Body)
	}
	if len(fx.store.order) != docs {
		t.Errorf("a refused scan still wrote a document: %d rows", len(fx.store.order))
	}

	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocA+"/revise",
		visRevise(2, visGraphBody("flow", "secret-value")), visTokenOK)
	if rec.Code != http.StatusServiceUnavailable || fx.store.docs[visDocA].head.HeadRevision != 2 {
		t.Fatalf("revise with a broken scan: status = %d, head = %d, want 503 and no new revision (%s)",
			rec.Code, fx.store.docs[visDocA].head.HeadRevision, rec.Body)
	}
	// The scan was attempted, so the refusal is the scan's own; the plaintext was
	// never in hand, so there is nothing to wipe.
	if len(fx.scopes) != 2 || fx.wiped != 0 {
		t.Errorf("scopes = %v, wiped = %d, want two attempts and no wipe", fx.scopes, fx.wiped)
	}
}

// TestVisualsConversationWithoutSecretsStoresCanonical is the other side of the
// same rule: a conversation the ledger says holds no values is not a failure, and
// its body is stored as the canonical text with redaction_count 0 rather than
// being refused for the scanner's absence.
func TestVisualsConversationWithoutSecretsStoresCanonical(t *testing.T) {
	fx := newVisFixture(t)
	fx.noSecrets = true

	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visGraphBody("clean", "Login")), visTokenOK)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish with no secrets: status = %d, want 201: %s", rec.Code, rec.Body)
	}
	if len(fx.store.redactors) != 0 {
		t.Error("the store was handed a redactor for a conversation with no values; it must report 0, not a hook")
	}
	if fx.wiped != 1 {
		t.Errorf("wipe ran %d times, want 1: the provider's contract is to answer a wipe for every call", fx.wiped)
	}
}

func TestVisualsTokenCrossConversationIs403AndCrossProjectIs404(t *testing.T) {
	fx := newVisFixture(t)

	// Publishing into another conversation of the SAME project: the caller proved
	// it holds a grant, and the grant does not reach that chat. 403, and audited
	// against the token's own conversation — never the one it reached for.
	before := len(fx.threads.denied)
	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOther, visTreeBody("somewhere else")), visTokenOK)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-conversation publish: status = %d, want 403: %s", rec.Code, rec.Body)
	}
	if len(fx.threads.denied) != before+1 || fx.threads.denied[len(fx.threads.denied)-1] != "visuals.publish "+visConvOwn {
		t.Errorf("denied = %v, want one row attributed to the token's own conversation", fx.threads.denied)
	}
	if len(fx.store.order) != 2 {
		t.Errorf("store holds %d documents, want the refused publish to have written nothing", len(fx.store.order))
	}

	// A document of ANOTHER PROJECT answers 404, not 403: ADR-0097 Security's
	// rule that this surface cannot be probed for existence.
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocB, "", visTokenOK)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project get: status = %d, want 404: %s", rec.Code, rec.Body)
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocB+"/revise",
		visRevise(1, visTreeBody("not mine")), visTokenOK)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project revise: status = %d, want 404: %s", rec.Code, rec.Body)
	}

	// Move that same document into the token's project but a different
	// conversation, and the answer becomes the 403 the conversation rule is about.
	fx.store.docs[visDocB].head.ProjectID = visProjA
	fx.store.docs[visDocB].head.ConversationID = visConvOther
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals/"+visDocB, "", visTokenOK)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("same-project other-conversation get: status = %d, want 403: %s", rec.Code, rec.Body)
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocB+"/revise",
		visRevise(1, visTreeBody("not mine either")), visTokenOK)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("same-project other-conversation revise: status = %d, want 403: %s", rec.Code, rec.Body)
	}

	// The token still reads its own conversation's rail, and it holds only its
	// own conversation's documents.
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals", "", visTokenOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("token list: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var out visListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("list body: %v", err)
	}
	if len(out.Visuals) != 1 || out.Visuals[0].ID != visDocA {
		t.Errorf("token list = %+v, want only its own conversation's document", out.Visuals)
	}
}

func TestVisualsCredentialsDoNotCrossDoors(t *testing.T) {
	fx := newVisFixture(t)

	// A visuals token on a browser route: the browser chain reads the session
	// cookie and nothing else, so a bearer header authenticates no session and the
	// read is 401 — the token cannot drive a browser surface.
	rec := fx.call(t, http.MethodGet, "/api/v1/conversations/"+visConvOwn+"/visuals", "", visTokenOK)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token on a browser read: status = %d, want 401: %s", rec.Code, rec.Body)
	}
	// An anonymous request to the shared body read is refused by the cookie chain,
	// and the token chain refuses it too when the bearer header is the only thing
	// the caller has: neither door opens on nothing.
	rec = do(t, fx.server, httptest.NewRequest(http.MethodGet, "/api/v1/visuals/"+visDocA, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous body read: status = %d, want 401: %s", rec.Code, rec.Body)
	}

	// A session cookie on the tool's writes: 401, and nothing was stored.
	before := len(fx.store.order)
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visTreeBody("cookie write")), "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie on an agent route: status = %d, want 401: %s", rec.Code, rec.Body)
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/"+visDocA+"/revise",
		visRevise(2, visTreeBody("cookie revise")), "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie on an agent route: status = %d, want 401: %s", rec.Code, rec.Body)
	}
	if len(fx.store.order) != before {
		t.Error("a session cookie reached the store on an agent route")
	}

	// An unknown token is 401; a verifier that cannot decide is 503 — never a
	// made-up "your token is bad" over an outage that is not the caller's.
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"vis_nope_this_is_not_minted", http.StatusUnauthorized},
		{visTokenBad, http.StatusUnauthorized},
		{visTokenGone, http.StatusServiceUnavailable},
	} {
		rec = fx.call(t, http.MethodGet, "/api/v1/visuals", "", tc.token)
		if rec.Code != tc.want {
			t.Errorf("token %q: status = %d, want %d: %s", tc.token, rec.Code, tc.want, rec.Body)
		}
	}

	// A grant that lost its turn is no grant: the routes could not fence a write
	// on a lease they cannot name, so the guard refuses it.
	fx.tokens.grants["vis_turn_less_token_material"] = VisualsGrant{
		ProjectID: visProjA, ConversationID: visConvOwn, OwnerUserID: "u",
	}
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals", "", "vis_turn_less_token_material")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("grant without a turn: status = %d, want 401: %s", rec.Code, rec.Body)
	}

	// And with no verifier wired at all — a deployment that never opted a profile
	// in — every agent route is 401 rather than a 404 the caller could read as
	// "this feature does not exist here".
	bare := New(Config{Logger: discardLogger()}, fakeReadiness{expected: 43}, nil, nil)
	RegisterVisuals(bare, VisualsDeps{Store: newVisFakeStore(), Conversations: &visFakeThreads{}})
	rec = do(t, bare, httptest.NewRequest(http.MethodGet, "/api/v1/visuals", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent route without a verifier: status = %d, want 401: %s", rec.Code, rec.Body)
	}
}

func TestVisualsStoreRefusalsKeepTheirAnswers(t *testing.T) {
	fx := newVisFixture(t)

	// A turn whose lease died: the token outlived its reason, so 401 — ADR-0097 §
	// 2's whole point in tying the two lifetimes together.
	fx.store.leaseDead = visTurn
	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visTreeBody("late")), visTokenOK)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("dead lease: status = %d, want 401: %s", rec.Code, rec.Body)
	}
	fx.store.leaseDead = ""

	// The store catching a credential on the canonical text (an escape the
	// serve-side regex cannot see) is the same 400, not a 500 about the store.
	// The fixture is the whole point of the store's rule: the request bytes say
	// `\u0076is_…`, a jsonb column says `vis_…`, and a check run on the wrong one
	// launders a live credential into a stored body.
	secret := "vis_" + strings.Repeat("a", 24)
	raw := string(visGraphBody("launder", secret))
	escaped := []byte(strings.Replace(raw, secret, `\u0076is_`+strings.Repeat("a", 24), 1))
	if visTokenInText.Match(escaped) {
		t.Fatal("the escaped fixture still matches the raw-byte check; the test proves nothing")
	}
	if !visTokenInText.Match(visCanonical(t, escaped)) {
		t.Fatal("the canonical form of the escaped fixture hides the credential")
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, escaped), visTokenOK)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("escaped credential: status = %d, want 400: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("the refusal echoed the credential: %s", rec.Body)
	}

	// The store refusing the write's scope is a 403 with its denial row.
	fx.store.denyScope = true
	before := len(fx.threads.denied)
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOwn, visTreeBody("scope")), visTokenOK)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("store scope refusal: status = %d, want 403: %s", rec.Code, rec.Body)
	}
	if len(fx.threads.denied) != before+1 {
		t.Errorf("denied = %v, want one more row", fx.threads.denied)
	}
	fx.store.denyScope = false

	// A datastore outage is 503 on both doors, and never a silent empty list that
	// a reader would take for an honest "nothing here".
	fx.store.storeDown = true
	rec = fx.call(t, http.MethodGet, "/api/v1/visuals", "", visTokenOK)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store down (agent): status = %d, want 503: %s", rec.Code, rec.Body)
	}
	rec = fx.call(t, http.MethodGet, "/api/v1/conversations/"+visConvOwn+"/visuals", "", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store down (browser): status = %d, want 503: %s", rec.Code, rec.Body)
	}
}

func TestVisualsRefusalsNeverEchoTheBody(t *testing.T) {
	fx := newVisFixture(t)

	// A document whose every string is a canary: whatever the answer says about
	// it, it may name the pointer and the rule, never the text at them.
	canary := "CANARY-do-not-echo-this-text"
	body := []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"` + canary +
		`","graph":{"kind":"flow","nodes":[{"id":"` + canary + `","label":"` + canary +
		`","state":"purple"}],"edges":[{"id":"e","from":"` + canary + `","to":"missing","state":"proposed"}]}}`)
	rec := fx.call(t, http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, body), visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), canary) {
		t.Errorf("the 422 echoed the document's text: %s", rec.Body)
	}

	// A credential in a body is refused without repeating it.
	token := "vis_" + strings.Repeat("a", 24)
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, visGraphBody("t", token)), visTokenOK)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("token in body: status = %d, want 400: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Errorf("the 400 echoed the credential: %s", rec.Body)
	}

	// A duplicate id is the validator's other echo-prone report: it now names the
	// rule, and the pointer that locates it is an index, so the canary appears
	// nowhere in the answer.
	idCanary := "CANARY-duplicate-node-id"
	dup := []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"t","graph":{"kind":"flow","nodes":[` +
		`{"id":"` + idCanary + `","label":"A","state":"existing"},` +
		`{"id":"` + idCanary + `","label":"B","state":"existing"}]}}`)
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, dup), visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate node id: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), idCanary) {
		t.Errorf("the 422 echoed the duplicate id: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "duplicate node id") {
		t.Errorf("the 422 does not name the rule: %s", rec.Body)
	}

	// A duplicate *object key* is the case the pointer has to carry the caller's own
	// text in, and the escaped credential is how that text reaches the response even
	// though the raw-byte gate above cannot see it: `\u0063ot_…` decodes to `cot_…`
	// in the pointer. The rule is still named, the credential is still not repeated.
	secretKey := "\\u0063ot_" + strings.Repeat("a", 20)
	dupKey := []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"t","graph":{"kind":"flow","nodes":[` +
		`{"id":"a","label":"A","state":"existing","` + secretKey + `":1,"` + secretKey + `":2}]}}`)
	if visTokenInText.Match(dupKey) {
		t.Fatal("the escaped key still matches the raw-byte check; the test proves nothing")
	}
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, dupKey), visTokenOK)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("escaped credential as a key: status = %d, want 422: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "cot_") {
		t.Errorf("the 422 carried the credential the escape hid: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "duplicate object key") ||
		!strings.Contains(rec.Body.String(), "[REDACTED]") {
		t.Errorf("the 422 neither names the rule nor marks what it removed: %s", rec.Body)
	}
}

// TestVisualsAuditFailureDoesNotChangeTheAnswer is the refusal's last property: the
// denial row is a fact the server would like to record, and a refusal that becomes
// a 500 because the audit insert failed tells the caller something it should not
// learn and hides the refusal that should have been visible.
func TestVisualsAuditFailureDoesNotChangeTheAnswer(t *testing.T) {
	fx := newVisFixture(t)
	fx.threads.denyErr = errors.New("the audit insert failed")

	// A browser refusal: still the 404 that hides existence.
	rec := fx.call(t, http.MethodGet, "/api/v1/conversations/"+visConvForeign+"/visuals", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("denial row failing: status = %d, want the same 404: %s", rec.Code, rec.Body)
	}
	// A bearer scope refusal: still the 403, still nothing written.
	rec = fx.call(t, http.MethodPost, "/api/v1/visuals/publish",
		visPublish(visConvOther, visTreeBody("somewhere else")), visTokenOK)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denial row failing on a write: status = %d, want the same 403: %s", rec.Code, rec.Body)
	}
	if len(fx.store.order) != 2 {
		t.Errorf("store holds %d documents, want the refused publish to have written nothing", len(fx.store.order))
	}
	if len(fx.threads.denied) != 0 {
		t.Errorf("denied = %v, want no row recorded through a failing seam", fx.threads.denied)
	}
}

// TestVisualsLeaseLostWritesNoDenialRow records what the 401 for a dead lease is
// not: a refusal of a caller who reached outside its grant, which is what a denial
// row means (ADR-0014 § 3). The token belongs to this conversation; the turn behind
// it is simply gone, so the answer is 401 and the audit trail of the thread stays
// clean of a probe that never happened.
func TestVisualsLeaseLostWritesNoDenialRow(t *testing.T) {
	fx := newVisFixture(t)
	fx.store.leaseDead = visTurn
	before := len(fx.threads.denied)

	for _, call := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/visuals/publish", visPublish(visConvOwn, visTreeBody("late"))},
		{http.MethodPost, "/api/v1/visuals/" + visDocA + "/revise", visRevise(2, visTreeBody("late"))},
	} {
		rec := fx.call(t, call.method, call.path, call.body, visTokenOK)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401: %s", call.path, rec.Code, rec.Body)
		}
		if len(fx.threads.denied) != before {
			t.Errorf("%s: denied = %v, want no denial row for a dead lease", call.path, fx.threads.denied)
		}
	}
}

func TestVisualsGuardRefusesToMountOutsideItsPrefix(t *testing.T) {
	s := New(Config{Logger: discardLogger()}, fakeReadiness{expected: 43}, nil, nil)
	tokens := func() VisualsTokens { return &visFakeTokens{} }
	for _, pattern := range []string{
		"POST /api/v1/orchestrator/publish",
		"POST /api/v1/conversations/{conversationId}/visuals",
		"GET /api/v1/projects/{projectId}/visuals",
		"GET /api/v1/visuals-but-not-really",
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("HandleVisuals accepted %s outside its prefix", pattern)
				}
			}()
			s.HandleVisuals(tokens, pattern, http.NotFoundHandler())
		}()
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("HandleVisualsDual accepted %s outside its prefix", pattern)
				}
			}()
			s.HandleVisualsDual(pattern, http.NotFoundHandler())
		}()
	}
	// Inside the prefix, everything the surface uses mounts, and the guard is what
	// answers a request that arrives without one: 401, never a fallthrough. The dual
	// GET — the one route that carries both credentials — mounts through the same
	// guard, which is the point of HandleVisualsDual existing.
	for _, pattern := range []string{
		"GET /api/v1/visuals",
		"POST /api/v1/visuals/{id}/revise",
		"POST /api/v1/visuals/publish",
	} {
		s.HandleVisuals(tokens, pattern, http.NotFoundHandler())
	}
	s.HandleVisualsDual("GET /api/v1/visuals/{id}", http.NotFoundHandler())
	rec := do(t, s, httptest.NewRequest(http.MethodGet, "/api/v1/visuals", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("guard answer = %d, want 401: %s", rec.Code, rec.Body)
	}
}

// TestVisualsRoutesAreDocumented is this surface's contract guard, the same
// two-way diff the other route tables run: the patterns visuals.go registers and
// the operations api/openapi.yaml declares are one set. A route in code and not
// the document is a client that cannot know it exists; a route in the document
// and not in code is a UI that draws a button for a 404.
func TestVisualsRoutesAreDocumented(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi document: %v", err)
	}
	registered := visRegisteredPatterns(t, "visuals.go")
	// The MCP endpoint registers through the same HandleVisuals guard, in its
	// own file: the documented set is the union of both.
	for key := range visRegisteredPatterns(t, "visuals_mcp.go") {
		registered[key] = true
	}
	documented := visOpenAPIOperations(t, string(raw))
	m4SetEqual(t, "api/openapi.yaml's visuals operations vs the registered patterns", documented, registered)
	if len(registered) != 7 {
		t.Errorf("the visuals surface registers %d routes, want the 5 ADR-0097 § 2 mounts plus the MCP endpoint's POST and 405 GET: %v",
			len(registered), visSortedKeys(registered))
	}
}

// visRegisteredPatterns reads the file back and takes the method+path of every
// route it registers, on whichever registrar it used.
func visRegisteredPatterns(t *testing.T, file string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	pat := regexp.MustCompile(`"(GET|POST) (/api/v1/[^"]+)"`)
	out := map[string]bool{}
	for _, m := range pat.FindAllStringSubmatch(string(raw), -1) {
		if !strings.Contains(m[2], "visual") {
			continue
		}
		key := m[1] + " " + m[2]
		if out[key] {
			t.Errorf("%s registered twice in %s", key, file)
		}
		out[key] = true
	}
	if len(out) == 0 {
		t.Fatalf("%s registers no visuals routes", file)
	}
	return out
}

// visOpenAPIOperations takes the (METHOD, path) pairs the document declares for
// the visuals surface: the tool's own prefix and the conversation's rail.
func visOpenAPIOperations(t *testing.T, doc string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	var current string
	for _, line := range strings.Split(doc, "\n") {
		if m := regexp.MustCompile(`^  (/api/v1/[^:]+):$`).FindStringSubmatch(line); m != nil {
			// Any other path closes the visuals block, so a later route's own
			// methods cannot read as visuals operations.
			current = ""
			if strings.Contains(m[1], "visual") {
				current = m[1]
			}
			continue
		}
		if current == "" {
			continue
		}
		if m := regexp.MustCompile(`^    (get|post):$`).FindStringSubmatch(line); m != nil {
			out[strings.ToUpper(m[1])+" "+current] = true
		}
	}
	if len(out) == 0 {
		t.Fatal("api/openapi.yaml declares no visuals operations")
	}
	return out
}

func visSortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
