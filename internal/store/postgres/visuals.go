package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/visuals"
	"github.com/dbirks/communication/internal/worker"
)

// VisualStore is the storage half of ADR-0097 § 3: agent-authored visual
// documents (visual-doc/v1, internal/visuals) kept as an immutable revision
// history with a head pointer on the document row.
//
// Five rules shape everything below.
//
//   - A row never without its event (ADR-0016 § 9). Every write is one
//     transaction that lands the rows and appends its journal row, so a
//     committed document always has the `visual.created` / `visual.revised` row
//     that makes it visible, and an aborted one has neither. The two type names
//     and the payload shape live in internal/events (events.TypeVisualCreated,
//     events.TypeVisualRevised, events.VisualEventPayload), which is the
//     registry the UI's journal vocabulary keys on.
//   - A body is canonicalised before it is trusted (ADR-0097 § 3). The column
//     is `jsonb`, which decodes every `\u` escape at insert, so a check run on
//     the *request* bytes is a check on text the database does not store:
//     `{"a":"\u0063ot_bbb…"}` passes a raw-byte token regex and lands in the
//     column as the literal `cot_bbb…`. So `visPrepare` parses the body, marshals
//     the parsed document again without HTML escaping, and runs the token
//     refusal, the redactor, the re-parse and the size cap on *that* text — the
//     form the column and every later read agree on. The bytes stored are the
//     canonical, redacted bytes.
//   - The body is redacted before it is stored and re-parsed after. The store
//     does not build a redactor and does not decide what is in scope: the caller
//     hands it a `func(string) (string, int)` built the same way the transcript
//     sink's is (redactionHook at
//     internal/store/postgres/unit_secrets.go:570,757, the same needle rule that
//     covers a whole value, its lines and a `KEY=value` right-hand side). For the
//     agent's writes that hook comes from ConversationSecretValues
//     (conversation_secret_values.go): the values this conversation's turns were
//     actually delivered, read from `secret_materializations` and re-resolved
//     through the keyring — because the request, not the process, names whose
//     secrets are in play. A nil hook means that ledger said this conversation
//     holds no values, and the count stored is 0 rather than a guess. So a
//     diagram cannot smuggle a secret the publishing conversation legitimately
//     holds. Redaction can
//     break a body, never fix one, which is why `visuals.Parse` runs on the
//     redacted bytes and a refusal writes nothing. Because `[REDACTED]` is
//     longer than most secrets, the 256 KiB cap is re-checked on the final
//     bytes and not only on the request.
//   - The publishing turn must be alive. The turn row is locked FOR UPDATE and
//     refused unless it still carries a live lease (status `leased`/`running`,
//     deadline in the future), answering worker.ErrLeaseLost the way the
//     artifact publisher does, so a diagram cannot arrive through a token whose
//     turn failed, was cancelled, or whose lease died. What this fence is *not*
//     is ADR-0016 § 9's full fenced write: the artifact publisher compares a
//     caller-held (worker, fencing token) pair because its caller is the worker
//     that claimed the lease, while a visual write is reached with a turn-scoped
//     bearer token whose holder never sees the lease. This store therefore
//     asserts the lease's liveness from the row itself; comparing a caller-held
//     fencing token is additive the moment the mint (ADR-0097 § 2) records one.
//   - Revisions are immutable. No UPDATE of `body` exists here, and the only
//     head move is the insert-plus-bump transaction guarded by the document row
//     lock, so two agents racing one document leave exactly one loser with
//     ErrVisualConflict. Within one conversation the race is between two calls
//     of one turn: ADR-0016's one-active-turn index means a second live turn of
//     the same chat cannot exist to race with.
//
// Every read takes a project id and puts it in the WHERE of the statement that
// reads the row, which is what ADR-0097 Security's "scope checked against the
// row's project_id in the same statement that reads it" needs from this layer:
// a route that checked the project only after reading would have already
// answered from another project's bytes.
//
// Lock order follows ADR-0016 § 9 and the artifact publisher's: the turn row
// first, the journal second, and the document row between them — the same order
// in both write paths, which is what lets two revisers serialize on a document
// rather than deadlock across two.
//
// The type is a method host, not a state holder: every rule above is enforced
// per call, inside the transaction that call opens.
type VisualStore struct {
	Pool *pgxpool.Pool
}

// ErrVisualConflict is a compare-and-swap miss: the caller revised against a
// base that is no longer the head. One error for every stale base — the loser
// re-reads the head and decides whether to rebase or stop.
var ErrVisualConflict = errors.New("visual: base revision is not the head")

// ErrVisualCarriesToken refuses a body that names a live agent credential.
// ADR-0097 § 3 wants that body refused with a 400 rather than laundered through
// the scrubber, and this is the store's backstop for it: a route that has its
// own refusal answers 400 first, and one that does not can map this sentinel to
// the same answer instead of a 500.
var ErrVisualCarriesToken = errors.New("visual: body carries an API token")

// visLiveLease is the liveness predicate every write applies to the turn it
// publishes with: a status the worker holds and a deadline the database clock
// has not passed. It is one expression so the two write paths cannot drift.
const visLiveLease = `t.status IN ('leased', 'running') AND t.lease_expires_at > now()`

// ErrVisualLensMismatch is a revise whose body declares the other lens: a
// document keeps its lens (ADR-0097 § 2), so a graph is never redrawn as a tree by
// an append. It is a refusal of the caller's body, not of the server, so it is a
// sentinel of its own rather than an unclassified error a route can only answer
// 500 — and never a 409, which would tell the agent to rebase onto a head that has
// not moved.
var ErrVisualLensMismatch = errors.New("visual: a document keeps its lens")

// ErrVisualBadID is what a read answers for an id that is not an id at all.
// The package's existing ErrNotFound is deliberately *not* reused for it:
// "you asked me for a malformed thing" is a 400-shaped fact about the request,
// not the 404 a probe is allowed to see, and a list read that answered
// (nil, nil) for one would make a typo indistinguishable from an empty chat.
var ErrVisualBadID = errors.New("visual: id is not a uuid")

// VisualDoc is a visual document: its identity, the head pointer and its stale
// flag, and the title/lens the head body was parsed to.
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
// it, and the cached staleness answer.
type VisualRevision struct {
	DocumentID string
	Revision   int
	Body       json.RawMessage
	TurnID     string
	Stale      bool
	CreatedAt  time.Time
}

// VisualRevisionSummary is one revision without its body: the number, the cached
// staleness answer and the instant it landed. It is what the body read's revision
// list is drawn from — a switcher needs the history of a document, and reading
// every body to produce it would make one round trip out of the whole list.
type VisualRevisionSummary struct {
	Revision  int
	Stale     bool
	CreatedAt time.Time
}

// PublishVisual creates a document with revision 1. It returns the head row
// (whose HeadRevision is 1) and the number of replacements the handed-in
// redactor made — reported to the caller the way artifact publish reports its
// own count, so the writer can journal or refuse on it.
//
// projectID, conversationID and turnID are checked against each other rather
// than trusted: the turn must belong to the conversation, the conversation to
// the project, and the turn row is locked, so a forged triple writes nothing.
// The turn must also still hold a live lease, or the write is refused with
// worker.ErrLeaseLost. The event's actor is the turn's submitter — the person
// whose narrowed authority a visuals token carries (ADR-0097 § 2).
func (s *VisualStore) PublishVisual(ctx context.Context, projectID, conversationID, turnID string, body []byte, redact func(string) (string, int)) (VisualDoc, int, error) {
	if s == nil || s.Pool == nil {
		return VisualDoc{}, 0, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(projectID) || !prjValidUUID(conversationID) || !prjValidUUID(turnID) {
		return VisualDoc{}, 0, errors.New("postgres: publish visual needs a project, a conversation and a turn")
	}
	// Canonical lowercase before any comparison against a row the database hands
	// back in lowercase: an uppercase request id is the same id.
	projectID, conversationID, turnID = prjCleanUUID(projectID), prjCleanUUID(conversationID), prjCleanUUID(turnID)
	parsed, stored, redactions, err := visPrepare(body, redact)
	if err != nil {
		return VisualDoc{}, 0, err
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: begin visual publish tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var docProject, docConv, actor, org, turnStatus string
	var turnLive bool
	err = tx.QueryRow(ctx, `
		SELECT c.project_id::text, t.conversation_id::text, t.submitted_by::text,
		       p.organization_id::text, t.status,
		       COALESCE(`+visLiveLease+`, false)
		FROM conversation_turns t
		JOIN conversations c ON c.id = t.conversation_id
		JOIN projects p ON p.id = c.project_id
		WHERE t.id = $1::uuid
		FOR UPDATE OF t`, turnID).Scan(&docProject, &docConv, &actor, &org, &turnStatus, &turnLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return VisualDoc{}, 0, fmt.Errorf("postgres: publish visual on unknown turn: %w", ErrNotFound)
	}
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: fence visual publish: %w", err)
	}
	if docConv != conversationID || docProject != projectID {
		return VisualDoc{}, 0, fmt.Errorf(
			"postgres: publish visual on a turn of another conversation or project: %w", ErrNotFound)
	}
	if !turnLive {
		return VisualDoc{}, 0, visLeaseLost("publish", turnID, turnStatus)
	}

	var out VisualDoc
	err = tx.QueryRow(ctx, `
		INSERT INTO visual_documents
			(project_id, conversation_id, created_by_turn_id, title, lens, head_revision)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, 1)
		RETURNING id::text, project_id::text, conversation_id::text, title, lens,
		          head_revision, created_at, updated_at`,
		projectID, conversationID, turnID, parsed.Title, parsed.Lens).
		Scan(&out.ID, &out.ProjectID, &out.ConversationID, &out.Title, &out.Lens,
			&out.HeadRevision, &out.CreatedAt, &out.UpdatedAt)
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: insert visual document: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO visual_revisions (document_id, revision, body, turn_id)
		VALUES ($1::uuid, 1, $2::jsonb, $3::uuid)`,
		out.ID, string(stored), turnID); err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: insert visual revision 1: %w", err)
	}
	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeVisualCreated,
		OrganizationID: org,
		ProjectID:      projectID,
		ConversationID: conversationID,
		Actor:          events.Human(actor),
		Payload: events.VisualEventPayload{
			DocumentID: out.ID, ConversationID: conversationID, ProjectID: projectID,
			Revision: 1, Lens: out.Lens, Title: out.Title, TurnID: turnID,
			RedactionCount: redactions,
		},
	}); err != nil {
		return VisualDoc{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: commit visual publish: %w", err)
	}
	return out, redactions, nil
}

// ReviseVisual appends revision base+1 to documentID, published by turnID. It
// returns the head row (whose HeadRevision is base+1) and the redaction count;
// the returned error is ErrVisualConflict, with the current head row, when the
// caller's base is stale, and ErrVisualLensMismatch when the body declares the
// other lens.
//
// projectID and conversationID are the grant the caller arrived with, and they sit
// in the WHERE of the statement that locks the document row: a document of another
// project, or of another conversation in this one, is the same miss as an unknown
// id. That is ADR-0097 Security read literally — the scope is checked against the
// row's own columns in the statement that reads it, so a caller cannot be talked
// into holding another tenant's row lock, or its bytes.
//
// The compare-and-swap is the document row lock: head_revision is read under
// it, the insert and the bump happen under it, and a head that moved since the
// caller read it answers ErrVisualConflict with nothing written. The publishing
// turn's row is locked first — the order ADR-0016 § 9 states and the one the
// publish path uses, so two revisers serialize on the document instead of each
// holding what the other waits for — and that turn must still hold a live
// lease, which is what backs ADR-0097 Verification 3's "cannot revise after
// turn N's lease dies" at this layer. The lens may not change — a graph is not
// a tree, and a reader animating between revisions of a different lens would be
// shown a different question. The turn must be a turn of the document's own
// conversation: an agent may only revise what its own chat can see.
func (s *VisualStore) ReviseVisual(ctx context.Context, projectID, conversationID, documentID string,
	base int, turnID string, body []byte, redact func(string) (string, int)) (VisualDoc, int, error) {
	if s == nil || s.Pool == nil {
		return VisualDoc{}, 0, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(documentID) || !prjValidUUID(turnID) ||
		!prjValidUUID(projectID) || !prjValidUUID(conversationID) {
		return VisualDoc{}, 0, errors.New("postgres: revise visual needs a project, a conversation, a document and a turn")
	}
	if base < 1 {
		return VisualDoc{}, 0, fmt.Errorf("postgres: revise visual from base %d: the first base is 1", base)
	}
	documentID, turnID = prjCleanUUID(documentID), prjCleanUUID(turnID)
	projectID, conversationID = prjCleanUUID(projectID), prjCleanUUID(conversationID)
	parsed, stored, redactions, err := visPrepare(body, redact)
	if err != nil {
		return VisualDoc{}, 0, err
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: begin visual revise tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The turn row first, the document row second — the order ADR-0016 § 9
	// states and every writer here follows, because the alternative (document
	// then turn) lets two revisers of two documents in one conversation each
	// hold what the other is waiting for.
	var turnConv, actor, turnStatus string
	var turnLive bool
	err = tx.QueryRow(ctx, `
		SELECT t.conversation_id::text, t.submitted_by::text, t.status,
		       COALESCE(`+visLiveLease+`, false)
		FROM conversation_turns t
		WHERE t.id = $1::uuid
		FOR UPDATE OF t`, turnID).Scan(&turnConv, &actor, &turnStatus, &turnLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return VisualDoc{}, 0, fmt.Errorf("postgres: revise visual on unknown turn: %w", ErrNotFound)
	}
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: fence visual revise: %w", err)
	}
	if !turnLive {
		return VisualDoc{}, 0, visLeaseLost("revise", turnID, turnStatus)
	}

	var out VisualDoc
	var org string
	err = tx.QueryRow(ctx, `
		SELECT d.project_id::text, d.conversation_id::text, d.title, d.lens,
		       d.head_revision, d.created_at, d.updated_at, COALESCE(hr.stale, false), p.organization_id::text
		FROM visual_documents d
		LEFT JOIN visual_revisions hr ON hr.document_id = d.id AND hr.revision = d.head_revision
		JOIN projects p ON p.id = d.project_id
		WHERE d.id = $1::uuid AND d.project_id = $2::uuid AND d.conversation_id = $3::uuid
		FOR UPDATE OF d`, documentID, projectID, conversationID).
		Scan(&out.ProjectID, &out.ConversationID, &out.Title, &out.Lens,
			&out.HeadRevision, &out.CreatedAt, &out.UpdatedAt, &out.HeadStale, &org)
	if errors.Is(err, pgx.ErrNoRows) {
		// One miss for "no such document", "not your project" and "not your
		// conversation": the row was never read, so the answer cannot tell the
		// three apart and does not try to.
		return VisualDoc{}, 0, fmt.Errorf("postgres: revise unknown or out-of-scope visual document: %w", ErrNotFound)
	}
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: lock visual document: %w", err)
	}
	out.ID = documentID
	if out.ConversationID != turnConv {
		// Both the document and the turn are pinned to the conversation the caller
		// named, so this fires only when those two disagree with each other: a
		// store call that named a document of one chat and a turn of another.
		// Nothing was written, and the answer is the same miss an out-of-scope
		// document gets.
		return VisualDoc{}, 0, fmt.Errorf(
			"postgres: revise visual %s on a turn of another conversation: %w", out.ID, ErrNotFound)
	}
	if out.HeadRevision != base {
		// The loser of the race: nothing was written, and the document it
		// actually lost against comes back so the caller can report the head
		// the agent should have read (ADR-0097 § 2's 409-with-current_revision).
		return out, 0, fmt.Errorf("%w: head is %d", ErrVisualConflict, out.HeadRevision)
	}
	if parsed.Lens != out.Lens {
		// The document it was refused against comes back for the same reason
		// the CAS loser's does: the route answers with what the document is, not
		// with a hole.
		return out, 0, fmt.Errorf("%w: document %s is %q and the body is %q",
			ErrVisualLensMismatch, out.ID, out.Lens, parsed.Lens)
	}

	next := base + 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO visual_revisions (document_id, revision, body, turn_id)
		VALUES ($1::uuid, $2, $3::jsonb, $4::uuid)`,
		out.ID, next, string(stored), turnID); err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: insert visual revision %d: %w", next, err)
	}
	// The bump carries the head's title, because title is a property of the
	// head body and the document row is what the list reads show. It never
	// carries the lens, which the check above proved unchanged.
	err = tx.QueryRow(ctx, `
		UPDATE visual_documents
		SET head_revision = $2, title = $3, updated_at = now()
		WHERE id = $1::uuid
		RETURNING title, updated_at`,
		out.ID, next, parsed.Title).Scan(&out.Title, &out.UpdatedAt)
	if err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: bump visual head: %w", err)
	}
	out.HeadRevision = next
	// A newly appended revision starts with the database's fresh default.
	out.HeadStale = false
	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeVisualRevised,
		OrganizationID: org,
		ProjectID:      out.ProjectID,
		ConversationID: out.ConversationID,
		Actor:          events.Human(actor),
		Payload: events.VisualEventPayload{
			DocumentID: out.ID, ConversationID: out.ConversationID, ProjectID: out.ProjectID,
			Revision: next, Lens: out.Lens, Title: out.Title, TurnID: turnID,
			RedactionCount: redactions,
		},
	}); err != nil {
		return VisualDoc{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return VisualDoc{}, 0, fmt.Errorf("postgres: commit visual revise: %w", err)
	}
	return out, redactions, nil
}

// GetVisual reads one document and one of its revisions (revision 0 means the
// head) inside projectID. A missing document, a revision number the history
// does not hold, and a document of another project are the same answer —
// ErrNotFound — because ADR-0097 Security wants a cross-project probe to learn
// nothing, and "no such document" and "not your document" differ only in what
// an attacker just confirmed. The project scope is in the WHERE of both
// statements, so the body of another project's document is never read at all.
func (s *VisualStore) GetVisual(ctx context.Context, projectID, documentID string, revision int) (VisualDoc, VisualRevision, error) {
	if s == nil || s.Pool == nil {
		return VisualDoc{}, VisualRevision{}, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(documentID) || !prjValidUUID(projectID) {
		return VisualDoc{}, VisualRevision{}, ErrNotFound
	}
	documentID, projectID = prjCleanUUID(documentID), prjCleanUUID(projectID)
	var doc VisualDoc
	err := s.Pool.QueryRow(ctx, `
		SELECT d.id::text, d.project_id::text, d.conversation_id::text, d.title, d.lens,
		       d.head_revision, d.created_at, d.updated_at, COALESCE(hr.stale, false)
		FROM visual_documents d
		LEFT JOIN visual_revisions hr ON hr.document_id = d.id AND hr.revision = d.head_revision
		WHERE d.id = $1::uuid AND d.project_id = $2::uuid`, documentID, projectID).
		Scan(&doc.ID, &doc.ProjectID, &doc.ConversationID, &doc.Title, &doc.Lens,
			&doc.HeadRevision, &doc.CreatedAt, &doc.UpdatedAt, &doc.HeadStale)
	if errors.Is(err, pgx.ErrNoRows) {
		return VisualDoc{}, VisualRevision{}, ErrNotFound
	}
	if err != nil {
		return VisualDoc{}, VisualRevision{}, fmt.Errorf("postgres: read visual document: %w", err)
	}
	want := revision
	if want == 0 {
		want = doc.HeadRevision
	}
	var rev VisualRevision
	var body []byte
	err = s.Pool.QueryRow(ctx, `
		SELECT r.document_id::text, r.revision, r.body, r.turn_id::text, r.stale, r.created_at
		FROM visual_revisions r
		JOIN visual_documents d ON d.id = r.document_id
		WHERE r.document_id = $1::uuid AND r.revision = $2 AND d.project_id = $3::uuid`,
		doc.ID, want, projectID).Scan(&rev.DocumentID, &rev.Revision, &body, &rev.TurnID, &rev.Stale, &rev.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return VisualDoc{}, VisualRevision{}, ErrNotFound
	}
	if err != nil {
		return VisualDoc{}, VisualRevision{}, fmt.Errorf("postgres: read visual revision: %w", err)
	}
	rev.Body = json.RawMessage(body)
	return doc, rev, nil
}

// visListLimit is how many documents one list read can return, and it is the
// number api/openapi.yaml states as VisualList's `maxItems`. A store that returned
// the 201st row would answer a body that violates the schema it is served under,
// so the cap lives in the statement, not in the caller's discipline; the order is
// by recency, so what a very long conversation loses is its oldest documents,
// which is the half a "Shows" rail does not draw first anyway.
const visListLimit = 200

// ListVisuals reads one project's documents of one conversation, most recently
// active first — the order of the chat's "Shows" rail, where what the agent drew
// last is what a reader wants at the top. A malformed id answers ErrVisualBadID
// rather than the empty list it cannot honestly claim.
func (s *VisualStore) ListVisuals(ctx context.Context, projectID, conversationID string) ([]VisualDoc, error) {
	if s == nil || s.Pool == nil {
		return nil, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(projectID) || !prjValidUUID(conversationID) {
		return nil, ErrVisualBadID
	}
	projectID, conversationID = prjCleanUUID(projectID), prjCleanUUID(conversationID)
	rows, err := s.Pool.Query(ctx, `
		SELECT d.id::text, d.project_id::text, d.conversation_id::text, d.title, d.lens,
		       d.head_revision, d.created_at, d.updated_at, COALESCE(hr.stale, false)
		FROM visual_documents d
		LEFT JOIN visual_revisions hr ON hr.document_id = d.id AND hr.revision = d.head_revision
		WHERE d.conversation_id = $1::uuid AND d.project_id = $2::uuid
		ORDER BY d.updated_at DESC, d.id
		LIMIT $3`, conversationID, projectID, visListLimit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list visuals: %w", err)
	}
	defer rows.Close()
	var out []VisualDoc
	for rows.Next() {
		var d VisualDoc
		if err := rows.Scan(&d.ID, &d.ProjectID, &d.ConversationID, &d.Title, &d.Lens,
			&d.HeadRevision, &d.CreatedAt, &d.UpdatedAt, &d.HeadStale); err != nil {
			return nil, fmt.Errorf("postgres: scan visual list row: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read visual list: %w", err)
	}
	return out, nil
}

// ListRevisionSummaries reads one document's history inside projectID, ascending,
// with no bodies in it: the list ADR-0097 § 2's browser read promises, so a
// revision switcher does not pay one round trip per revision to discover what the
// read already knew. An unknown document and a document of another project are the
// same ErrNotFound they are to every other read here, and the project scope is in
// the WHERE of the one statement that runs.
//
// The list is the whole history, uncapped: `visual_revisions` grows by one row per
// accepted `revise`, and a document whose history is long enough to matter is a
// document whose rail already shows the head.
func (s *VisualStore) ListRevisionSummaries(ctx context.Context, projectID, documentID string) ([]VisualRevisionSummary, error) {
	if s == nil || s.Pool == nil {
		return nil, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(projectID) || !prjValidUUID(documentID) {
		return nil, ErrNotFound
	}
	projectID, documentID = prjCleanUUID(projectID), prjCleanUUID(documentID)
	rows, err := s.Pool.Query(ctx, `
		SELECT r.revision, r.stale, r.created_at
		FROM visual_revisions r
		JOIN visual_documents d ON d.id = r.document_id
		WHERE r.document_id = $1::uuid AND d.project_id = $2::uuid
		ORDER BY r.revision`, documentID, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list visual revisions: %w", err)
	}
	defer rows.Close()
	var out []VisualRevisionSummary
	for rows.Next() {
		var r VisualRevisionSummary
		if err := rows.Scan(&r.Revision, &r.Stale, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("postgres: scan visual revision list row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read visual revision list: %w", err)
	}
	if len(out) == 0 {
		// No history means no document: an id inside no project and an id with no
		// rows are one answer, and a reader must never be served `revisions: []`
		// beside a body that exists.
		return nil, ErrNotFound
	}
	return out, nil
}

// MarkStale records the staleness answer ADR-0097 § 4 computes at turn end: a
// later turn of the same conversation touched a path this revision refs.
//
// It is the revision-targeted half of the flip — the single write that marks ONE
// revision — and it sits beside MarkStaleForChangedPaths, the conversation-wide
// flip the worker calls when a turn's changed paths are known. The flag has exactly
// one owner per direction and is never computed twice in two places. It is a
// write that touches a revision row only in the advisory flag — the body stays
// exactly what the publisher stored. The project scope travels in the statement
// itself (the document row it joins is what names the project), so a caller that
// guesses another project's document id updates nothing.
//
// It does not bump the document's updated_at, and that is deliberate:
// recomputing a cached flag is not activity, and reordering a chat's Shows rail
// because someone refreshed it would make the list lie about what moved.
//
// The flip is no longer deferred: `MarkStaleForChangedPaths` below is the worker's
// turn-end call, and every read serves the flag it writes.
func (s *VisualStore) MarkStale(ctx context.Context, projectID, documentID string, revision int) error {
	if s == nil || s.Pool == nil {
		return errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(documentID) || !prjValidUUID(projectID) || revision < 1 {
		return ErrNotFound
	}
	documentID, projectID = prjCleanUUID(documentID), prjCleanUUID(projectID)
	tag, err := s.Pool.Exec(ctx, `
		UPDATE visual_revisions r SET stale = true
		FROM visual_documents d
		WHERE d.id = r.document_id
		  AND r.document_id = $1::uuid AND r.revision = $2
		  AND d.project_id = $3::uuid`, documentID, revision, projectID)
	if err != nil {
		return fmt.Errorf("postgres: mark visual revision stale: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// visStaleMaxPaths caps how many changed paths one staleness flip considers. The
// cap is the statement's, not a policy: a turn that moved more paths than this has
// a changed set whose tail nobody can name in one index-friendly IN list, and an
// advisory flag computed from the first 5000 paths is still the honest answer the
// ADR ships — a dropped tail can cost a stale mark, never a false fresh one.
const visStaleMaxPaths = 5000

// MarkStaleForChangedPaths is ADR-0097 § 4's flip: given the paths one finished
// turn changed, it marks stale, in ONE statement, every revision of this
// conversation whose body was written by an EARLIER turn of the same conversation
// and whose refs intersect those paths. It is the worker's turn-end call — the
// folder arm hands it the dirty-state delta it already recorded, the git arm hands
// it the capture's checkpoint manifest — and like every best-effort turn-end
// write it fences on nothing: the flag is advisory, an idempotent re-flip is a
// no-op, and a flip that lands late still describes the same turn that moved the
// same paths.
//
// The refs live inside the jsonb body (`graph.nodes[].refs[].path` and
// `tree.entries[].path` — edges carry none), so the intersect extracts them in the
// statement itself: a revision whose refs are empty matches no path and can never
// go stale, and no derived column can drift from the body it describes. Already-
// stale rows stay stale and are excluded from the update, so the returned count is
// the number of revisions THIS call flipped (a repeat flip of the same paths
// returns 0). The flipping turn must be a turn of this conversation — a turn of
// another chat, or an unknown id, marks nothing. An empty path set is a no-op.
func (s *VisualStore) MarkStaleForChangedPaths(ctx context.Context, projectID, conversationID, turnID string, paths []string) (int, error) {
	if s == nil || s.Pool == nil {
		return 0, errors.New("postgres: visual store has no pool")
	}
	if !prjValidUUID(projectID) || !prjValidUUID(conversationID) || !prjValidUUID(turnID) {
		return 0, ErrNotFound
	}
	projectID, conversationID, turnID = prjCleanUUID(projectID), prjCleanUUID(conversationID), prjCleanUUID(turnID)
	capped := visCappedPaths(paths)
	if len(capped) == 0 {
		return 0, nil
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE visual_revisions r SET stale = true
		FROM visual_documents d,
		     conversation_turns cur,
		     conversation_turns pub
		WHERE d.id = r.document_id
		  AND cur.id = $3::uuid
		  AND cur.conversation_id = d.conversation_id
		  AND pub.id = r.turn_id
		  AND pub.conversation_id = d.conversation_id
		  AND pub.created_at < cur.created_at
		  AND NOT r.stale
		  AND d.project_id = $1::uuid
		  AND d.conversation_id = $2::uuid
		  AND (
			EXISTS (
			  SELECT 1 FROM jsonb_array_elements_text(
				COALESCE(jsonb_path_query_array(r.body, '$."graph"."nodes"[*]."refs"[*]."path"'), '[]'::jsonb)
			  ) AS ref(path) WHERE ref.path = ANY($4::text[])
			)
			OR EXISTS (
			  SELECT 1 FROM jsonb_array_elements_text(
				COALESCE(jsonb_path_query_array(r.body, '$."tree"."entries"[*]."path"'), '[]'::jsonb)
			  ) AS ref(path) WHERE ref.path = ANY($4::text[])
			)
		  )`, projectID, conversationID, turnID, capped)
	if err != nil {
		return 0, fmt.Errorf("postgres: mark visual revisions stale for changed paths: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// visCappedPaths drops empty entries and duplicates from a changed-path set and
// truncates it at visStaleMaxPaths, preserving the caller's order.
func visCappedPaths(paths []string) []string {
	out := make([]string, 0, min(len(paths), visStaleMaxPaths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) == visStaleMaxPaths {
			break
		}
	}
	return out
}

// visPrepare runs the canonicalisation, the redaction and the parse every body
// must pass before a row exists. It returns the parsed document (of the
// *stored* text, so title and lens describe what a reader will see), the bytes
// to store, and the replacement count. A nil redactor means this turn
// materialized no secrets (seams.go:46 — Materialized.Redact is nil then): the
// body is stored canonical and unscrubbed and the count is 0.
//
// The order is the fix for the escape trick: the request bytes are only ever
// used for the cheap up-front refusals, every check that matters runs on the
// canonical text, and the cap is re-checked on the final text — `[REDACTED]`
// grows a body, so a request at exactly the limit can arrive over it.
func visPrepare(body []byte, redact func(string) (string, int)) (*visuals.Doc, []byte, int, error) {
	if len(body) > visuals.MaxBytes {
		return nil, nil, 0, fmt.Errorf("visual: body is %d bytes, the limit is %d bytes",
			len(body), visuals.MaxBytes)
	}
	// Checked on the raw body first, before anything else runs: ADR-0097 § 3
	// refuses a body carrying a live credential rather than store it with its
	// sharp edges replaced, and there is no reason to parse and re-marshal one
	// that already names a token in plain text. This check is *not* sufficient
	// on its own — see the canonical check below.
	if visLiveToken.Match(body) {
		return nil, nil, 0, visCarriesToken()
	}
	parsed, problems := visuals.Parse(body)
	if parsed == nil {
		return nil, nil, 0, fmt.Errorf("visual: body refused: %s", visProblems(problems))
	}
	canonical, err := visCanonical(parsed)
	if err != nil {
		return nil, nil, 0, err
	}
	// The same refusal on the text the column will hold. `\u0063ot_…` passes the
	// raw-byte check above and arrives in a jsonb column as `cot_…`, so without
	// this line the store would launder exactly the credential the rule names.
	if visLiveToken.Match(canonical) {
		return nil, nil, 0, visCarriesToken()
	}
	stored := canonical
	count := 0
	if redact != nil {
		red, n := redact(string(canonical))
		stored, count = []byte(red), n
	}
	if len(stored) > visuals.MaxBytes {
		return nil, nil, count, fmt.Errorf(
			"visual: body is %d bytes after redaction, the limit is %d bytes",
			len(stored), visuals.MaxBytes)
	}
	// Redaction may have broken the document (it can replace a ref path with a
	// marker that is not one, or eat a brace); the re-parse is what makes
	// "the stored body is a valid document" true.
	again, problems := visuals.Parse(stored)
	if again == nil {
		return nil, nil, count, fmt.Errorf("visual: body refused after redaction: %s", visProblems(problems))
	}
	return again, stored, count, nil
}

// visCarriesToken builds the one refusal for a live credential. The message
// names the shape and never echoes it.
func visCarriesToken() error {
	return fmt.Errorf(
		"%w; a visual document names paths and labels, never credentials", ErrVisualCarriesToken)
}

// visCanonical renders a parsed document the way it will be stored: compact, in
// the field order of internal/visuals, with SetEscapeHTML(false) so that no
// printable rune travels as a `\u` escape. That flag is the point — Go's
// encoder would otherwise happily write `\u003c` for a `<`, and an escape the
// redactor cannot see is an escape the redactor cannot redact.
func visCanonical(parsed *visuals.Doc) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(parsed); err != nil {
		return nil, fmt.Errorf("visual: canonicalise body: %w", err)
	}
	// Encode terminates with a newline; the body column holds one JSON value.
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// visLeaseLost is the one refusal for a write whose publishing turn no longer
// holds a live lease. It is worker.ErrLeaseLost — the sentinel the artifact
// publisher returns for a stolen lease — so the route has one error to map to
// ADR-0097's 401, whatever the turn's status was.
func visLeaseLost(op, turnID, status string) error {
	return fmt.Errorf("postgres: %s visual on turn %s, which is %q with no live lease: %w",
		op, turnID, status, worker.ErrLeaseLost)
}

// visLiveToken matches the two agent-held credential prefixes, a token or 16+
// characters of one: ADR-0095's serve-side guard (orchTokenInText at
// internal/api/orchestrator_sessions.go:814) with the visuals prefix beside the
// orchestrator's, since a body that can reach the `revise` route could have read
// either.
var visLiveToken = regexp.MustCompile(`(cot|vis)_[A-Za-z0-9_-]{16,}`)

// visProblems renders the validator's report for an error. The first few
// pointers are what an agent needs to fix the body; the whole list is already
// in the validator's own cap (maxProblems).
func visProblems(problems []visuals.Problem) string {
	if len(problems) == 0 {
		return "no reason reported"
	}
	parts := make([]string, 0, len(problems))
	for _, p := range problems {
		parts = append(parts, strings.TrimPrefix(p.Path, "/")+": "+p.Message)
	}
	return strings.Join(parts, "; ")
}
