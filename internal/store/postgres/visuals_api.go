package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/worker"
)

// ADR-0097 § 2's two mount seams, in this package because the dependency rule runs
// this way (internal/api imports no driver, so it states its own view types and
// adapters here convert into them — the posture APIArtifactStore and
// APIOrchestratorResolver already take): api owns the contract, this file is the
// one mapping table between that contract and what VisualStore and
// VisualsTokenStore actually return.

// APIVisualsTokens is the api.VisualsTokens over VisualsTokenStore: the verify
// half of the credential and nothing else. A mint or a revoke is not reachable
// through it, which is what keeps a route from being able to widen its own
// authority.
type APIVisualsTokens struct {
	Tokens *VisualsTokenStore
}

var _ api.VisualsTokens = APIVisualsTokens{}

// ADR-0097 § 4's flip seam: *VisualStore satisfies the worker's VisualStaleness
// port with its own method (MarkStaleForChangedPaths is the statement, and the
// cmd/communication wiring passes it through a one-method adapter that only adds
// the nil-pool refusal). The assertion lives here because this file is where the
// two packages' surfaces are declared to meet; the worker itself never imports a
// driver, and the store never imports the loop.
var _ worker.VisualStaleness = &VisualStore{}

// Verify implements api.VisualsTokens. Unknown, malformed, expired, revoked and
// every live-state refusal (archived conversation, profile off or swapped, lease
// gone, owner demoted) are the same api.ErrUnauthenticated, because
// ResolveVisualsToken's single sentinel is what makes them indistinguishable on the
// wire. A datastore failure is returned as itself: RequireVisuals answers 503 for
// it, which is honest, rather than the 401 that would tell the agent its own
// credential is bad while the database is what is down.
func (t APIVisualsTokens) Verify(ctx context.Context, raw string) (api.VisualsGrant, error) {
	if t.Tokens == nil || t.Tokens.Pool == nil {
		// A verifier mounted without a store cannot answer anything but "no
		// grant", and answering it as ErrUnauthenticated is ADR-0097's fail-closed
		// rule rather than the 503 a broken wiring would otherwise claim.
		return api.VisualsGrant{}, api.ErrUnauthenticated
	}
	sc, err := t.Tokens.Resolve(ctx, raw)
	if err != nil {
		// The store's one refusal sentinel is ErrNotFound-shaped, and the route's
		// 401/503 split is api.ErrUnauthenticated against everything else: this is
		// where that translation happens.
		if errors.Is(err, ErrVisualsTokenInvalid) || errors.Is(err, ErrNotFound) {
			return api.VisualsGrant{}, api.ErrUnauthenticated
		}
		return api.VisualsGrant{}, err
	}
	return api.VisualsGrant{
		ProjectID:      sc.ProjectID,
		ConversationID: sc.ConversationID,
		TurnID:         sc.TurnID,
		OwnerUserID:    sc.UserID,
	}, nil
}

// APIVisualStore is the api.VisualsStore over *VisualStore (internal/store/postgres/
// visuals.go): the five document methods, plus the scope read the HTTP contract
// needs and the store's own surface does not carry. Bodies and redactors pass
// through untouched — canonicalisation, redaction, re-parse and the cap are the
// store's rules, not this adapter's — and the only translation here is errors.
type APIVisualStore struct {
	S *VisualStore
}

var _ api.VisualsStore = APIVisualStore{}

func (a APIVisualStore) store() (*VisualStore, error) {
	if a.S == nil || a.S.Pool == nil {
		return nil, errors.New("postgres: APIVisualStore has no pool")
	}
	return a.S, nil
}

// visAPIErr maps a store error onto the sentinel set internal/api/visuals.go
// switches on. Every case has exactly one HTTP answer there, so this is the whole
// contract between the two packages:
//
//	ErrNotFound / ErrVisualBadID   → api.ErrVisualNotFound      (404, audited)
//	ErrVisualConflict (+ the head) → *api.VisualConflict        (409 + head_revision)
//	ErrVisualLensMismatch          → api.ErrVisualLensMismatch  (422, lens_change_refused)
//	ErrVisualCarriesToken          → api.ErrVisualCarriesToken  (400, never echoed)
//	worker.ErrLeaseLost            → api.ErrVisualLeaseLost     (401, authority gone)
//	anything else                  → unchanged                  (500, logged server-side)
//
// An unmapped error is deliberately not dressed up as api.ErrVisualUnavailable:
// the routes answer 503 when *we* cannot decide, and the store already returns its
// own failures wrapped with the statement that failed — laundering those into the
// retry-it-shortly answer would hide a bug behind a hint.
func visAPIErr(err error, doc VisualDoc) error {
	if err == nil {
		return nil
	}
	var conflict *api.VisualConflict
	head := doc.HeadRevision
	if head < 1 {
		head = 0
	}
	switch {
	case errors.Is(err, ErrVisualConflict):
		// The document that came back with the miss is what names the head the
		// caller must rebase on; a miss reported without a document id gets the
		// sentinel alone and the route re-reads the head itself.
		conflict = &api.VisualConflict{HeadRevision: head}
		if doc.ID != "" {
			conflict.DocumentID = doc.ID
		}
		return conflict
	case errors.Is(err, ErrVisualCarriesToken):
		return fmt.Errorf("%w: %s", api.ErrVisualCarriesToken, err)
	case errors.Is(err, ErrVisualLensMismatch):
		// The document kept its lens: a refusal of the body, with a code of its own
		// rather than the 500 an unclassified error would answer.
		return fmt.Errorf("%w: %s", api.ErrVisualLensMismatch, err)
	case errors.Is(err, worker.ErrLeaseLost):
		return fmt.Errorf("%w: %s", api.ErrVisualLeaseLost, err)
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrVisualBadID):
		return api.ErrVisualNotFound
	default:
		return err
	}
}

func visAPIDoc(d VisualDoc) api.VisualDoc {
	return api.VisualDoc{
		ID: d.ID, ProjectID: d.ProjectID, ConversationID: d.ConversationID,
		Title: d.Title, Lens: d.Lens, HeadRevision: d.HeadRevision, HeadStale: d.HeadStale,
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
}

func visAPIRevisionOf(r VisualRevision) api.VisualRevision {
	return api.VisualRevision{
		Revision: r.Revision, Body: r.Body, Stale: r.Stale,
		TurnID: r.TurnID, CreatedAt: r.CreatedAt,
	}
}

func visAPIRevisionSummaries(rows []VisualRevisionSummary) []api.VisualRevisionSummary {
	out := make([]api.VisualRevisionSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, api.VisualRevisionSummary{Revision: r.Revision, Stale: r.Stale, CreatedAt: r.CreatedAt})
	}
	return out
}

// PublishVisual implements api.VisualsStore.
func (a APIVisualStore) PublishVisual(ctx context.Context, projectID, conversationID, turnID string,
	body []byte, redact func(string) (string, int)) (api.VisualDoc, int, error) {
	s, err := a.store()
	if err != nil {
		return api.VisualDoc{}, 0, err
	}
	doc, redactions, err := s.PublishVisual(ctx, projectID, conversationID, turnID, body, redact)
	return visAPIDoc(doc), redactions, visAPIErr(err, doc)
}

// ReviseVisual implements api.VisualsStore. The caller's project and conversation
// travel to the statement that locks the document row, so the scope is the store's
// check and not only the route's. The compare-and-swap loser's document row is what
// fills the 409's head revision, so the error is mapped with it.
func (a APIVisualStore) ReviseVisual(ctx context.Context, projectID, conversationID, documentID string,
	baseRevision int, turnID string, body []byte, redact func(string) (string, int)) (api.VisualDoc, int, error) {
	s, err := a.store()
	if err != nil {
		return api.VisualDoc{}, 0, err
	}
	doc, redactions, err := s.ReviseVisual(ctx, projectID, conversationID, documentID, baseRevision, turnID, body, redact)
	return visAPIDoc(doc), redactions, visAPIErr(err, doc)
}

// GetVisual implements api.VisualsStore. A document, a revision and a
// cross-project document are one answer (api.ErrVisualNotFound), as they are at the
// store.
func (a APIVisualStore) GetVisual(ctx context.Context, projectID, documentID string,
	revision int) (api.VisualDoc, api.VisualRevision, error) {
	s, err := a.store()
	if err != nil {
		return api.VisualDoc{}, api.VisualRevision{}, err
	}
	doc, rev, err := s.GetVisual(ctx, projectID, documentID, revision)
	return visAPIDoc(doc), visAPIRevisionOf(rev), visAPIErr(err, doc)
}

// ListRevisionSummaries implements api.VisualsStore: one document's history,
// ascending, with no bodies — the list the single-document read answers with so a
// revision switcher needs no second round trip.
func (a APIVisualStore) ListRevisionSummaries(ctx context.Context, projectID, documentID string) ([]api.VisualRevisionSummary, error) {
	s, err := a.store()
	if err != nil {
		return nil, err
	}
	rows, err := s.ListRevisionSummaries(ctx, projectID, documentID)
	if err != nil {
		return nil, visAPIErr(err, VisualDoc{})
	}
	return visAPIRevisionSummaries(rows), nil
}

// ListVisuals implements api.VisualsStore: the conversation's documents, most
// recently active first, in the order the "Shows" rail draws. A malformed id reads
// as the 404 the routes already refuse malformed ids with, never as an empty list.
func (a APIVisualStore) ListVisuals(ctx context.Context, projectID, conversationID string) ([]api.VisualDoc, error) {
	s, err := a.store()
	if err != nil {
		return nil, err
	}
	rows, err := s.ListVisuals(ctx, projectID, conversationID)
	if err != nil {
		return nil, visAPIErr(err, VisualDoc{})
	}
	out := make([]api.VisualDoc, 0, len(rows))
	for _, d := range rows {
		out = append(out, visAPIDoc(d))
	}
	return out, nil
}

// ScopeOfVisual implements api.VisualsStore. The store has no method of this name
// because it authorizes nobody — the document's project is already in the WHERE of
// every read and write that matters — so the adapter reads the two ids the route
// must decide on here, in one statement, and no body is touched by it. An unknown
// id, and an id that is not an id, are api.ErrVisualNotFound: the same answer, so
// the route cannot use this read to tell a typo from a missing document.
func (a APIVisualStore) ScopeOfVisual(ctx context.Context, documentID string) (api.VisualScope, error) {
	s, err := a.store()
	if err != nil {
		return api.VisualScope{}, err
	}
	if !prjValidUUID(documentID) {
		return api.VisualScope{}, api.ErrVisualNotFound
	}
	var scope api.VisualScope
	err = s.Pool.QueryRow(ctx, `
		SELECT project_id::text, conversation_id::text
		FROM visual_documents WHERE id = $1::uuid`, prjCleanUUID(documentID)).
		Scan(&scope.ProjectID, &scope.ConversationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.VisualScope{}, api.ErrVisualNotFound
	}
	if err != nil {
		return api.VisualScope{}, fmt.Errorf("postgres: visual scope read: %w", err)
	}
	return scope, nil
}
