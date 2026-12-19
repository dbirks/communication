package postgres

// The two mount seams of ADR-0097 § 2, tested through internal/api's own types: the
// credential adapter (APIVisualsTokens.Verify), which must turn every unusable token
// into api.ErrUnauthenticated so the middleware answers 401 rather than the 503 that
// would blame the server for the caller's credential; and the document adapter
// (APIVisualStore), which must round trip a publish/revise/read/list unchanged and
// translate the store's refusals into the five answers internal/api/visuals.go has an
// HTTP response for. The adapter is where the two packages' error vocabularies meet,
// so a mapping that drifts would show up here as a route answering 500 for a caller's
// mistake — which is what the error-mapping test is for.
//
// The fixture is visuals_tokens_test.go's (one live turn, one opted-in profile, one
// conversation), reused rather than duplicated: the adapter tests need exactly a real
// conversation with a real leased turn to write into, and a second copy of those rows
// would be a second set of assumptions to keep honest.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/visuals"
)

// TestAPIVisualsTokensVerify is the credential seam: a valid token becomes an
// api.VisualsGrant carrying the four facts the routes act inside, and every
// unusable token becomes api.ErrUnauthenticated so RequireVisuals answers 401 —
// never the 503 that would blame the server for the caller's credential.
func TestAPIVisualsTokensVerify(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	verifier := APIVisualsTokens{Tokens: f.tokens}
	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	grant, err := verifier.Verify(f.ctx, token)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if grant.ProjectID != f.project || grant.ConversationID != f.conv ||
		grant.TurnID != f.turn || grant.OwnerUserID != f.user {
		t.Errorf("grant = %+v, want project %s conversation %s turn %s owner %s",
			grant, f.project, f.conv, f.turn, f.user)
	}
	back, ok := api.VisualsGrantFrom(api.WithVisualsGrant(f.ctx, grant))
	if !ok || back != grant {
		t.Errorf("VisualsGrantFrom = %+v, %v; want the grant stored", back, ok)
	}

	for _, bad := range []string{"", "vis_short", VisualsTokenPrefix + strings.Repeat("B", 43),
		// The stale prefix is refused too, and by the same cheap branch: a token of
		// the shape this store used to mint must not authenticate now that ADR-0097's
		// `vis_` is the only prefix it writes.
		"cvt_" + strings.Repeat("C", 43)} {
		if _, err := verifier.Verify(f.ctx, bad); !errors.Is(err, api.ErrUnauthenticated) {
			t.Errorf("Verify(%q…) err = %v, want api.ErrUnauthenticated", bad[:min(len(bad), 8)], err)
		}
	}
	if _, err := f.tokens.RevokeForTurn(f.ctx, f.turn); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := verifier.Verify(f.ctx, token); !errors.Is(err, api.ErrUnauthenticated) {
		t.Errorf("Verify after revoke err = %v, want api.ErrUnauthenticated", err)
	}
	// A verifier mounted without a store fails closed, and says so as a 401.
	if _, err := (APIVisualsTokens{}).Verify(f.ctx, token); !errors.Is(err, api.ErrUnauthenticated) {
		t.Errorf("Verify without a store err = %v, want api.ErrUnauthenticated", err)
	}
}

// visSameBody reports whether a stored body says what the published one said, once
// both are parsed. Comparing bytes instead would assert the store keeps a caller's
// formatting, which ADR-0097 § 3's canonicalisation rule forbids.
func visSameBody(t *testing.T, stored, published []byte) bool {
	t.Helper()
	a, pa := visuals.Parse(stored)
	b, pb := visuals.Parse(published)
	if a == nil || b == nil {
		t.Errorf("a body this test handed over does not parse: stored %v, published %v", pa, pb)
		return false
	}
	ca, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal the stored document: %v", err)
	}
	cb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal the published document: %v", err)
	}
	return string(ca) == string(cb)
}

// TestAPIVisualStoreRoundTrip is the document seam end to end through the adapter:
// publish → read the head → revise → read a named revision → list, with the scope
// read the routes authorize against, all of it in api's own types.
func TestAPIVisualStoreRoundTrip(t *testing.T) {
	f := visTokSetup(t)
	store := APIVisualStore{S: &VisualStore{Pool: f.pool}}
	first := visGraph("Checkout flow", "Login")

	doc, redactions, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn, first, noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if redactions != 0 {
		t.Errorf("redactions = %d, want 0 for a redactor that replaces nothing", redactions)
	}
	if doc.ID == "" || doc.HeadRevision != 1 || doc.Title != "Checkout flow" || doc.Lens != "graph" ||
		doc.ProjectID != f.project || doc.ConversationID != f.conv {
		t.Errorf("published doc = %+v, want revision 1 of the fixture conversation", doc)
	}
	if doc.CreatedAt.IsZero() || doc.UpdatedAt.IsZero() {
		t.Errorf("published doc timestamps = %+v, want the database-stamped pair", doc)
	}

	gotDoc, gotRev, err := store.GetVisual(f.ctx, f.project, doc.ID, 0)
	if err != nil {
		t.Fatalf("GetVisual head: %v", err)
	}
	if gotDoc.ID != doc.ID || gotRev.Revision != 1 || !visSameBody(t, gotRev.Body, first) {
		t.Errorf("head read = doc %+v rev %+v, want revision 1 with the published body", gotDoc, gotRev)
	}
	if gotRev.TurnID != f.turn || gotRev.Stale {
		t.Errorf("revision facts = turn %q stale %v, want the publishing turn and a fresh flag",
			gotRev.TurnID, gotRev.Stale)
	}

	revised, _, err := store.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.turn,
		visGraph("Checkout flow", "Sign-out"), noRedact)
	if err != nil {
		t.Fatalf("ReviseVisual: %v", err)
	}
	if revised.HeadRevision != 2 || revised.Title != "Checkout flow" {
		t.Errorf("head after revise = %+v, want revision 2", revised)
	}
	head, headRev, err := store.GetVisual(f.ctx, f.project, doc.ID, 2)
	if err != nil {
		t.Fatalf("GetVisual revision 2: %v", err)
	}
	if head.HeadRevision != 2 || headRev.Revision != 2 {
		t.Errorf("revision 2 read = doc %+v rev %d, want both at 2", head, headRev.Revision)
	}
	old, oldRev, err := store.GetVisual(f.ctx, f.project, doc.ID, 1)
	if err != nil {
		t.Fatalf("GetVisual revision 1: %v", err)
	}
	if old.HeadRevision != 2 || !visSameBody(t, oldRev.Body, first) {
		t.Error("revision 1 no longer reads as what was published: revisions are immutable")
	}

	list, err := store.ListVisuals(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals: %v", err)
	}
	if len(list) != 1 || list[0].ID != doc.ID || list[0].HeadRevision != 2 {
		t.Errorf("list = %+v, want the one document at head 2", list)
	}

	scope, err := store.ScopeOfVisual(f.ctx, doc.ID)
	if err != nil {
		t.Fatalf("ScopeOfVisual: %v", err)
	}
	if scope.ProjectID != f.project || scope.ConversationID != f.conv {
		t.Errorf("scope = %+v, want %s / %s", scope, f.project, f.conv)
	}
	for _, bad := range []string{"not-a-uuid", genUUID()} {
		if _, err := store.ScopeOfVisual(f.ctx, bad); !errors.Is(err, api.ErrVisualNotFound) {
			t.Errorf("ScopeOfVisual(%s) err = %v, want api.ErrVisualNotFound", bad, err)
		}
	}
}

// TestAPIVisualStoreErrorMapping pins the mapping table visAPIErr documents: the
// answers the routes switch on, each produced by the store condition that earns it.
func TestAPIVisualStoreErrorMapping(t *testing.T) {
	f := visTokSetup(t)
	store := APIVisualStore{S: &VisualStore{Pool: f.pool}}
	doc, _, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn, visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	// A stale base: the 409 shape, with the head the caller must rebase on.
	if _, _, err := store.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.turn,
		visGraph("Checkout flow", "Renamed"), noRedact); err != nil {
		t.Fatalf("first revise: %v", err)
	}
	_, _, err = store.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.turn,
		visGraph("Checkout flow", "Renamed"), noRedact)
	var conflict *api.VisualConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("stale base err = %v, want *api.VisualConflict", err)
	}
	if conflict.HeadRevision != 2 || conflict.DocumentID != doc.ID {
		t.Errorf("conflict = %+v, want head 2 of document %s", conflict, doc.ID)
	}
	if !errors.Is(err, api.ErrVisualConflict) {
		t.Error("the conflict does not answer for api.ErrVisualConflict")
	}

	// A body carrying a credential, in the escaped form the raw-byte check misses:
	// the adapter must surface the store's 400, not a 500.
	escaped := []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"t","graph":{"kind":"flow",` +
		`"nodes":[{"id":"a","label":"\u0063ot_bbbbbbbbbbbbbbbbbbbbbbbb","state":"existing"}]}}`)
	if _, _, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn, escaped, noRedact); !errors.Is(err, api.ErrVisualCarriesToken) {
		t.Errorf("escaped credential err = %v, want api.ErrVisualCarriesToken", err)
	}

	// A dead lease: the store's worker.ErrLeaseLost becomes this surface's 401.
	f.expireLease(t)
	if _, _, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn, visGraph("Checkout flow", "Late"), noRedact); !errors.Is(err, api.ErrVisualLeaseLost) {
		t.Errorf("publish on a dead lease err = %v, want api.ErrVisualLeaseLost", err)
	}
	if _, _, err := store.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 2, f.turn,
		visGraph("Checkout flow", "Late"), noRedact); !errors.Is(err, api.ErrVisualLeaseLost) {
		t.Errorf("revise on a dead lease err = %v, want api.ErrVisualLeaseLost", err)
	}

	// Unknown, foreign, malformed: one answer, so the surface cannot be probed.
	for _, probe := range []struct{ id, project string }{
		{genUUID(), f.project},
		{doc.ID, genUUID()},
		{"not-a-uuid", f.project},
	} {
		if _, _, err := store.GetVisual(f.ctx, probe.project, probe.id, 0); !errors.Is(err, api.ErrVisualNotFound) {
			t.Errorf("GetVisual(%s in %s) err = %v, want api.ErrVisualNotFound", probe.id, probe.project, err)
		}
	}
	if _, err := store.ListVisuals(f.ctx, f.project, "not-a-uuid"); !errors.Is(err, api.ErrVisualNotFound) {
		t.Errorf("ListVisuals with a malformed id err = %v, want api.ErrVisualNotFound", err)
	}
	// An adapter with no store cannot answer, and does not dress that up as a
	// caller's refusal.
	if _, err := (APIVisualStore{}).ListVisuals(f.ctx, f.project, f.conv); err == nil || errors.Is(err, api.ErrVisualNotFound) {
		t.Errorf("ListVisuals without a store err = %v, want the wiring error", err)
	}
}

// TestAPIVisualStoreReadServesStaleness is ADR-0097 § 4's read half through the
// mount seam: after the turn-end flip, the API's own GetVisual answers carry
// `stale: true` on the flipped revision and `false` on its untouched sibling —
// the flag travels unchanged through the adapter, because the flip and the read
// share the one stored answer and neither package recomputes it.
func TestAPIVisualStoreReadServesStaleness(t *testing.T) {
	f := visSetup(t)
	a := APIVisualStore{S: f.store()}

	turn1 := f.visTurn(t)
	doc, _, err := a.PublishVisual(f.ctx, f.project, f.conv, turn1, visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	_, _, err = a.PublishVisual(f.ctx, f.project, f.conv, turn1, visNoRefs("No refs"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(no refs): %v", err)
	}
	turn2 := f.visTurn(t)

	n, err := f.store().MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2,
		[]string{"internal/api/auth.go"})
	if err != nil || n != 1 {
		t.Fatalf("MarkStaleForChangedPaths = (%d, %v), want (1, nil)", n, err)
	}

	gotDoc, rev, err := a.GetVisual(f.ctx, f.project, doc.ID, 0)
	if err != nil {
		t.Fatalf("GetVisual: %v", err)
	}
	if !rev.Stale || !gotDoc.HeadStale {
		t.Error("the API read of the flipped head does not serve head_stale=true")
	}
	listed, err := a.ListVisuals(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals: %v", err)
	}
	found := false
	for _, d := range listed {
		if d.ID == doc.ID {
			found = true
			if !d.HeadStale {
				t.Error("the API list does not serve head_stale=true")
			}
		}
	}
	if !found {
		t.Error("the API list omitted the flipped document")
	}
	revs, err := a.ListRevisionSummaries(f.ctx, f.project, doc.ID)
	if err != nil || len(revs) != 1 || !revs[0].Stale {
		t.Errorf("the API revision list = %+v (err %v), want the one row serving stale=true", revs, err)
	}
}
