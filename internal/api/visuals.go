package api

// ADR-0097 § 2: the `visuals` tool service. Agent-authored visual documents
// (internal/visuals, visual-doc/v1) reach the app through two doors of one
// service, and this file is where both are mounted:
//
//   - the browser's reads, on the session cookie and the same project
//     membership check every other conversation read applies — this is the only
//     way the UI obtains a body (ADR-0097 § 2), and it is what the chat's
//     "Shows" rail and the document view are drawn from;
//   - the agent's writes and its own reads, on a per-turn bearer token that
//     reaches exactly one conversation. The token is a new authority, not a
//     reuse of ADR-0095's: it can draw pictures about its own chat and nothing
//     else, so it is accepted under exactly one path prefix and refused
//     everywhere else (the guard below panics on any other mount).
//
// What the service is NOT: an artifact surface (bodies are parsed, diffed and
// rendered inline, not streamed as opaque bytes), a session-control surface
// (no start/message/wait/answer is reachable here), or a general document store
// (there is no update path that rewrites a stored revision: `revise` is a
// compare-and-swap append, and a loser gets a 409 with the head it should have
// read). A body is never rendered: the schema in internal/visuals is the
// boundary, the conversation's own materialized secrets are scrubbed out of it
// before the row exists (or the write is refused for not being scannable), and
// only typed React components in ui/src draw it (V-D1).
//
// The order every write follows is the store's own (internal/store/postgres/
// visuals.go visPrepare): the size cap, then the credential refusal, then the
// validator, then this conversation's redaction and re-parse inside the publish
// transaction. Nothing is written before all four have passed, and no refusal
// echoes a body: the 422 names JSON pointers and rules, never the text at them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dbirks/communication/internal/visuals"
)

// VisualsRoutePrefix is the only path prefix a visuals token authenticates
// (ADR-0097 § 2, the shape of OrchestratorRoutePrefix). The prefix root itself
// is the agent's list route, so the guard admits the root and everything below
// it, and refuses a route that merely starts with the same letters.
const VisualsRoutePrefix = "/api/v1/visuals"

// visMaxRequestBytes caps one publish/revise request: the document limit plus
// the envelope that names the conversation it belongs to. The envelope's own
// fields are a uuid and a revision number, so 8 KiB of slack is generous, and
// reading any more than the cap is what makes the 413 answerable at all.
const visMaxRequestBytes = int64(visuals.MaxBytes) + 8<<10

// visTokenInText is a live agent credential in a body — ADR-0097 § 3 refuses
// such a body with a 400 rather than launder it through the redactor, which is
// ADR-0095's serve-side rule (orchestrator_sessions.go) with the visuals prefix
// beside the orchestrator's. The store re-runs the same check on the canonical
// text the column will hold (an escaped `\u0063ot_…` passes this one), so a
// route has two chances to answer 400 and no chance to answer 500.
var visTokenInText = regexp.MustCompile(`(cot|vis)_[A-Za-z0-9_-]{16,}`)

// VisualsGrant is what a visuals token resolves to: the one conversation it may
// write into, the project that conversation lives in, the turn whose lease its
// life is bounded by, and the person whose narrowed authority it carries. A
// grant names no organization and no roles because it holds neither (ADR-0097 §
// 2): the resolve answers these four facts and the routes act inside them.
type VisualsGrant struct {
	ProjectID      string
	ConversationID string
	TurnID         string
	OwnerUserID    string
}

// valid reports whether a resolver handed back a grant that can authorize
// anything. A missing turn is the interesting case: the token's life is the
// turn's lease, so a grant without one cannot be checked against a live turn
// and is treated as no grant at all.
func (g VisualsGrant) valid() bool {
	return g.ProjectID != "" && g.ConversationID != "" && g.TurnID != "" && g.OwnerUserID != ""
}

// VisualsTokens verifies a bearer token. Minting, storage and revocation are a
// later task (ADR-0097 § 2's credential bullet); the routes need only the
// verify half, so that is the whole dependency. An invalid, expired or revoked
// token answers ErrUnauthenticated; any other error is the resolver's own
// failure and answers 503, never a fake "your token is bad".
type VisualsTokens interface {
	Verify(ctx context.Context, raw string) (VisualsGrant, error)
}

type visualsGrantKey struct{}

// WithVisualsGrant returns a context carrying g.
func WithVisualsGrant(ctx context.Context, g VisualsGrant) context.Context {
	return context.WithValue(ctx, visualsGrantKey{}, g)
}

// VisualsGrantFrom returns the grant RequireVisuals stored. An incomplete grant
// is treated as absent, so a handler can never act on a half-resolved token.
func VisualsGrantFrom(ctx context.Context) (VisualsGrant, bool) {
	g, ok := ctx.Value(visualsGrantKey{}).(VisualsGrant)
	if !ok || !g.valid() {
		return VisualsGrant{}, false
	}
	return g, true
}

// --- the storage seam ----------------------------------------------------

// VisualDoc is a visual document: its identity, the head pointer and its stale
// flag, and the title/lens the head body was parsed to. The routes never serve ProjectID (a
// document's project is not a fact a reader needs, and naming it in a body
// would make an id lookup look like a cross-project read).
type VisualDoc struct {
	ID             string
	ProjectID      string
	ConversationID string
	Title          string
	Lens           string
	HeadRevision   int
	HeadStale      bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// VisualRevision is one immutable body at one revision, the turn that published
// it, and the staleness answer a reader was shown last time it was checked.
type VisualRevision struct {
	Revision  int
	Body      json.RawMessage
	Stale     bool
	TurnID    string
	CreatedAt time.Time
}

// VisualScope is what a document row says about itself: the project and the
// conversation it belongs to. It is the only thing the routes read from the row
// before deciding whether to read the body at all, which is what lets a refusal
// be a refusal that never touched another tenant's bytes.
type VisualScope struct {
	ProjectID      string
	ConversationID string
}

// VisualRevisionSummary is one revision of one document without its body: the
// number, the cached staleness answer, and when it landed. It is what the read
// route's `revisions[]` is drawn from — a revision switcher needs the history,
// not one body, and it must not pay a round trip per revision for it.
type VisualRevisionSummary struct {
	Revision  int
	Stale     bool
	CreatedAt time.Time
}

// VisualConflict is the compare-and-swap miss (ADR-0097 § 2's 409): an
// ErrVisualConflict that also says which head the caller lost against, because
// an agent that has to rebase has to know what to rebase onto.
type VisualConflict struct {
	DocumentID   string
	HeadRevision int
}

func (e *VisualConflict) Error() string {
	return fmt.Sprintf("api: visual %s head is %d, not the base the caller read: %s",
		e.DocumentID, e.HeadRevision, ErrVisualConflict)
}

// Is lets a *VisualConflict answer for the sentinel. A store that reports the
// miss with this rich shape and one that reports it with the bare
// ErrVisualConflict are the same 409 — fail() has a case for each — and the rich
// shape is the one worth reporting because it names the head the caller lost
// against and saves the route a re-read.
func (e *VisualConflict) Is(target error) bool { return target == ErrVisualConflict }

// The errors the store seam speaks. Every one of them has exactly one HTTP
// answer in this file, so a wiring adapter has one mapping table to write:
// postgres.ErrNotFound → ErrVisualNotFound, postgres.ErrVisualConflict (plus the
// head row it returns) → &VisualConflict{…}, postgres.ErrVisualLensMismatch →
// ErrVisualLensMismatch, postgres.ErrVisualCarriesToken →
// ErrVisualCarriesToken, worker.ErrLeaseLost → ErrVisualLeaseLost.
var (
	// ErrVisualNotFound is the one answer for "no such document", "not your
	// document" and "no such turn": ADR-0097 Security wants a probe to learn
	// nothing, and those three differ only in what the prober just confirmed.
	ErrVisualNotFound = errors.New("api: no such visual document")
	// ErrVisualForbidden is the token reaching outside its own conversation.
	// It is a 403 precisely because the grant itself proved the caller knows
	// the conversation id; the ids it does not own answer 404.
	ErrVisualForbidden = errors.New("api: the visuals token may not reach this conversation")
	// ErrVisualLensMismatch is revise refusing to turn a graph into a tree:
	// a document keeps its lens (ADR-0097 § 2). It is the caller's 422 and never
	// a 500, because nothing on the server is broken — the body it sent is simply
	// not appendable to this document.
	ErrVisualLensMismatch = errors.New("api: a visual document keeps its lens")
	// ErrVisualConflict is the compare-and-swap miss; see VisualConflict.
	ErrVisualConflict = errors.New("api: visual base_revision is not the document's head")
	// ErrVisualCarriesToken is the store's backstop refusal after the serve-side
	// check was fooled by an escape. A body names paths and labels, never
	// credentials.
	ErrVisualCarriesToken = errors.New("api: visual body carries an API token")
	// ErrVisualLeaseLost is a write whose publishing turn no longer holds a
	// live lease: the token outlived its reason, so the answer is 401.
	ErrVisualLeaseLost = errors.New("api: the publishing turn no longer holds its lease")
	// ErrVisualUnavailable is the store being unable to decide (a datastore
	// outage). A refusal is the client's; this one is ours, so it is a 503.
	ErrVisualUnavailable = errors.New("api: the visual store could not answer")
)

// VisualsStore is the routes' whole storage need, stated with this package's
// types: internal/api never imports a driver (server.go's Readiness comment is
// the standing rule), so the postgres adapter over VisualStore
// (internal/store/postgres/visuals.go) implements this surface and maps those
// sentinels. The six methods mirror the store's five document reads and writes,
// with the two additions the HTTP contract needs and a row cannot know: the
// scope read that lets a route decide before it reads a body, and the revision
// list that answers a body read in one round trip.
type VisualsStore interface {
	// PublishVisual creates a document with revision 1 inside projectID,
	// published by turnID, and returns the head row plus the number of
	// replacements the handed-in redactor made. The store checks the triple
	// against its own rows (a forged conversation or project writes nothing)
	// and fences the write on the turn's live lease.
	PublishVisual(ctx context.Context, projectID, conversationID, turnID string, body []byte, redact func(string) (string, int)) (VisualDoc, int, error)
	// ReviseVisual appends baseRevision+1 to documentID. The grant's project and
	// conversation travel with the call and sit in the WHERE of the statement
	// that locks the document row, so a document the caller may not write is a
	// miss that locks nothing and reads no body (ADR-0097 Security: the scope is
	// checked in the same statement that reads the row). On a stale base it
	// returns the document as it now is — with the head the caller must rebase
	// on — and an error that is ErrVisualConflict; on a body whose lens differs
	// from the document's, ErrVisualLensMismatch.
	ReviseVisual(ctx context.Context, projectID, conversationID, documentID string, baseRevision int, turnID string, body []byte, redact func(string) (string, int)) (VisualDoc, int, error)
	// GetVisual reads one document and one revision (revision 0 means the head)
	// inside projectID. A document of another project, an unknown id and a
	// revision the history does not hold are the same ErrVisualNotFound.
	GetVisual(ctx context.Context, projectID, documentID string, revision int) (VisualDoc, VisualRevision, error)
	// ListRevisionSummaries reads one document's whole history, ascending, inside
	// projectID: the numbers a reader switches between, no bodies. A document of
	// another project and an unknown id are ErrVisualNotFound.
	ListRevisionSummaries(ctx context.Context, projectID, documentID string) ([]VisualRevisionSummary, error)
	// ListVisuals reads one conversation's documents, most recently active
	// first — the order of the chat's "Shows" rail. The store caps the answer at
	// the number the schema's maxItems states, so a long chat is truncated
	// rather than self-contradictory.
	ListVisuals(ctx context.Context, projectID, conversationID string) ([]VisualDoc, error)
	// ScopeOfVisual reads only what a document row says about itself. It
	// authorizes nobody: the caller must then prove the reader may see that
	// conversation, which is why this returns ids and never a body.
	ScopeOfVisual(ctx context.Context, documentID string) (VisualScope, error)
}

// VisualsConversations is what the visuals routes need from the conversation
// surface: the caller-checked read that answers "is this caller a member of this
// thread's project", and the denial row a refusal leaves (ADR-0014 § 3). It is a
// subset of ConversationStore rather than the whole store because a visual read
// authorizes nothing else: handing these routes the ability to cancel a turn, or
// to answer a permission prompt, would be exactly the widening ADR-0097 § 2 is
// written against. serve passes the same object it hands RegisterConversations.
type VisualsConversations interface {
	// GetConversation returns the thread with its project id, or
	// ErrConversationNotFound for a thread this caller may not see — which these
	// routes answer as a 404, so a probe cannot tell a private thread from a
	// missing one.
	GetConversation(ctx context.Context, c Caller, conversationID string) (ConversationView, error)
	// RecordDenied writes the outcome='denied' row a refused access leaves.
	RecordDenied(ctx context.Context, c Caller, conversationID, action string) error
}

// VisualsDeps is what RegisterVisuals needs. Minting and revoking a token are
// deliberately absent (a later task); so is the staleness recomputation, which
// needs a turn's changed-path manifest and belongs beside it
// (internal/store/postgres/visuals.go MarkStale): the routes serve the stored
// flag, and a read never recomputes it.
type VisualsDeps struct {
	// Store is the document store. Without it there is nothing to mount, and
	// RegisterVisuals says so on the log instead of mounting routes that cannot
	// answer.
	Store VisualsStore
	// Tokens verifies the bearer credential. With no verifier the routes exist
	// and every request is 401, which is ADR-0097's fail-closed rule.
	Tokens VisualsTokens
	// Conversations is the caller-checked conversation read the browser routes
	// authorize with, and the denial row both surfaces write: one object for
	// both, because the membership rule and the audit rule are the conversations
	// surface's already (ADR-0014 § 3).
	Conversations VisualsConversations
	// Redactor supplies the scrubber for ONE write, resolved from the conversation
	// the request names: the plaintext values its turns were handed, read out of
	// the materialization ledger and decrypted through the same keyring path the
	// worker materializes with (spec 05, ADR-0097 § 3).
	//
	// It is a provider rather than a hook for three reasons the static shape could
	// not answer: the request is what says which conversation is publishing, the
	// value set may take a decrypt per write, and a scan that cannot be built must
	// fail the write rather than report an innocent nil. The returned `wipe` clears
	// the plaintext the closure holds and always runs before the handler returns.
	//
	// A returned error is answered 503 `redaction_unavailable` and stores nothing:
	// an unscanned body is never written. A nil `redact` with no error means the
	// conversation provably holds no secret values, which the store reports as
	// redaction_count 0. A nil provider is the deployment-wide "this replica scans
	// nothing" and is only honest where no conversation is ever handed a secret.
	Redactor func(ctx context.Context, projectID, conversationID string) (redact func(string) (string, int), wipe func(), err error)
}

// visSecretScan resolves one write's scrubber. A missing provider is the
// deployment's answer, not this request's, so it yields the store's "nothing to
// scrub" hook; a provider error is the caller's to report, and nothing about the
// request has been stored by then.
func (h *visualsHandlers) visSecretScan(ctx context.Context, grant VisualsGrant) (func(string) (string, int), func(), error) {
	if h.deps.Redactor == nil {
		return nil, func() {}, nil
	}
	redact, wipe, err := h.deps.Redactor(ctx, grant.ProjectID, grant.ConversationID)
	if err != nil {
		return nil, nil, err
	}
	if wipe == nil {
		wipe = func() {}
	}
	return redact, wipe, nil
}

// RegisterVisuals mounts the ADR-0097 § 2 routes on s. serve's one line is
//
//	api.RegisterVisuals(handler, api.VisualsDeps{Store: visualStore, Tokens: visualsTokens,
//		Conversations: apiConversations, Redactor: secretValues.Redactor})
//
// beside the other Register* calls, and it is the only call the surface needs:
// the prefix guard, the browser reads and the agent tools are all installed here.
// `Store` is a mechanical adapter over *postgres.VisualStore (the API package
// imports no driver, so this package states its own view types): five methods,
// the scope read `SELECT project_id, conversation_id FROM visual_documents WHERE
// id = $1`, and the sentinel mapping this file's error block names. `Tokens` is
// the mint task's verify half; until it exists, pass nil and every tool request
// answers 401, which is ADR-0097's fail-closed rule rather than a broken build.
func RegisterVisuals(s *Server, d VisualsDeps) {
	if d.Store == nil {
		s.logger.Info("visuals routes not mounted: no store")
		return
	}
	h := &visualsHandlers{deps: d, srv: s}

	// The browser's rail: the conversation's documents, head-summary each. The
	// thread names its own project, so the thread's membership is the
	// authorization (the rule of every other conversation route).
	s.HandleAuthed("GET /api/v1/conversations/{conversationId}/visuals",
		http.HandlerFunc(h.browserList))

	// One body read, two doors. The browser gets here on its session cookie
	// (RequireAuth, membership) and the agent on its token (RequireVisuals, own
	// conversation only); the credential in the request picks the door, so a
	// cookie never reaches the token rules and a token never reaches the browser
	// rules. HandleAuthed cannot be used for this one pattern because a
	// bearer-only request must not be 401'd before the handler sees it — the
	// CSRF-free GET chain (RequireAuth) is installed by hand for exactly that
	// reason. It goes through the same prefix guard the bearer mounts do: this is
	// the one route that accepts a visuals token, so it is the one mount a scope
	// review has to cover.
	tokenGet := RequireVisuals(func() VisualsTokens { return d.Tokens })(http.HandlerFunc(h.tokenGet))
	cookieGet := RequireAuth(s.auth)(http.HandlerFunc(h.browserGet))
	s.HandleVisualsDual("GET /api/v1/visuals/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := bearerToken(r); ok {
			tokenGet.ServeHTTP(w, r)
			return
		}
		cookieGet.ServeHTTP(w, r)
	}))

	// The agent's tools: write into your own chat's rail, read what it holds.
	s.HandleVisuals(func() VisualsTokens { return d.Tokens }, "POST /api/v1/visuals/publish",
		http.HandlerFunc(h.publish))
	s.HandleVisuals(func() VisualsTokens { return d.Tokens }, "POST /api/v1/visuals/{id}/revise",
		http.HandlerFunc(h.revise))
	s.HandleVisuals(func() VisualsTokens { return d.Tokens }, "GET /api/v1/visuals",
		http.HandlerFunc(h.tokenList))
}

// HandleVisuals registers one bearer-authenticated visuals route: the guard runs
// in front of the handler, and registering a visuals route outside the prefix is
// a programming error that panics at startup, because a credential that is
// accepted at an unplanned path is a scope nobody reviewed (the same rule
// HandleOrchestrator enforces).
func (s *Server) HandleVisuals(tokens func() VisualsTokens, pattern string, handler http.Handler) {
	visGuardedPath(pattern)
	s.Handle(pattern, RequireVisuals(tokens)(handler))
}

// HandleVisualsDual mounts the one visuals route that answers on either
// credential — it wraps nothing, because the handler chooses its own chain from
// the header in hand — but it enforces the same mount discipline
// HandleVisuals does. A route that accepts a visuals token is exactly the route
// the prefix guard exists for, whatever else authenticates it.
func (s *Server) HandleVisualsDual(pattern string, handler http.Handler) {
	visGuardedPath(pattern)
	s.Handle(pattern, handler)
}

// visGuardedPath returns the path of a visuals pattern and refuses to mount one
// outside the prefix.
func visGuardedPath(pattern string) string {
	path := pattern
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		path = strings.TrimSpace(pattern[i+1:])
	}
	if path != VisualsRoutePrefix && !strings.HasPrefix(path, VisualsRoutePrefix+"/") {
		panic("api: visuals route outside " + VisualsRoutePrefix + ": " + pattern)
	}
	return path
}

// RequireVisuals authenticates `Authorization: Bearer <token>` as a visuals
// grant. A request carrying a session cookie but no bearer token is refused:
// like the orchestrator surface, this one never runs on a browser session, and
// the narrowed principal it stores has no organization, no roles and no CSRF
// token, because nothing here can drive a browser route.
func RequireVisuals(tokens func() VisualsTokens) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var verifier VisualsTokens
			if tokens != nil {
				verifier = tokens()
			}
			raw, ok := bearerToken(r)
			if verifier == nil || !ok {
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"A visuals token is required (Authorization: Bearer).")
				return
			}
			grant, err := verifier.Verify(r.Context(), raw)
			switch {
			case errors.Is(err, ErrUnauthenticated):
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"The visuals token is not valid.")
				return
			case err != nil:
				WriteProblem(w, http.StatusServiceUnavailable, "Authentication Unavailable",
					"The server could not verify the visuals token. Try again shortly.")
				return
			case !grant.valid():
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"The visuals token is not valid.")
				return
			}
			ctx := WithVisualsGrant(WithPrincipal(r.Context(), &Principal{UserID: grant.OwnerUserID}), grant)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// --- handlers -------------------------------------------------------------

type visualsHandlers struct {
	deps VisualsDeps
	srv  *Server
}

// visDocView is the document as a reader sees it: the identity, the head
// pointer and the facts the rail is drawn from. Never a body, never a
// project id.
type visDocView struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Lens         string    `json:"lens"`
	HeadRevision int       `json:"head_revision"`
	HeadStale    bool      `json:"head_stale"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// visRevisionView is one revision with its body: the body a reader renders, the
// staleness answer it was given, and the turn that wrote it — which is what
// makes a claim attributable (ADR-0097 Consequences).
type visRevisionView struct {
	Revision  int             `json:"revision"`
	Body      json.RawMessage `json:"body"`
	Stale     bool            `json:"stale"`
	CreatedAt time.Time       `json:"created_at"`
	TurnID    string          `json:"turn_id"`
}

// visRevisionSummaryView is one member of the read's `revisions[]`: the number a
// reader switches to, when it landed, and the staleness answer it carries.
// No body: the list is the switcher, `revision` is the body.
type visRevisionSummaryView struct {
	Revision  int       `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	Stale     bool      `json:"stale"`
}

// visReadResponse is the body read's whole answer: which document, which
// revision of it, and the history a reader can switch to without a second round
// trip (ADR-0097 § 2's browser read and its revision list, Consequences' promise
// to the V2 switcher). `revisions` is every revision of the document, ascending,
// whatever revision the read itself returned.
type visReadResponse struct {
	Document  visDocView               `json:"document"`
	Revision  visRevisionView          `json:"revision"`
	Revisions []visRevisionSummaryView `json:"revisions"`
}

// visListResponse is the rail. `visuals` is `[]`, never null, so the UI never
// has to distinguish an empty chat from a failed read.
type visListResponse struct {
	Visuals []visDocView `json:"visuals"`
}

// visWriteResponse is a successful publish or revise: the document as it now
// stands and the revision number the write landed at. The agent is told the
// number it must base its next revise on, which is the whole point of the
// compare-and-swap.
type visWriteResponse struct {
	Document visDocView `json:"document"`
	Revision int        `json:"revision"`
}

func visDocViewOf(doc VisualDoc) visDocView {
	return visDocView{
		ID: doc.ID, Title: doc.Title, Lens: doc.Lens,
		HeadRevision: doc.HeadRevision, HeadStale: doc.HeadStale, UpdatedAt: doc.UpdatedAt,
	}
}

// visRequest is one agent write's envelope as the routes see it: the destination
// or the base the caller named, and the document inside it as the raw bytes that
// must be stored. The validator, the redactor and the column all see exactly
// these bytes, which is why the body is never re-marshalled on the way in.
type visRequest struct {
	conversationID string
	body           json.RawMessage
	baseRevision   int
}

// visPublishEnvelope is publish's body, closed: a `base_revision` here is not
// ignored, it is refused, because a publish that thought it was revising
// something would create the document the caller meant to append to.
type visPublishEnvelope struct {
	ConversationID string          `json:"conversation_id"`
	Body           json.RawMessage `json:"body"`
}

// visReviseEnvelope is revise's body, closed for the same reason. BaseRevision is
// a pointer so "absent" is a fact the route can report rather than a 0 it has to
// guess about.
type visReviseEnvelope struct {
	BaseRevision *int            `json:"base_revision"`
	Body         json.RawMessage `json:"body"`
}

// publish is POST /api/v1/visuals/publish: create a document and revision 1 in
// the token's own conversation. A document's title and lens are read out of the
// body by the store, so the envelope names nothing but the destination.
func (h *visualsHandlers) publish(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.grant(w, r)
	if !ok {
		return
	}
	var in visPublishEnvelope
	if !h.readEnvelope(w, r, &in) {
		return
	}
	req := visRequest{conversationID: strings.TrimSpace(in.ConversationID), body: json.RawMessage(in.Body)}
	// The destination is required before it can be refused: a publish that names
	// no conversation is a malformed call, not an attempt to reach another chat,
	// and the 422 that says so is more useful to an agent than a 403.
	if req.conversationID == "" {
		visInvalid(w, []visuals.Problem{{Path: "/conversation_id", Message: "required"}})
		return
	}
	// The token's conversation is the only destination it can address. A
	// different id is a scope refusal (403 + the audit row), not a 422: nothing
	// is wrong with the body, the caller is simply not allowed to write there.
	if req.conversationID != grant.ConversationID {
		h.denied(r, grant, "visuals.publish", "the token may only publish into its own conversation")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"A visuals token may only publish into its own conversation.")
		return
	}
	if !h.acceptedBody(w, r, req.body, "visuals.publish", grant) {
		return
	}
	// The scan is built after the gates and before the write: a body the size cap
	// or the validator refuses never costs a decrypt, and a body that reaches the
	// column has been through the conversation's value set.
	redact, wipe, err := h.visSecretScan(r.Context(), grant)
	if err != nil {
		h.log(r).WarnContext(r.Context(), "visuals publish refused: the secret scan could not be built",
			slog.String("action", "visuals.publish"),
			slog.String("conversation_id", grant.ConversationID),
			slog.String("request_id", RequestIDFrom(r)), slog.String("error", err.Error()))
		visRedactionUnavailable(w)
		return
	}
	defer wipe()
	doc, _, err := h.deps.Store.PublishVisual(r.Context(), grant.ProjectID, grant.ConversationID,
		grant.TurnID, req.body, redact)
	if err != nil {
		h.fail(w, r, grant, "visuals.publish", err)
		return
	}
	WriteJSON(w, http.StatusCreated, visWriteResponse{Document: visDocViewOf(doc), Revision: doc.HeadRevision})
}

// revise is POST /api/v1/visuals/{id}/revise: append base_revision+1, never
// overwrite. The scope check runs before the document is parsed, because a
// caller who may not write this document has no business learning what the
// validator thought of its body.
func (h *visualsHandlers) revise(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.grant(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		h.notFound(w, r, grant, "visuals.revise", id)
		return
	}
	scope, err := h.deps.Store.ScopeOfVisual(r.Context(), id)
	if err != nil {
		h.fail(w, r, grant, "visuals.revise", err)
		return
	}
	if scope.ProjectID != grant.ProjectID {
		// Another project's document: the 404 that hides existence (ADR-0097
		// Security), audited against the TOKEN's project so a probe cannot
		// write into the project it is probing.
		h.denied(r, grant, "visuals.revise", "the document belongs to another project")
		h.writeNotFound(w)
		return
	}
	if scope.ConversationID != grant.ConversationID {
		h.denied(r, grant, "visuals.revise", "the document belongs to another conversation")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"A visuals token may only revise a document of its own conversation.")
		return
	}
	var in visReviseEnvelope
	if !h.readEnvelope(w, r, &in) {
		return
	}
	req := visRequest{body: json.RawMessage(in.Body), baseRevision: derefInt(in.BaseRevision)}
	if req.baseRevision < 1 {
		// Required (ADR-0097 § 2): a revise that does not say what it is against
		// is a blind overwrite wearing a compare-and-swap's clothes.
		visInvalid(w, []visuals.Problem{{Path: "/base_revision", Message: "required, and at least 1"}})
		return
	}
	if !h.acceptedBody(w, r, req.body, "visuals.revise", grant) {
		return
	}
	redact, wipe, err := h.visSecretScan(r.Context(), grant)
	if err != nil {
		h.log(r).WarnContext(r.Context(), "visuals revise refused: the secret scan could not be built",
			slog.String("action", "visuals.revise"),
			slog.String("conversation_id", grant.ConversationID),
			slog.String("request_id", RequestIDFrom(r)), slog.String("error", err.Error()))
		visRedactionUnavailable(w)
		return
	}
	defer wipe()
	// The grant's project and conversation go into the call, not just the id: the
	// store scopes the statement that locks the document row by them, so the
	// route's own scope check above is what chooses the answer (403 or 404) and
	// writes the audit row, while the store's WHERE is what guarantees nothing is
	// read or written outside the grant.
	doc, _, err := h.deps.Store.ReviseVisual(r.Context(), grant.ProjectID, grant.ConversationID, id,
		req.baseRevision, grant.TurnID, req.body, redact)
	if err != nil {
		h.fail(w, r, grant, "visuals.revise", err)
		return
	}
	WriteJSON(w, http.StatusOK, visWriteResponse{Document: visDocViewOf(doc), Revision: doc.HeadRevision})
}

// tokenGet is GET /api/v1/visuals/{id} for a token: the document's body at the
// head, or at ?revision=N. The scope rule is the revise rule — a token reads the
// documents of its own conversation and 404s on anybody else's project.
func (h *visualsHandlers) tokenGet(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.grant(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		h.notFound(w, r, grant, "visuals.get", id)
		return
	}
	revision, ok := visRevisionQuery(w, r)
	if !ok {
		return
	}
	scope, err := h.deps.Store.ScopeOfVisual(r.Context(), id)
	if err != nil {
		h.fail(w, r, grant, "visuals.get", err)
		return
	}
	if scope.ProjectID != grant.ProjectID {
		h.denied(r, grant, "visuals.get", "the document belongs to another project")
		h.writeNotFound(w)
		return
	}
	if scope.ConversationID != grant.ConversationID {
		h.denied(r, grant, "visuals.get", "the document belongs to another conversation")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"A visuals token may only read a document of its own conversation.")
		return
	}
	h.serveRevision(w, r, grant, "visuals.get", grant.ProjectID, id, revision)
}

// tokenList is GET /api/v1/visuals: the head summaries of the token's own
// conversation, which is the same list the browser's rail shows.
func (h *visualsHandlers) tokenList(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.grant(w, r)
	if !ok {
		return
	}
	h.serveList(w, r, grant, "visuals.list", grant.ProjectID, grant.ConversationID)
}

// browserList is GET /api/v1/conversations/{conversationId}/visuals: the caller's
// rail. A caller outside the thread's project gets the 404 every conversation
// read gives, with the denial row that makes the attempt visible to that project.
func (h *visualsHandlers) browserList(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	conversationID := r.PathValue("conversationId")
	if !validUUID(conversationID) {
		visInvalid(w, []visuals.Problem{{Path: "/conversationId", Message: "must be a uuid"}})
		return
	}
	projectID, ok := h.memberOf(w, r, c, conversationID, "visuals.list")
	if !ok {
		return
	}
	h.serveList(w, r, h.grantForCaller(c), "visuals.list", projectID, conversationID)
}

// browserGet is GET /api/v1/visuals/{id}?revision=N: one body, authorized through
// the document's own conversation — the row says which one, the conversation read
// says whether the caller may see it, and only then is the body read, inside the
// project that read just named.
func (h *visualsHandlers) browserGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		visInvalid(w, []visuals.Problem{{Path: "/id", Message: "must be a uuid"}})
		return
	}
	revision, ok := visRevisionQuery(w, r)
	if !ok {
		return
	}
	scope, err := h.deps.Store.ScopeOfVisual(r.Context(), id)
	if err != nil {
		h.apiFail(w, r, c, "visuals.get", err)
		return
	}
	projectID, ok := h.memberOf(w, r, c, scope.ConversationID, "visuals.get")
	if !ok {
		return
	}
	if projectID != scope.ProjectID {
		// The document row and the conversation row disagree about the project
		// the caller may see. There is no answer that is not a 404: serving the
		// body would trust whichever one is wrong.
		h.deniedCaller(r, c, scope.ConversationID, "visuals.get", "document and conversation disagree about their project")
		h.writeNotFound(w)
		return
	}
	h.serveRevision(w, r, h.grantForCaller(c), "visuals.get", projectID, id, revision)
}

// --- the reads both doors share -------------------------------------------

func (h *visualsHandlers) serveList(w http.ResponseWriter, r *http.Request, grant VisualsGrant,
	action, projectID, conversationID string) {
	docs, err := h.deps.Store.ListVisuals(r.Context(), projectID, conversationID)
	if err != nil {
		h.fail(w, r, grant, action, err)
		return
	}
	out := visListResponse{Visuals: make([]visDocView, 0, len(docs))}
	for _, d := range docs {
		out.Visuals = append(out.Visuals, visDocViewOf(d))
	}
	h.noStore(w)
	WriteJSON(w, http.StatusOK, out)
}

func (h *visualsHandlers) serveRevision(w http.ResponseWriter, r *http.Request, grant VisualsGrant,
	action, projectID, id string, revision int) {
	doc, rev, err := h.deps.Store.GetVisual(r.Context(), projectID, id, revision)
	if err != nil {
		h.fail(w, r, grant, action, err)
		return
	}
	body := rev.Body
	if len(bytes.TrimSpace(body)) == 0 {
		// A revision row always carries a body; an empty one is the store's
		// problem, and the honest answer to a reader is that the document is
		// not there — never a `body: null` the renderer would have to guess at.
		h.fail(w, r, grant, action, ErrVisualNotFound)
		return
	}
	summaries, err := h.deps.Store.ListRevisionSummaries(r.Context(), projectID, id)
	if err != nil {
		// The history is part of the answer, not an enrichment of it: a read that
		// could not fetch it says so rather than showing a switcher with holes.
		h.fail(w, r, grant, action, err)
		return
	}
	slices.SortFunc(summaries, func(a, b VisualRevisionSummary) int {
		return a.Revision - b.Revision
	})
	out := visReadResponse{
		Document: visDocViewOf(doc),
		Revision: visRevisionView{
			Revision: rev.Revision, Body: json.RawMessage(body), Stale: rev.Stale,
			CreatedAt: rev.CreatedAt, TurnID: rev.TurnID,
		},
		Revisions: make([]visRevisionSummaryView, 0, len(summaries)),
	}
	for _, s := range summaries {
		out.Revisions = append(out.Revisions, visRevisionSummaryView{
			Revision: s.Revision, CreatedAt: s.CreatedAt, Stale: s.Stale,
		})
	}
	h.noStore(w)
	WriteJSON(w, http.StatusOK, out)
}

// --- the writes' shared gates ---------------------------------------------

// readEnvelope reads one agent write under this surface's own cap and decodes it
// strictly: an unknown member is refused rather than ignored, because a field the
// route does not read is a field the caller thinks it sent. The cap is the
// document's plus the envelope's slack, so an oversized request is answered 413
// before the body inside it is parsed at all.
func (h *visualsHandlers) readEnvelope(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := visReadCapped(r.Body, visMaxRequestBytes)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			visTooLarge(w)
			return false
		}
		visBadBody(w)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		visBadBody(w)
		return false
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		visBadBody(w)
		return false
	}
	return true
}

// acceptedBody runs the three gates every document passes before anything is
// stored: the size cap (413, before the validator), the credential refusal
// (400), and the schema (422 with the validator's pointers). It reports whether
// the body may proceed.
func (h *visualsHandlers) acceptedBody(w http.ResponseWriter, r *http.Request,
	body []byte, action string, grant VisualsGrant) bool {
	if int64(len(body)) > visuals.MaxBytes {
		// 413 before parsing, so an oversized body never costs a validation
		// pass, and the answer names the limit rather than the document.
		visTooLarge(w)
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		visInvalid(w, []visuals.Problem{{Path: "/body", Message: "required: a visual-doc/v1 object"}})
		return false
	}
	if visTokenInText.Match(body) {
		// The refusal names the shape and never echoes it: what was refused is
		// a credential, and a response that repeats it would put it in the
		// caller's transcript.
		visCarriesToken(w)
		return false
	}
	if _, problems := visuals.Parse(body); len(problems) > 0 {
		h.log(r).WarnContext(r.Context(), "visual document refused",
			slog.String("action", action),
			slog.Int("problems", len(problems)),
			slog.String("conversation_id", grant.ConversationID),
			slog.String("request_id", RequestIDFrom(r)))
		visInvalid(w, problems)
		return false
	}
	return true
}

// --- failure mapping -------------------------------------------------------

// fail maps a store error onto this surface's answers. The grant is what names
// the audit target: a bearer refusal is always attributed to the token's own
// conversation, never to the one it reached for.
func (h *visualsHandlers) fail(w http.ResponseWriter, r *http.Request, grant VisualsGrant, action string, err error) {
	var conflict *VisualConflict
	if errors.As(err, &conflict) {
		head := conflict.HeadRevision
		if head < 1 {
			// A store that reports the miss without the head still gets a 409
			// with one, because the caller cannot rebase without it.
			head = h.currentHead(r.Context(), grant, conflict.DocumentID)
		}
		visConflictProblem(w, head)
		return
	}
	switch {
	case errors.Is(err, ErrVisualCarriesToken):
		visCarriesToken(w)
	case errors.Is(err, ErrVisualLeaseLost):
		// The token outlived its turn's lease. Nothing about the request was
		// wrong, and nothing about it is right either: the authority is gone.
		WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
			"The turn this token belongs to no longer holds its lease.")
	case errors.Is(err, ErrVisualForbidden):
		h.denied(r, grant, action, "the store refused the write's scope")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"A visuals token may only write inside its own conversation.")
	case errors.Is(err, ErrVisualUnavailable):
		h.serverError(r, action, err)
		WriteProblem(w, http.StatusServiceUnavailable, "Service Unavailable",
			"The visual store could not answer. Try again shortly.")
	case errors.Is(err, ErrVisualLensMismatch):
		// A body the schema accepts and this document will not: the answer is the
		// rule, and the document it was refused against stands unchanged.
		visLensProblem(w)
	case errors.Is(err, ErrVisualConflict):
		// The same 409 as the rich shape's, for the store that reports the miss
		// with the bare sentinel and no head (internal/store/postgres/visuals.go
		// does): the head is re-read from the id this request carries, so a loser
		// is never sent away with a 500 or with a 409 that names no number.
		visConflictProblem(w, h.currentHead(r.Context(), grant, r.PathValue("id")))
	case errors.Is(err, ErrVisualNotFound):
		// A miss on the bearer surface is audited like the malformed-id refusal it
		// is indistinguishable from, and answered identically.
		h.denied(r, grant, action, "no document of that id inside the token's project")
		h.writeNotFound(w)
	default:
		h.serverError(r, action, err)
		WriteProblem(w, http.StatusInternalServerError, "Internal Server Error",
			"The server could not complete the request. Use the request id when reporting it.")
	}
}

// apiFail is fail's browser twin: the caller is a person with a session, and a
// store refusal that is about scope is that person's 404 with its denial row.
func (h *visualsHandlers) apiFail(w http.ResponseWriter, r *http.Request, c Caller, action string, err error) {
	switch {
	case errors.Is(err, ErrVisualNotFound):
		h.writeNotFound(w)
	case errors.Is(err, ErrVisualUnavailable):
		h.log(r).ErrorContext(r.Context(), "visual store could not answer",
			slog.String("action", action), slog.Any("error", err),
			slog.String("request_id", RequestIDFrom(r)))
		WriteProblem(w, http.StatusServiceUnavailable, "Service Unavailable",
			"The visual store could not answer. Try again shortly.")
	default:
		h.log(r).ErrorContext(r.Context(), "visual read failed",
			slog.String("action", action), slog.Any("error", err),
			slog.String("request_id", RequestIDFrom(r)))
		WriteProblem(w, http.StatusInternalServerError, "Internal Server Error",
			"The server could not complete the request. Use the request id when reporting it.")
	}
}

// currentHead re-reads the head after a store that reported a conflict without
// one. A document that cannot be read in that moment gets revision 0 rather than
// a made-up number: the caller's next read will tell it what happened.
func (h *visualsHandlers) currentHead(ctx context.Context, grant VisualsGrant, documentID string) int {
	if documentID == "" {
		return 0
	}
	if doc, _, err := h.deps.Store.GetVisual(ctx, grant.ProjectID, documentID, 0); err == nil {
		return doc.HeadRevision
	}
	return 0
}

// --- the helpers the handlers reach for ------------------------------------

func (h *visualsHandlers) grant(w http.ResponseWriter, r *http.Request) (VisualsGrant, bool) {
	grant, ok := VisualsGrantFrom(r.Context())
	if !ok {
		// Only reachable if a visuals handler were mounted without RequireVisuals
		// (the guard is what MountVisuals installs); the answer is 401 either
		// way, and never a panic that would print a stack full of nothing.
		WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
			"A visuals token is required (Authorization: Bearer).")
		return VisualsGrant{}, false
	}
	return grant, true
}

// grantForCaller is what the browser paths pass to the shared read helpers: a
// person's session has no turn and no grant, and the helpers need only the
// identity they audit with.
func (h *visualsHandlers) grantForCaller(c Caller) VisualsGrant {
	return VisualsGrant{OwnerUserID: c.UserID}
}

func (h *visualsHandlers) caller(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	p, ok := PrincipalFrom(r.Context())
	if !ok || p.UserID == "" {
		WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
			"A valid session is required. Sign in at /auth/login.")
		return Caller{}, false
	}
	return Caller{UserID: p.UserID, OrganizationID: p.OrganizationID, IsOrgAdmin: p.IsOrgAdmin}, true
}

// memberOf is the browser door's authorization: the thread's own project
// membership, asked of the same caller-checked read the conversation route uses.
// Anything the caller may not see is the 404 that hides existence, audited
// against the thread (ADR-0014 § 3).
func (h *visualsHandlers) memberOf(w http.ResponseWriter, r *http.Request, c Caller,
	conversationID, action string) (string, bool) {
	if h.deps.Conversations == nil {
		// No conversation read means no way to authorize the read at all. The
		// routes would rather 404 than serve a body they could not scope.
		h.log(r).ErrorContext(r.Context(), "visuals routes mounted without a conversation store",
			slog.String("action", action), slog.String("request_id", RequestIDFrom(r)))
		h.writeNotFound(w)
		return "", false
	}
	view, err := h.deps.Conversations.GetConversation(r.Context(), c, conversationID)
	if err != nil {
		if errors.Is(err, ErrConversationNotFound) || errors.Is(err, ErrConversationForbidden) {
			h.deniedCaller(r, c, conversationID, action, "the caller is not a member of the thread's project")
			h.writeNotFound(w)
			return "", false
		}
		h.log(r).ErrorContext(r.Context(), "conversation membership read failed",
			slog.String("action", action),
			slog.String("conversation_id", conversationID),
			slog.Any("error", err),
			slog.String("request_id", RequestIDFrom(r)))
		WriteProblem(w, http.StatusInternalServerError, "Internal Server Error",
			"The server could not complete the request. Use the request id when reporting it.")
		return "", false
	}
	return view.ProjectID, true
}

// denied writes the ADR-0014 § 3 row for a bearer refusal. The target is always
// the token's own conversation — a probe may not leave a row inside the thing it
// probed — and a failure to record is logged and never changes the answer.
func (h *visualsHandlers) denied(r *http.Request, grant VisualsGrant, action, reason string) {
	h.auditDenied(r, Caller{UserID: grant.OwnerUserID}, grant.ConversationID, action, reason)
}

func (h *visualsHandlers) deniedCaller(r *http.Request, c Caller, conversationID, action, reason string) {
	h.auditDenied(r, c, conversationID, action, reason)
}

func (h *visualsHandlers) auditDenied(r *http.Request, c Caller, conversationID, action, reason string) {
	if conversationID == "" || h.deps.Conversations == nil {
		return
	}
	if err := h.deps.Conversations.RecordDenied(r.Context(), c, conversationID, action); err != nil {
		h.log(r).ErrorContext(r.Context(), "could not write audit denial",
			slog.String("action", action),
			slog.String("conversation_id", conversationID),
			slog.String("request_id", RequestIDFrom(r)),
			slog.Any("error", err))
		return
	}
	h.log(r).WarnContext(r.Context(), "visual access denied",
		slog.String("action", action),
		slog.String("user_id", c.UserID),
		slog.String("conversation_id", conversationID),
		slog.String("reason", reason),
		slog.String("request_id", RequestIDFrom(r)))
}

// notFound is the 404 for a malformed id on the bearer surface: audited, with a
// body byte-identical to the one a real miss answers, so the route cannot be
// used to tell an id from a typo.
func (h *visualsHandlers) notFound(w http.ResponseWriter, r *http.Request, grant VisualsGrant, action, id string) {
	h.denied(r, grant, action, "malformed document id")
	h.writeNotFound(w)
}

func (h *visualsHandlers) writeNotFound(w http.ResponseWriter) {
	WriteProblem(w, http.StatusNotFound, "Not Found", "No such visual document.")
}

func (h *visualsHandlers) noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

func (h *visualsHandlers) serverError(r *http.Request, action string, err error) {
	// A store error is safe to log because the sentinels and the validator's
	// messages name rules and pointers, never the text they refused: the one
	// thing that could carry body text here is a store that was handed the body
	// and echoed it back, which internal/store/postgres/visuals.go does not do.
	h.log(r).ErrorContext(r.Context(), "visual store failure",
		slog.String("action", action),
		slog.String("request_id", RequestIDFrom(r)),
		slog.Any("error", err))
}

func (h *visualsHandlers) log(r *http.Request) *slog.Logger {
	if h.srv != nil {
		return h.srv.logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- problem writers -------------------------------------------------------

// visWriteProblem writes the problem+json of one stable code — the
// `https://communication.dev/errors/<code>` type the rest of this API uses —
// with any extra members the code promises (the 409's head revision, the 422's
// problem list).
func visWriteProblem(w http.ResponseWriter, status int, code, title, detail string, extra any) {
	m4WriteTypedProblemExtra(w, status, code, title, detail, extra)
}

// visInvalid answers 422 with the validator's own diagnostics: JSON pointers and
// the rule each one broke, capped by internal/visuals at 50. The validator names
// rules and never quotes the text at a pointer; the scrub below is the second
// net, not the only one — every member is still cleared of anything that reads
// as a live credential, because a pointer into a caller-chosen key name carries
// that key's text and the answer must be safe to log, journal and show.
func visInvalid(w http.ResponseWriter, problems []visuals.Problem) {
	if len(problems) == 0 {
		problems = []visuals.Problem{{Path: "", Message: "refused"}}
	}
	visWriteProblem(w, http.StatusUnprocessableEntity, "visual_document_invalid", "Validation Failed",
		fmt.Sprintf("The visual document was refused (%d problem%s).",
			len(problems), visPlural(len(problems) == 1)), struct {
			Code     string            `json:"code"`
			Problems []visuals.Problem `json:"problems"`
		}{Code: "visual_document_invalid", Problems: visSafeProblems(problems)})
}

// visSafeProblems returns the report with credential-shaped text replaced in both
// of its members. What a refusal may carry is the rule and the pointer; a key
// name is the caller's text, and a body that hid `cot_…` behind a `\u0063` escape
// reaches the pointer only in its decoded form.
func visSafeProblems(problems []visuals.Problem) []visuals.Problem {
	out := make([]visuals.Problem, 0, len(problems))
	for _, p := range problems {
		out = append(out, visuals.Problem{
			Path:    visTokenInText.ReplaceAllString(p.Path, "[REDACTED]"),
			Message: visTokenInText.ReplaceAllString(p.Message, "[REDACTED]"),
		})
	}
	return out
}

// visLensProblem refuses a revise whose body declares the other lens. The rule is
// ADR-0097 § 2's: a document keeps its lens, so a graph is never redrawn as a
// tree by an append.
func visLensProblem(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusUnprocessableEntity, "lens_change_refused", "Validation Failed",
		"A visual document keeps its lens; the revise body declares the other one.", struct {
			Code string `json:"code"`
		}{Code: "lens_change_refused"})
}

// visConflictProblem answers the compare-and-swap miss with the head the caller
// must rebase on, which is the only fact that turns a 409 into progress.
func visConflictProblem(w http.ResponseWriter, headRevision int) {
	visWriteProblem(w, http.StatusConflict, "base_revision_stale", "Base Revision Stale",
		"Another revision landed first; revise against the head now reported.",
		struct {
			Code         string `json:"code"`
			HeadRevision int    `json:"head_revision"`
		}{Code: "base_revision_stale", HeadRevision: headRevision})
}

// visRedactionUnavailable is the fail-closed answer of ADR-0097 § 3: the values
// this conversation holds could not be resolved, so the body cannot be proved
// clean, so nothing is written. It says which half broke without naming a secret,
// a slug or a path, and a retry is genuinely the next thing to try.
func visRedactionUnavailable(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusServiceUnavailable, "redaction_unavailable", "Service Unavailable",
		"The secrets this conversation holds could not be resolved, so the document was not stored. Try again.",
		struct {
			Code string `json:"code"`
		}{Code: "redaction_unavailable"})
}

// visCarriesToken refuses a body that names a live credential, without
// repeating it.
func visCarriesToken(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusBadRequest, "visual_body_carries_token", "Bad Request",
		"The document contains an API token (cot_… or vis_…); tokens are never drawn.", struct {
			Code string `json:"code"`
		}{Code: "visual_body_carries_token"})
}

// visTooLarge answers 413 with the document's own limit, not the request's,
// because the one a caller can act on is the size of its picture.
func visTooLarge(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusRequestEntityTooLarge, "visual_document_too_large", "Request Body Too Large",
		fmt.Sprintf("A visual document is at most %d bytes.", visuals.MaxBytes), struct {
			Code string `json:"code"`
			Max  int    `json:"max_bytes"`
		}{Code: "visual_document_too_large", Max: visuals.MaxBytes})
}

// visRevisionProblem refuses a ?revision that is not a revision number.
func visRevisionProblem(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusUnprocessableEntity, "invalid_revision", "Validation Failed",
		"revision must be a whole revision number of at least 1.", struct {
			Code string `json:"code"`
		}{Code: "invalid_revision"})
}

// visBadBody refuses a request that is not this endpoint's JSON envelope. The
// detail names the shape, never what arrived, and the answer carries the stable
// code every documented 400 of this surface promises: `VisualProblem` requires
// `code`, so a 400 without one violates the schema it is served under.
func visBadBody(w http.ResponseWriter) {
	visWriteProblem(w, http.StatusBadRequest, "visual_envelope_invalid", "Invalid Request Body",
		`The body must be a JSON object of the form {"conversation_id":…, "body":{…}} or {"base_revision":…, "body":{…}}.`,
		struct {
			Code string `json:"code"`
		}{Code: "visual_envelope_invalid"})
}

// visRevisionQuery reads ?revision=N: absent means the head, and anything that
// is not a positive integer is refused before a read rather than clamped to one.
func visRevisionQuery(w http.ResponseWriter, r *http.Request) (int, bool) {
	q := strings.TrimSpace(r.URL.Query().Get("revision"))
	if q == "" {
		return 0, true
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 1 {
		visRevisionProblem(w)
		return 0, false
	}
	return n, true
}

// visReadCapped reads at most cap+1 bytes so an oversized body is a fact about
// the request rather than a truncated document that parses.
func visReadCapped(body io.Reader, cap int64) ([]byte, error) {
	if body == nil {
		return nil, ErrBodyEmpty
	}
	raw, err := io.ReadAll(io.LimitReader(body, cap+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > cap {
		return nil, ErrBodyTooLarge
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, ErrBodyEmpty
	}
	return raw, nil
}

func visPlural(one bool) string {
	if one {
		return ""
	}
	return "s"
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
