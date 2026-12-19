package postgres

// ADR-0097 § 3's storage, tested on a real PostgreSQL: a publish that lands a
// document, its revision 1 and its journal row in one transaction; a revise
// that is a compare-and-swap rather than a blind overwrite; a body that is
// canonicalised, then redacted, then re-parsed before the row — so that what a
// `\u` escape could hide is checked in the form the column actually holds; a
// write that refuses when the publishing turn's lease is not live; reads that
// carry their project scope in their own WHERE; and a rollback that drops the
// two tables in the order the rows depend on.
//
// The fixture is migM2Fixture's (org, project, profile, user) with a
// conversation from migM2Conversation, plus a worker row, and turns written by
// hand in the state a real claim produces — leased, owned, deadline in the
// future, fencing token from the sequence — because every write here now
// refuses a turn that does not hold a live lease. A conversation carries at most
// one non-terminal turn, so the fixture closes the turn it leased last before it
// leases the next one (visTurn); two writers racing one document therefore
// race as two calls of one turn, which is the race ADR-0097 § 2's 409 is about.
// Cleanup is registered after the fixture's so it runs first (t.Cleanup is
// LIFO): the outbox, then the visual documents (which cascade their revisions),
// before the fixture deletes the turns the document rows reference.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/visuals"
	"github.com/dbirks/communication/internal/worker"
)

// visFixture is the conversation the tests publish into, plus the cleanup that
// keeps migM2Fixture's own deletes from tripping the FKs this feature adds.
type visFixture struct {
	pool         *pgxpool.Pool
	ctx          context.Context
	worker       string
	project      string
	user         string
	conv         string
	turns        []string
	openTurn     map[string]string // conversation -> the turn currently holding a lease
	otherProject string            // a second real project, for the cross-project reads
	otherConv    string
}

func visSetup(t *testing.T) *visFixture {
	t.Helper()
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)

	// The worker row comes first, so its cleanup is registered first and runs
	// last: it deletes the turns it owns, and a visual document still points at
	// the turn that published it until the visual cleanup below has run.
	workerID := migM2Worker(t, ctx, pool, "vis")
	projectID, userID, profileID := migM2Fixture(t, ctx, pool)
	conv := migM2Conversation(t, ctx, pool, projectID, userID, profileID, "visuals")

	// A second real project with a chat of its own, for the cross-project reads:
	// a document of THIS project must not be readable, listable or markable
	// through it, and a random uuid would prove less than another tenant's row
	// does. Its cleanup is registered after migM2Fixture's, so it runs first.
	otherProject := visOtherProject(t, ctx, pool, projectID, userID)

	t.Cleanup(func() {
		bg := context.Background()
		for _, p := range []string{projectID, otherProject} {
			for _, q := range []string{
				`DELETE FROM outbox WHERE global_seq IN (SELECT global_seq FROM domain_events WHERE project_id = $1)`,
				`DELETE FROM visual_documents WHERE project_id = $1`,
				`DELETE FROM conversation_turns WHERE conversation_id IN
				     (SELECT id FROM conversations WHERE project_id = $1)`,
				`DELETE FROM permission_requests WHERE conversation_id IN
				     (SELECT id FROM conversations WHERE project_id = $1)`,
				`DELETE FROM conversation_control WHERE conversation_id IN
				     (SELECT id FROM conversations WHERE project_id = $1)`,
				`DELETE FROM domain_events WHERE conversation_id IN
				     (SELECT id FROM conversations WHERE project_id = $1)`,
				`DELETE FROM conversations WHERE project_id = $1`,
				`DELETE FROM projects WHERE id = $1`,
			} {
				if _, err := pool.Exec(bg, q, p); err != nil {
					t.Errorf("visual cleanup %q: %v", q, err)
				}
			}
		}
	})
	otherConv := migM2Conversation(t, ctx, pool, otherProject, userID, profileID, "visuals-other-project")
	return &visFixture{
		pool: pool, ctx: ctx, worker: workerID, project: projectID, user: userID, conv: conv,
		otherProject: otherProject, otherConv: otherConv,
		openTurn: map[string]string{},
	}
}

// visOtherProject seeds the second tenant: one project in the same organization,
// named after the first so two runs against one database cannot decide each
// other's outcome, and cleaned up by visSetup's own callback rather than
// migM2Fixture's.
func visOtherProject(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID, userID string) string {
	t.Helper()
	var org, token string
	if err := pool.QueryRow(ctx, `SELECT organization_id::text, slug FROM projects WHERE id = $1::uuid`, projectID).
		Scan(&org, &token); err != nil {
		t.Fatalf("read the fixture project: %v", err)
	}
	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO projects (organization_id, slug, name, created_by)
		VALUES ($1::uuid, $2 || '-other', 'Visuals other tenant', $3::uuid) RETURNING id::text`,
		org, token, userID).Scan(&id); err != nil {
		t.Fatalf("insert the other project: %v", err)
	}
	return id
}

// visTurn leases one turn of the fixture's conversation and returns its id,
// closing the turn it leased last (a chat holds one live turn at a time).
func (f *visFixture) visTurn(t *testing.T) string {
	t.Helper()
	return f.leaseTurn(t, f.conv)
}

// leaseTurn writes the turn exactly as the claim's UPDATE does
// (internal/store/postgres/turns.go's trnClaimSQL): status leased, a worker, a
// deadline 30 s out, and a fencing token drawn from the same sequence. Hand-
// drawing a live turn instead would test the fixture's imagination rather than
// the state a publisher really arrives with.
func (f *visFixture) leaseTurn(t *testing.T, conv string) string {
	t.Helper()
	f.closeTurn(t, conv)
	var id string
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO conversation_turns
		    (conversation_id, prompt, submitted_by, status, worker_id, lease_expires_at, fencing_token)
		VALUES ($1::uuid, $2, $3::uuid, 'leased', $4::uuid,
		        now() + make_interval(secs => 30), nextval('conversation_turn_fencing_seq'))
		RETURNING id::text`,
		conv, fmt.Sprintf("visual turn %d", len(f.turns)), f.user, f.worker).Scan(&id); err != nil {
		t.Fatalf("insert leased turn: %v", err)
	}
	f.turns = append(f.turns, id)
	f.openTurn[conv] = id
	return id
}

// closeTurn completes the conversation's live turn, the way a worker's
// completion does, so the next lease fits the one-active-turn index. A turn this
// closed is what a stale visual token looks like to the store.
func (f *visFixture) closeTurn(t *testing.T, conv string) {
	t.Helper()
	id, ok := f.openTurn[conv]
	if !ok {
		return
	}
	delete(f.openTurn, conv)
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE conversation_turns SET status = 'completed', finished_at = now()
		WHERE id = $1::uuid`, id); err != nil {
		t.Fatalf("close turn %s: %v", id, err)
	}
}

// expireTurn kills a live turn's lease without changing its status: the dead
// lease ADR-0097 Verification 3 says must not survive to a later write.
func (f *visFixture) expireTurn(t *testing.T, id string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE conversation_turns SET lease_expires_at = now() - make_interval(secs => 1)
		WHERE id = $1::uuid`, id); err != nil {
		t.Fatalf("expire turn %s: %v", id, err)
	}
}

// failTurn drives a live turn to a terminal status a worker reported.
func (f *visFixture) failTurn(t *testing.T, id string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE conversation_turns SET status = 'failed', finished_at = now(), stop_reason = 'refusal'
		WHERE id = $1::uuid`, id); err != nil {
		t.Fatalf("fail turn %s: %v", id, err)
	}
}

// visProfileID answers the fixture conversation's agent profile.

func (f *visFixture) store() *VisualStore { return &VisualStore{Pool: f.pool} }

// visGraph is one valid graph body: two nodes, one dashed proposed edge, and a
// ref into the code it claims — the shape the validator exists to police.
func visGraph(title, label string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"` + title +
		`","graph":{"kind":"flow","nodes":[{"id":"a","label":"` + label +
		`","state":"existing","refs":[{"path":"internal/api/auth.go","line":42}]},` +
		`{"id":"b","label":"Store","state":"proposed"}],` +
		`"edges":[{"id":"a-b","from":"a","to":"b","state":"proposed"}]}}`)
}

// visTree is one valid tree body: the same document, another lens.
func visTree(title string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"tree","title":"` + title +
		`","tree":{"root":"communication","entries":[{"path":"internal/visuals","type":"dir","state":"added"}]}}`)
}

// noRedact is the redactor of a turn that materialized no secrets: it hands
// back what it was given and counts nothing.
func noRedact(s string) (string, int) { return s, 0 }

// TestVisualPublishAndRead is the happy path and the journal obligation at once:
// publish writes document + revision 1 + `visual.created`, and what GetVisual
// returns at the head is the body that was published.
func TestVisualPublishAndRead(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)

	body := visGraph("Checkout flow", "Login")
	doc, count, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, body, noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if count != 0 {
		t.Errorf("redaction count = %d, want 0 (nothing materialized, nothing to scrub)", count)
	}
	if doc.ID == "" || doc.HeadRevision != 1 || doc.Lens != "graph" || doc.Title != "Checkout flow" {
		t.Errorf("published doc = %+v, want head 1, lens graph, title from the body", doc)
	}
	if doc.CreatedAt.IsZero() || doc.UpdatedAt.IsZero() {
		t.Errorf("timestamps = %v/%v, want both stamped by the database", doc.CreatedAt, doc.UpdatedAt)
	}

	// Head and revision 1 are the same read here, and revision 0 must mean head.
	for _, rev := range []int{0, 1} {
		got, gotRev, err := s.GetVisual(f.ctx, f.project, doc.ID, rev)
		if err != nil {
			t.Fatalf("GetVisual(revision %d): %v", rev, err)
		}
		if gotRev.Revision != 1 || got.HeadRevision != 1 {
			t.Errorf("GetVisual(%d): rev %d of head %d, want 1 of 1", rev, gotRev.Revision, got.HeadRevision)
		}
		if !json.Valid(gotRev.Body) {
			t.Errorf("stored body is not JSON: %s", gotRev.Body)
		}
		if gotRev.TurnID != strings.ToLower(turn) && gotRev.TurnID != turn {
			t.Errorf("revision turn = %s, want the publishing turn %s", gotRev.TurnID, turn)
		}
		if gotRev.Stale {
			t.Error("a fresh revision reads stale")
		}
	}

	// The event exists, carries the summary, and does not carry the body.
	env := visEventRow(t, f, 1)
	if env["type"] != events.TypeVisualCreated {
		t.Errorf("event type = %v, want %s", env["type"], events.TypeVisualCreated)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(env["payload"]), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload["document_id"] != doc.ID || payload["revision"] != float64(1) ||
		payload["title"] != "Checkout flow" || payload["conversation_id"] != doc.ConversationID {
		t.Errorf("payload = %v, want document_id, conversation_id, revision 1 and title", payload)
	}
	if _, ok := payload["body"]; ok {
		t.Errorf("payload carries a body member: %v", payload)
	}
	if payload["redaction_count"] != float64(0) {
		t.Errorf("payload redaction_count = %v, want 0 journalled with the row", payload["redaction_count"])
	}
	if strings.Contains(env["payload"], "Login") {
		t.Errorf("the event payload repeats the visual body: %s", env["payload"])
	}
}

// visEventRow reads the n-th journal row of this fixture's conversation.
func visEventRow(t *testing.T, f *visFixture, n int) map[string]string {
	t.Helper()
	var typ, payload string
	if err := f.pool.QueryRow(f.ctx, `
		SELECT type, payload::text FROM domain_events
		WHERE conversation_id = $1::uuid ORDER BY global_seq OFFSET $2 LIMIT 1`,
		f.conv, n-1).Scan(&typ, &payload); err != nil {
		t.Fatalf("journal row %d: %v", n, err)
	}
	return map[string]string{"type": typ, "payload": payload}
}

// TestVisualReviseCAS is the whole point of the head pointer: the right base
// appends, the stale base answers ErrVisualConflict and writes nothing, and the
// loser's document keeps the head it already had.
func TestVisualReviseCAS(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	head, next, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visGraph("Checkout flow", "Login + refresh"), noRedact)
	if err != nil {
		t.Fatalf("ReviseVisual(base 1): %v", err)
	}
	// The int a write returns is the redaction count (what else would a writer
	// journal it for), and the revision it created is the document's new head.
	if next != 0 {
		t.Errorf("returned redaction count = %d, want 0 (this turn materialized nothing)", next)
	}
	if head.HeadRevision != 2 {
		t.Errorf("head after a revise from base 1 = %d, want 2", head.HeadRevision)
	}
	if _, rev2, err := s.GetVisual(f.ctx, f.project, doc.ID, 2); err != nil || rev2.Revision != 2 {
		t.Errorf("GetVisual(2) = rev %d, err %v; want revision 2", rev2.Revision, err)
	}

	// The stale base: the error is ErrVisualConflict, and the error itself names
	// the head the caller should have read.
	_, _, err = s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visGraph("Checkout flow", "Ignored"), noRedact)
	if !errors.Is(err, ErrVisualConflict) {
		t.Fatalf("stale base err = %v, want ErrVisualConflict", err)
	}
	if !strings.Contains(err.Error(), "head is 2") {
		t.Errorf("conflict err = %v, want it to name the current head", err)
	}

	// Nothing was written by the loser: still two revisions, still one revised
	// event, and no row carrying the body the loser tried to store.
	var revs int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid`, doc.ID).Scan(&revs); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if revs != 2 {
		t.Errorf("revisions after the lost CAS = %d, want 2", revs)
	}
	var ignored int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid AND body::text LIKE '%Ignored%'`,
		doc.ID).Scan(&ignored); err != nil {
		t.Fatalf("count loser body: %v", err)
	}
	if ignored != 0 {
		t.Errorf("the loser's body was stored %d times, want 0", ignored)
	}
	if n := visCountEvents(t, f, events.TypeVisualRevised); n != 1 {
		t.Errorf("%s rows = %d, want 1 (the loser appended nothing)", events.TypeVisualRevised, n)
	}

	// Revision 1 is still the body it was, byte for byte after jsonb.
	_, rev1, err := s.GetVisual(f.ctx, f.project, doc.ID, 1)
	if err != nil {
		t.Fatalf("GetVisual(1): %v", err)
	}
	if !strings.Contains(string(rev1.Body), `"Login"`) {
		t.Errorf("revision 1 body = %s, want the original label", rev1.Body)
	}
}

// TestVisualRevisedEventCarriesNoBody is ADR-0097 § 3's rule for the second of
// the two types: the revised row names the document, the revision and the title,
// and never the body it just wrote — a subscriber that journals every frame must
// not become a second copy of the diagram.
func TestVisualRevisedEventCarriesNoBody(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t),
		visGraph("Checkout flow", "Login + refresh"), noRedact); err != nil {
		t.Fatalf("ReviseVisual: %v", err)
	}

	env := visLatestEvent(t, f, events.TypeVisualRevised)
	if env["type"] != events.TypeVisualRevised {
		t.Fatalf("event type = %v, want %s", env["type"], events.TypeVisualRevised)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(env["payload"]), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload["document_id"] != doc.ID || payload["revision"] != float64(2) ||
		payload["project_id"] != f.project || payload["lens"] != "graph" {
		t.Errorf("payload = %v, want document_id, project_id, revision 2 and lens", payload)
	}
	if _, ok := payload["body"]; ok {
		t.Errorf("payload carries a body member: %v", payload)
	}
	if strings.Contains(env["payload"], "Login + refresh") {
		t.Errorf("the revised payload repeats the body it journalled: %s", env["payload"])
	}
	if payload["redaction_count"] != float64(0) {
		t.Errorf("payload redaction_count = %v, want 0 journalled on the revise path too", payload["redaction_count"])
	}
}

func visCountEvents(t *testing.T, f *visFixture, typ string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM domain_events WHERE conversation_id = $1::uuid AND type = $2`,
		f.conv, typ).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", typ, err)
	}
	return n
}

// TestVisualReviseRaceIsSerialized is the CAS under a real race: two writers,
// one base, and exactly one of them allowed to move the head.
func TestVisualReviseRaceIsSerialized(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	// One live turn, two calls. ADR-0016's one-active-turn index means the two
	// revisers of one document in one chat cannot be two turns — a second live
	// turn of the same conversation does not exist — so the race this test needs
	// is the one the route really sees: an agent issuing two `revise` calls in
	// the same turn, both against base 1.
	turn := f.visTurn(t)
	var wg sync.WaitGroup
	results := make([]error, 2)
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, _, results[i] = s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, turn,
				visGraph("Checkout flow", fmt.Sprintf("Winner %d", i)), noRedact)
		}(i)
	}
	close(start)
	wg.Wait()

	wins := 0
	for _, err := range results {
		if err == nil {
			wins++
			continue
		}
		if !errors.Is(err, ErrVisualConflict) {
			t.Fatalf("racer err = %v, want nil or ErrVisualConflict", err)
		}
	}
	if wins != 1 {
		t.Errorf("winners = %d, want exactly 1 (results %v)", wins, results)
	}
	var revs int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid`, doc.ID).Scan(&revs); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if revs != 2 {
		t.Errorf("revisions after the race = %d, want 2 (the race wrote exactly one)", revs)
	}
	if n := visCountEvents(t, f, events.TypeVisualRevised); n != 1 {
		t.Errorf("%s rows = %d, want 1", events.TypeVisualRevised, n)
	}
}

// TestVisualLensIsFixed is ADR-0097 § 4's first lens rule read as a store rule:
// a document keeps its lens, so a graph revision cannot arrive as a tree.
func TestVisualLensIsFixed(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	got, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visTree("Checkout flow"), noRedact)
	if !errors.Is(err, ErrVisualLensMismatch) {
		t.Fatalf("err = %v, want ErrVisualLensMismatch", err)
	}
	if !strings.Contains(err.Error(), "lens") {
		t.Errorf("err = %v, want it to name the lens rule it refused on", err)
	}
	// The refusal comes back with the document it refused against, not a hole:
	// the route answers 422 about a document the agent can still see, and the
	// CAS miss next to it already returns the live head.
	if got.ID != doc.ID || got.Lens != "graph" || got.HeadRevision != 1 {
		t.Errorf("refused revise returned %+v, want the head document it refused on", got)
	}
	var head int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT head_revision FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&head); err != nil {
		t.Fatalf("read head: %v", err)
	}
	if head != 1 {
		t.Errorf("head after the refused revise = %d, want 1", head)
	}
	// And the same body again against the same base, with its lens honoured,
	// still works: the refusal was the lens, not the document.
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visGraph("Checkout flow", "Refresh"), noRedact); err != nil {
		t.Errorf("a same-lens revise after the refused one: %v", err)
	}
}

// TestVisualRedactionBeforeRow is ADR-0097 § 3's defence in depth: the redactor
// runs before the row, the marker is what lands in the column, the count is what
// the caller gets back AND what the journal carries, and the title on the
// document row is the redacted one — title is a property of the stored body, so
// a secret in a title must not survive into the list reads either.
func TestVisualRedactionBeforeRow(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)
	body := visGraph("Checkout s3cr3t flow", "token s3cr3t value")

	doc, count, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, body,
		func(s string) (string, int) { return strings.ReplaceAll(s, "s3cr3t", "[REDACTED]"), 2 })
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if count != 2 {
		t.Errorf("redaction count = %d, want 2", count)
	}
	if doc.Title != "Checkout [REDACTED] flow" {
		t.Errorf("document title = %q, want the title of the redacted body", doc.Title)
	}
	_, rev, err := s.GetVisual(f.ctx, f.project, doc.ID, 0)
	if err != nil {
		t.Fatalf("GetVisual: %v", err)
	}
	if strings.Contains(string(rev.Body), "s3cr3t") {
		t.Errorf("the secret survived into the stored body: %s", rev.Body)
	}
	if !strings.Contains(string(rev.Body), "[REDACTED]") {
		t.Errorf("the stored body has no redaction marker: %s", rev.Body)
	}

	// "The count of replacements is journalled" is only a control if a test reads
	// it back from the journal: every other case here publishes with a redactor
	// that counts nothing, so a payload that hardcoded 0 would keep this test
	// green without the count ever travelling.
	payloads := visPayloads(t, f, events.TypeVisualCreated)
	if len(payloads) != 1 {
		t.Fatalf("%s rows = %d, want 1", events.TypeVisualCreated, len(payloads))
	}
	if payloads[0]["redaction_count"] != float64(2) {
		t.Errorf("journalled redaction_count = %v, want 2", payloads[0]["redaction_count"])
	}
	if strings.Contains(visPayloadRow(t, f, events.TypeVisualCreated), "s3cr3t") {
		t.Error("the journal payload carries the secret it counted")
	}
}

// TestVisualCanonicalBeforeRedact is the same rule tested on the text a jsonb
// column really holds. `\u0063` decodes to `c` when the value is written, so a
// secret spelled with an escape walk straight through a scrubber that only saw
// the request bytes: the column, and every read of it, carried the plaintext the
// scrubber was supposed to have replaced.
func TestVisualCanonicalBeforeRedact(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)

	var seen string
	redact := func(s string) (string, int) {
		seen = s
		return strings.ReplaceAll(s, "s3cr3t", "[REDACTED]"), 1
	}
	body := visGraph("Checkout flow", `token s3\u0063r3t value`)
	if strings.Contains(string(body), "s3cr3t") {
		t.Fatal("the fixture is not the escape trick it is meant to be")
	}

	doc, count, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, body, redact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if count != 1 {
		t.Errorf("redaction count = %d, want 1: the scrubber missed the escaped secret", count)
	}
	// The scrubber was shown canonical text: no escape sequences left for it to
	// miss, and the `<`/`>` of a label written as HTML anyway.
	if strings.Contains(seen, `\u`) {
		t.Errorf("the redactor was handed text that still carried escapes: %s", seen)
	}
	_, rev, err := s.GetVisual(f.ctx, f.project, doc.ID, 0)
	if err != nil {
		t.Fatalf("GetVisual: %v", err)
	}
	if strings.Contains(string(rev.Body), "s3cr3t") || strings.Contains(string(rev.Body), `\u0063`) {
		t.Errorf("an escaped secret survived into the stored body: %s", rev.Body)
	}
	if !strings.Contains(string(rev.Body), "[REDACTED]") {
		t.Errorf("the stored body has no redaction marker: %s", rev.Body)
	}
	// And the same shape aimed at a credential is refused rather than laundered:
	// ADR-0097 § 3's "refused rather than laundered" has to mean the escaped
	// spelling too, because that is the spelling the column stores.
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t),
		visGraph("Checkout flow", `\u0063ot_`+strings.Repeat("a", 43)), noRedact); !errors.Is(err, ErrVisualCarriesToken) {
		t.Errorf("an escaped cot_ token err = %v, want ErrVisualCarriesToken", err)
	}
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t),
		visGraph("Checkout flow", `cot\u005f`+strings.Repeat("b", 43)), noRedact); !errors.Is(err, ErrVisualCarriesToken) {
		t.Errorf("an escaped separator inside a cot_ token err = %v, want ErrVisualCarriesToken", err)
	}
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t),
		visGraph("Checkout flow", `v\u0069s_`+strings.Repeat("c", 43)), noRedact); !errors.Is(err, ErrVisualCarriesToken) {
		t.Errorf("an escaped vis_ token err = %v, want ErrVisualCarriesToken", err)
	}
	if n := visCountEvents(t, f, events.TypeVisualCreated); n != 1 {
		t.Errorf("%s rows after the escaped-token refusals = %d, want the one publish that worked", events.TypeVisualCreated, n)
	}
}

// TestVisualCapRecheckedAfterRedaction is ADR-0097 § 3's "re-checked by the store
// adapter at insert": `[REDACTED]` is longer than the secret it replaces, so a
// body that fit before the scrubber ran can arrive over the limit — and the row
// must not be written for all that. The refusal has to be the size refusal: the
// fixture is built so every field is still legal after the markers land, because
// a body that merely became *invalid* in redaction is caught by the re-parse and
// would leave this test green with the cap check deleted.
func TestVisualCapRecheckedAfterRedaction(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	body := visGrowthBody(90)
	hits := strings.Count(string(body), visGrowthSecret)
	if len(body) > visuals.MaxBytes {
		t.Fatalf("fixture is %d bytes over 90 nodes, want one that fits under the %d-byte cap",
			len(body), visuals.MaxBytes)
	}
	// The marker is 4 bytes longer than the secret, so this is the size the
	// redactor's output must reach for the test to be about the cap at all.
	if grown := len(body) + 4*hits; grown <= visuals.MaxBytes {
		t.Fatalf("fixture grows to %d bytes, want it over the %d-byte cap", grown, visuals.MaxBytes)
	}

	_, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), body,
		func(s string) (string, int) {
			return strings.ReplaceAll(s, visGrowthSecret, "[REDACTED]"), hits
		})
	if err == nil {
		t.Fatal("a body that grew over the cap in redaction was stored")
	}
	if !strings.Contains(err.Error(), "bytes") || !strings.Contains(err.Error(), "after redaction") {
		t.Errorf("err = %v, want the post-redaction size refusal", err)
	}
	if strings.Contains(err.Error(), "refused") {
		t.Errorf("err = %v, want the size refusal, not a validator refusal about a field the markers broke", err)
	}

	var docs int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_documents WHERE project_id = $1::uuid`, f.project).Scan(&docs); err != nil {
		t.Fatalf("count documents: %v", err)
	}
	if docs != 0 {
		t.Errorf("documents after the oversize refusal = %d, want 0", docs)
	}
}

// visGrowthSecret is the value visGrowthBody repeats and the test's redactor
// replaces with `[REDACTED]`, four bytes longer than the six it eats.
const visGrowthSecret = "s3cr3t"

// visGrowthBody is a valid graph document of `nodeCount` nodes whose every ref
// path is the secret repeated as often as four bytes of growth per copy leaves
// room for: every path is 290 bytes raw and 450 after the markers land, inside
// the 512-byte path limit, so the grown document is legal apart from its size.
// That is what makes the store's own size re-check the only thing that can
// refuse it.
func visGrowthBody(nodeCount int) []byte {
	seg := strings.TrimRight(strings.Repeat(visGrowthSecret+"-", 40), "-")
	node := func(i int) string {
		refs := make([]string, 0, 8)
		for r := 0; r < 8; r++ {
			refs = append(refs, fmt.Sprintf(`{"path":"notes/%s-%d.md"}`, seg, r))
		}
		return fmt.Sprintf(`{"id":"n%03d","label":"Node","state":"existing","refs":[%s]}`,
			i, strings.Join(refs, ","))
	}
	nodes := make([]string, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		nodes = append(nodes, node(i))
	}
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"Growth","graph":{"kind":"flow","nodes":[` +
		strings.Join(nodes, ",") + `]}}`)
}

// visLatestEvent reads the newest journal row of one type in this fixture's
// conversation — the row a write appended last, which is the one a test of a
// second publish or a revise has to look at.
func visLatestEvent(t *testing.T, f *visFixture, typ string) map[string]string {
	t.Helper()
	var payload string
	if err := f.pool.QueryRow(f.ctx, `
		SELECT payload::text FROM domain_events
		WHERE conversation_id = $1::uuid AND type = $2
		ORDER BY global_seq DESC LIMIT 1`, f.conv, typ).Scan(&payload); err != nil {
		t.Fatalf("latest %s row: %v", typ, err)
	}
	return map[string]string{"type": typ, "payload": payload}
}

// visPayloads reads this fixture's journal payloads of one type, oldest first.
func visPayloads(t *testing.T, f *visFixture, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, row := range visPayloadRows(t, f, typ) {
		var payload map[string]any
		if err := json.Unmarshal([]byte(row), &payload); err != nil {
			t.Fatalf("%s payload is not JSON: %v", typ, err)
		}
		out = append(out, payload)
	}
	return out
}

// visPayloadRow reads the payload of the first journal row of one type.
func visPayloadRow(t *testing.T, f *visFixture, typ string) string {
	t.Helper()
	rows := visPayloadRows(t, f, typ)
	if len(rows) == 0 {
		t.Fatalf("no %s row in this fixture's journal", typ)
	}
	return rows[0]
}

func visPayloadRows(t *testing.T, f *visFixture, typ string) []string {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `
		SELECT payload::text FROM domain_events
		WHERE conversation_id = $1::uuid AND type = $2 ORDER BY global_seq`, f.conv, typ)
	if err != nil {
		t.Fatalf("read %s payloads: %v", typ, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan %s payload: %v", typ, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %s payloads: %v", typ, err)
	}
	return out
}

// TestVisualRefusedBodyWritesNothing is the other half of "the parse is the
// boundary": a body that fails visuals.Parse — including one that only fails
// because redaction broke it — leaves no document, no revision and no event.
func TestVisualRefusedBodyWritesNothing(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	cases := []struct {
		name    string
		body    []byte
		redact  func(string) (string, int)
		wantErr string
	}{
		{"not JSON at all", []byte(`{not json`), noRedact, "refused"},
		{"wrong schema", []byte(`{"schema":"visual-doc/v9","lens":"graph","title":"x","graph":{"kind":"flow","nodes":[]}}`), noRedact, "refused"},
		{"unknown field", []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"x","script":"<b>hi</b>","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing"}]}}`), noRedact, "refused"},
		{"absolute path in a ref", visGraph("Checkout flow", "Login"), func(s string) (string, int) {
			return strings.ReplaceAll(s, "internal/api/auth.go", "/etc/passwd"), 1
		}, "refused"},
		// Redaction that eats the structure: the scrubber is allowed to break a
		// body, and the re-parse is what stops the broken body reaching a row.
		{"redaction broke the JSON", visGraph("Checkout flow", "s3cr3t"), func(s string) (string, int) {
			return strings.ReplaceAll(s, "}", ""), 1
		}, "refused"},
		{"over the cap", append(visGraph("Checkout flow", "Login"), []byte(strings.Repeat(" ", visuals.MaxBytes+1))...), noRedact, "bytes"},
		// ADR-0097 § 3: a live credential in a body is refused rather than
		// laundered through the scrubber into a stored diagram.
		{"a cot_ token in the body", visGraph("Checkout flow", "cot_"+strings.Repeat("a", 43)), noRedact, "token"},
		{"a vis_ token in the body", visGraph("Checkout flow", "vis_"+strings.Repeat("b", 43)), noRedact, "token"},
		// The same credentials with their first letters spelled as `\u` escapes:
		// jsonb decodes them on the way in, so a check on the request bytes alone
		// lets the stored column carry the token.
		{"an escaped cot_ token", visGraph("Checkout flow", `\u0063ot_`+strings.Repeat("a", 43)), noRedact, "token"},
		{"an escaped vis_ token", visGraph("Checkout flow", `v\u0069s_`+strings.Repeat("b", 43)), noRedact, "token"},
	}
	for _, tc := range cases {
		_, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), tc.body, tc.redact)
		if err == nil {
			t.Errorf("%s: PublishVisual accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.wantErr)
			continue
		}
		if tc.wantErr == "token" && !errors.Is(err, ErrVisualCarriesToken) {
			t.Errorf("%s: err = %v, want it to be ErrVisualCarriesToken (a route maps it to 400)", tc.name, err)
		}
		if strings.Contains(err.Error(), strings.Repeat("a", 16)) || strings.Contains(err.Error(), strings.Repeat("b", 16)) {
			t.Errorf("%s: the refusal echoed the credential it refused: %v", tc.name, err)
		}
	}

	var docs int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_documents WHERE project_id = $1::uuid`, f.project).Scan(&docs); err != nil {
		t.Fatalf("count documents: %v", err)
	}
	if docs != 0 {
		t.Errorf("documents after the refusals = %d, want 0", docs)
	}
	if n := visCountEvents(t, f, events.TypeVisualCreated); n != 0 {
		t.Errorf("%s rows after the refusals = %d, want 0 (no row, no event, either way)", events.TypeVisualCreated, n)
	}

	// A revise refused for the same reason moves nothing.
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), []byte(`{"schema":"nope"}`), noRedact); err == nil {
		t.Error("ReviseVisual accepted an invalid body")
	} else {
		var head int
		if err := f.pool.QueryRow(f.ctx,
			`SELECT head_revision FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&head); err != nil {
			t.Fatalf("read head: %v", err)
		}
		if head != 1 {
			t.Errorf("head after the refused revise = %d, want 1", head)
		}
	}
}

// TestVisualListOrder is the "Shows" rail's read: newest activity first, and a
// revise is activity.
func TestVisualListOrder(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	first, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("First", "A"), noRedact)
	if err != nil {
		t.Fatalf("publish first: %v", err)
	}
	second, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visTree("Second"), noRedact)
	if err != nil {
		t.Fatalf("publish second: %v", err)
	}
	// Both publishes can land in one now(); the revise, in its own transaction
	// a moment later, cannot, so this is what makes the expected order the one
	// the database produced rather than one assumed from a fast clock.
	time.Sleep(20 * time.Millisecond)
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, first.ID, 1, f.visTurn(t), visGraph("First", "B"), noRedact); err != nil {
		t.Fatalf("revise first: %v", err)
	}

	list, err := s.ListVisuals(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("listed %d documents, want 2", len(list))
	}
	if list[0].ID != first.ID || list[1].ID != second.ID {
		t.Errorf("order = [%s(%s) %s(%s)], want the revised document first",
			list[0].ID, list[0].UpdatedAt, list[1].ID, list[1].UpdatedAt)
	}
	if list[0].HeadRevision != 2 {
		t.Errorf("listed head_revision = %d, want 2 (the list reads the pointer, not a cached count)", list[0].HeadRevision)
	}
	if list[0].Lens != "graph" || list[1].Lens != "tree" {
		t.Errorf("listed lenses = %q/%q, want graph/tree from the documents", list[0].Lens, list[1].Lens)
	}
	if list[0].Title != "First" || list[1].Title != "Second" {
		t.Errorf("listed titles = %q/%q, want the bodies' own titles", list[0].Title, list[1].Title)
	}

	// Another conversation's chat sees none of this: the list is per chat.
	other := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, visProfileID(t, f), "other chat")
	otherList, err := s.ListVisuals(f.ctx, f.project, other)
	if err != nil {
		t.Fatalf("ListVisuals(other): %v", err)
	}
	if len(otherList) != 0 {
		t.Errorf("other conversation listed %d documents, want 0", len(otherList))
	}
}

func visProfileID(t *testing.T, f *visFixture) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(f.ctx,
		`SELECT agent_profile_id::text FROM conversations WHERE id = $1::uuid`, f.conv).Scan(&id); err != nil {
		t.Fatalf("read the fixture's profile: %v", err)
	}
	return id
}

// TestVisualMarkStale is the cached answer ADR-0097 § 4 computes on read: the
// flag is the only thing a staleness write may touch, it is per revision, and it
// leaves the document's updated_at alone — a refresh is not activity.
func TestVisualMarkStale(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visGraph("Checkout flow", "Refresh"), noRedact); err != nil {
		t.Fatalf("ReviseVisual: %v", err)
	}

	var before time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&before); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}

	if err := s.MarkStale(f.ctx, f.project, doc.ID, 1); err != nil {
		t.Fatalf("MarkStale(1): %v", err)
	}
	_, rev1, err := s.GetVisual(f.ctx, f.project, doc.ID, 1)
	if err != nil {
		t.Fatalf("GetVisual(1): %v", err)
	}
	if !rev1.Stale {
		t.Error("revision 1 still reads fresh after MarkStale")
	}
	_, rev2, err := s.GetVisual(f.ctx, f.project, doc.ID, 2)
	if err != nil {
		t.Fatalf("GetVisual(2): %v", err)
	}
	if rev2.Stale {
		t.Error("MarkStale(1) also marked revision 2; staleness is per revision")
	}
	var after time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&after); err != nil {
		t.Fatalf("re-read updated_at: %v", err)
	}
	if !after.Equal(before) {
		t.Errorf("document updated_at moved %v -> %v; a staleness refresh must not reorder the Shows rail", before, after)
	}

	// An unknown revision, or a document that does not exist, is ErrNotFound —
	// the same answer every other read in this package gives.
	if err := s.MarkStale(f.ctx, f.project, doc.ID, 9); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkStale(unknown revision) err = %v, want ErrNotFound", err)
	}
	if err := s.MarkStale(f.ctx, f.project, visRandomUUID(), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkStale(unknown document) err = %v, want ErrNotFound", err)
	}
}

// TestVisualUnknownAndForeignReads is the read side's honesty: a document id
// that is not one, a revision the history does not hold, and a turn of another
// conversation all answer the same way, with nothing written.
func TestVisualUnknownAndForeignReads(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	if _, _, err := s.GetVisual(f.ctx, f.project, visRandomUUID(), 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetVisual(unknown) err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, visRandomUUID(), visGraph("x", "y"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("PublishVisual(unknown turn) err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.PublishVisual(f.ctx, f.project, visRandomUUID(), f.visTurn(t), visGraph("x", "y"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("PublishVisual(unknown conversation) err = %v, want ErrNotFound", err)
	}

	// A turn that lives in a different conversation of the same project cannot
	// publish into this one. Live, because a dead lease is refused earlier and
	// for a different reason — this case is about the conversation fence.
	other := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, visProfileID(t, f), "other chat")
	otherTurn := f.leaseTurn(t, other)
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, otherTurn, visGraph("x", "y"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("PublishVisual(turn of another conversation) err = %v, want ErrNotFound", err)
	}

	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("x", "y"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	if _, _, err := s.GetVisual(f.ctx, f.project, doc.ID, 7); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetVisual(revision 7 of a 1-revision document) err = %v, want ErrNotFound", err)
	}
	// The revise path checks the same fence, after the head.
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, otherTurn, visGraph("x", "z"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReviseVisual(turn of another conversation) err = %v, want ErrNotFound", err)
	}
}

// TestVisualDeadLeaseWritesNothing is the store half of ADR-0097 Verification 3
// ("a token minted for turn N cannot revise after turn N's lease dies") and of
// the ADR's fail-closed list: a turn that failed, was completed, or whose lease
// expired writes no revision, moves no head, and appends no event.
func TestVisualDeadLeaseWritesNothing(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual on a live turn: %v", err)
	}

	// The lease dies mid-turn: the worker is gone, the token outlived the lease
	// it was minted against, and a write arriving now is what the fence exists
	// for.
	f.expireTurn(t, turn)
	_, _, err = s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, turn, visGraph("Checkout flow", "AfterTheLeaseDied"), noRedact)
	if !errors.Is(err, worker.ErrLeaseLost) {
		t.Fatalf("ReviseVisual on an expired lease err = %v, want worker.ErrLeaseLost", err)
	}

	// A completed turn cannot publish either, and neither can a failed one: the
	// status the write checks is the row's, not the caller's word.
	f.closeTurn(t, f.conv)
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, visGraph("x", "y"), noRedact); !errors.Is(err, worker.ErrLeaseLost) {
		t.Errorf("PublishVisual on a completed turn err = %v, want worker.ErrLeaseLost", err)
	}
	dead := f.visTurn(t)
	f.failTurn(t, dead)
	if _, _, err := s.PublishVisual(f.ctx, f.project, f.conv, dead, visGraph("x", "y"), noRedact); !errors.Is(err, worker.ErrLeaseLost) {
		t.Errorf("PublishVisual on a failed turn err = %v, want worker.ErrLeaseLost", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, dead, visGraph("Checkout flow", "z"), noRedact); !errors.Is(err, worker.ErrLeaseLost) {
		t.Errorf("ReviseVisual on a failed turn err = %v, want worker.ErrLeaseLost", err)
	}

	// Nothing any of those writes attempted is there: one revision, the head it
	// started at, no body the refusals named, and no revised event — "a row never
	// without its event" cuts both ways.
	var revs, head int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid`, doc.ID).Scan(&revs); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`SELECT head_revision FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&head); err != nil {
		t.Fatalf("read head: %v", err)
	}
	if revs != 1 || head != 1 {
		t.Errorf("after the refused writes: %d revisions, head %d; want 1 and 1", revs, head)
	}
	var landed int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions
		 WHERE document_id = $1::uuid AND (body::text LIKE '%AfterTheLeaseDied%' OR body::text LIKE '%failed%')`,
		doc.ID).Scan(&landed); err != nil {
		t.Fatalf("count refused bodies: %v", err)
	}
	if landed != 0 {
		t.Errorf("a refused write's body reached the column %d times, want 0", landed)
	}
	if n := visCountEvents(t, f, events.TypeVisualRevised); n != 0 {
		t.Errorf("%s rows after the dead-lease refusals = %d, want 0", events.TypeVisualRevised, n)
	}

	// And the same document, with a turn that really holds a lease, still works:
	// the refusal was the lease, not the document.
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visGraph("Checkout flow", "LiveAgain"), noRedact); err != nil {
		t.Errorf("ReviseVisual on a fresh lease: %v", err)
	}
}

// TestVisualReadsAreProjectScoped is ADR-0097 Security's cross-project rule read
// at the layer it has to hold: the project scope is in the statement that reads
// or marks the row, so another project's read answers 404 and marks nothing
// rather than reading the row and letting the caller throw it away.
func TestVisualReadsAreProjectScoped(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Ours", "Ours"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	if _, _, err := s.GetVisual(f.ctx, f.otherProject, doc.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetVisual(another project) err = %v, want ErrNotFound", err)
	}
	list, err := s.ListVisuals(f.ctx, f.otherProject, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals(another project): %v", err)
	}
	if len(list) != 0 {
		t.Errorf("another project listed %d of this conversation's documents, want 0", len(list))
	}
	if err := s.MarkStale(f.ctx, f.otherProject, doc.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkStale(another project) err = %v, want ErrNotFound", err)
	}
	_, rev, err := s.GetVisual(f.ctx, f.project, doc.ID, 1)
	if err != nil {
		t.Fatalf("GetVisual(own project): %v", err)
	}
	if rev.Stale {
		t.Error("MarkStale from another project marked this project's revision")
	}

	// The mirror direction, with a real document in the other project rather than
	// a guessed id: this project's scope cannot read it either, and the scope is
	// no wall for the project that owns the document.
	otherDoc, _, err := s.PublishVisual(f.ctx, f.otherProject, f.otherConv,
		f.leaseTurn(t, f.otherConv), visGraph("Theirs", "Theirs"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual in the other project: %v", err)
	}
	if _, _, err := s.GetVisual(f.ctx, f.project, otherDoc.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetVisual(this project) of another project's document err = %v, want ErrNotFound", err)
	}
	if own, err := s.ListVisuals(f.ctx, f.otherProject, f.otherConv); err != nil || len(own) != 1 {
		t.Errorf("the owning project listed %+v, err %v; want its one document", own, err)
	}

	// A malformed id is a bad request, not an empty chat.
	if _, err := s.ListVisuals(f.ctx, f.project, "not-a-uuid"); !errors.Is(err, ErrVisualBadID) {
		t.Errorf("ListVisuals(malformed conversation) err = %v, want ErrVisualBadID", err)
	}
	if _, err := s.ListVisuals(f.ctx, "", f.conv); !errors.Is(err, ErrVisualBadID) {
		t.Errorf("ListVisuals(malformed project) err = %v, want ErrVisualBadID", err)
	}
}

func visRandomUUID() string { return genUUID() }

// TestVisualMigration00043RollsBack applies 00043, drops it, and re-applies it:
// the two tables and the profile flag are gone between, nothing of 00042's is
// disturbed, and the Down really does drop revisions before documents (a
// documents-first drop would fail on the revisions' foreign key).
func TestVisualMigration00043RollsBack(t *testing.T) {
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	// Whatever the assertions below decide, the schema ends migrated.
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})

	shapes := func(want bool) {
		t.Helper()
		checks := []struct {
			what string
			sql  string
		}{
			{"visual_documents", `SELECT count(*) FROM pg_class WHERE relname = 'visual_documents' AND relkind = 'r'`},
			{"visual_revisions", `SELECT count(*) FROM pg_class WHERE relname = 'visual_revisions' AND relkind = 'r'`},
			{"the conversation index", `SELECT count(*) FROM pg_indexes
				WHERE tablename = 'visual_documents' AND indexname = 'visual_documents_project_conversation_idx'`},
			{"agent_profiles.visuals_enabled", `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'agent_profiles' AND column_name = 'visuals_enabled'`},
		}
		for _, c := range checks {
			var n int
			if err := db.QueryRowContext(ctx, c.sql).Scan(&n); err != nil {
				t.Fatalf("check %s: %v", c.what, err)
			}
			if (n > 0) != want {
				t.Errorf("%s present = %v, want %v", c.what, n > 0, want)
			}
		}
	}
	// The foreign keys say what the migration wrote: a conversation delete takes
	// its documents and their revisions with it (ON DELETE CASCADE on the two
	// ownership columns and on document_id), and a turn delete does not silently
	// take the document that names it — the turn outlives the diagram about it.
	fkeys := func() {
		t.Helper()
		for _, table := range []string{"visual_documents", "visual_revisions"} {
			rows, err := db.QueryContext(ctx, `
				SELECT a.attname, c.confdeltype
				FROM pg_constraint c
				JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
				WHERE c.contype = 'f' AND c.conrelid = $1::regclass`, table)
			if err != nil {
				t.Fatalf("read %s foreign keys: %v", table, err)
			}
			defer rows.Close()
			found := map[string]string{}
			for rows.Next() {
				var col, del string
				if err := rows.Scan(&col, &del); err != nil {
					t.Fatalf("scan %s foreign key: %v", table, err)
				}
				found[col] = del
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("read %s foreign keys: %v", table, err)
			}
			rows.Close()
			want := map[string]string{"project_id": "c", "conversation_id": "c", "created_by_turn_id": "a"}
			if table == "visual_revisions" {
				want = map[string]string{"document_id": "c", "turn_id": "a"}
			}
			for col, wantType := range want {
				got, ok := found[col]
				if !ok {
					t.Errorf("%s carries no foreign key on %s", table, col)
					continue
				}
				if got != wantType {
					t.Errorf("%s.%s on-delete = %q, want %q (c = CASCADE, a = NO ACTION)", table, col, got, wantType)
				}
			}
		}
	}

	present := func(want bool) {
		t.Helper()
		shapes(want)
		if want {
			fkeys()
		}
	}
	present(true)

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 42); err != nil {
		t.Fatalf("goose down to 42: %v", err)
	}
	present(false)

	if err := Migrate(ctx, url); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	present(true)

	// The re-applied column is what the ADR promises a team deployment: NOT
	// NULL, default false, so no existing profile changed behavior and no
	// writer can leave the flag unset.
	var notNull bool
	var def string
	if err := db.QueryRowContext(ctx, `
		SELECT a.attnotnull, COALESCE(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = 'agent_profiles'::regclass AND a.attname = 'visuals_enabled'`).
		Scan(&notNull, &def); err != nil {
		t.Fatalf("read visuals_enabled: %v", err)
	}
	if !notNull {
		t.Error("visuals_enabled is nullable, want NOT NULL (an unset flag is an unanswered opt-in)")
	}
	if def != "false" {
		t.Errorf("visuals_enabled default = %q, want false", def)
	}
}

// TestVisualMigration00043Shape reads the schema instead of trusting the file:
// the closed vocabularies are CHECKs, a revision key is a key, and the two
// cascade directions are the ones the migration wrote — a conversation delete
// takes its documents and their history, a turn delete does not take the
// document that only remembers it.
func TestVisualMigration00043Shape(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn, visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	// The store's own insert is the fixture; everything below is raw SQL
	// against it, because these are the constraints the store relies on and
	// does not itself write.
	f.pool.Exec(f.ctx, `
		INSERT INTO visual_revisions (document_id, revision, body, turn_id)
		VALUES ($1::uuid, 2, '{}'::jsonb, $2::uuid)`, doc.ID, turn)

	if _, err := f.pool.Exec(f.ctx, `
		INSERT INTO visual_revisions (document_id, revision, body, turn_id)
		VALUES ($1::uuid, 2, '{}'::jsonb, $2::uuid)`, doc.ID, turn); err == nil {
		t.Error("a second row for (document, revision) 2 was accepted; the history has no key")
	} else if code := migPgCode(t, err); code != "23505" {
		t.Errorf("duplicate revision code = %s, want 23505", code)
	}

	for _, bad := range []struct {
		name, col string
		value     any
	}{
		{"a third lens", "lens", "sequence"},
		{"an empty title", "title", ""},
		{"a 201-character title", "title", strings.Repeat("t", 201)},
	} {
		_, err := f.pool.Exec(f.ctx,
			"UPDATE visual_documents SET "+bad.col+" = $2 WHERE id = $1::uuid", doc.ID, bad.value)
		if err == nil {
			t.Errorf("%s accepted", bad.name)
			continue
		}
		if code := migPgCode(t, err); code != "23514" {
			t.Errorf("%s code = %s, want 23514", bad.name, code)
		}
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE visual_documents SET head_revision = 0 WHERE id = $1::uuid`, doc.ID); err == nil {
		t.Error("head_revision 0 accepted; a document with no revisions is a lie")
	} else if code := migPgCode(t, err); code != "23514" {
		t.Errorf("head_revision 0 code = %s, want 23514", code)
	}
	// The profile flag's NOT NULL is a column fact, not a store convention: a
	// write that names it null is refused, so "the flag is missing" cannot be a
	// state the token mint has to guess about.
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = NULL WHERE id = $1::uuid`, visProfileID(t, f)); err == nil {
		t.Error("visuals_enabled NULL accepted; an unset opt-in is an unanswered question")
	} else if code := migPgCode(t, err); code != "23502" {
		t.Errorf("visuals_enabled NULL code = %s, want 23502", code)
	}

	// A turn delete is refused while a document remembers it: history does not
	// silently lose the row it names, and the turn outlives the diagram about
	// it. The consequence, which every fixture here has to live with, is that
	// the removal order of a conversation is documents, then turns, then the
	// conversation — the same obligation artifacts and workspaces already place
	// on a teardown, and the reason visSetup's cleanup deletes visual_documents
	// before migM2Fixture's cleanup touches conversation_turns.
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM conversation_turns WHERE id = $1::uuid`, turn); err == nil {
		t.Error("deleting the turn a visual document names was accepted")
	} else if code := migPgCode(t, err); code != "23503" {
		t.Errorf("turn delete code = %s, want 23503", code)
	}
	var flag bool
	if err := f.pool.QueryRow(f.ctx,
		`SELECT visuals_enabled FROM agent_profiles WHERE id = $1::uuid`, visProfileID(t, f)).Scan(&flag); err != nil {
		t.Fatalf("read the seeded profile's flag: %v", err)
	}
	if flag {
		t.Error("the seeded team profile reads visuals_enabled = true; ADR-0097 § 2 defaults it off")
	}

	// Removing the document takes its whole history with it (ON DELETE CASCADE
	// on document_id): a revision row cannot exist as an orphan, so "an
	// append-only history of a document nobody can name" is unrepresentable.
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM visual_documents WHERE id = $1::uuid`, doc.ID); err != nil {
		t.Fatalf("delete the document: %v", err)
	}
	var left int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid`, doc.ID).Scan(&left); err != nil {
		t.Fatalf("count orphaned revisions: %v", err)
	}
	if left != 0 {
		t.Errorf("revisions left after the document delete = %d, want 0 (ON DELETE CASCADE down the chain)", left)
	}
}

// TestVisualReviseIsScopedByTheGrantIsTheLockStatement is ADR-0097 Security read
// literally: the caller's project and conversation sit in the WHERE of the statement
// that locks the document row, so a document the grant does not reach is the same
// miss as an unknown id — nothing is locked, nothing is read, nothing is written.
// The route's own scope check picks the answer it shows (403 or 404); this is the
// check that decides whether another tenant's row was ever touched.
func TestVisualReviseIsScopedByTheGrantIsTheLockStatement(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	// A real document of another project, not a random uuid: the id is right and
	// the grant is wrong, which is the case that matters.
	otherTurn := f.leaseTurn(t, f.otherConv)
	foreign, _, err := s.PublishVisual(f.ctx, f.otherProject, f.otherConv, otherTurn,
		visGraph("Elsewhere flow", "Not yours"), noRedact)
	if err != nil {
		t.Fatalf("publish into the other project: %v", err)
	}

	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, foreign.ID, 1,
		f.visTurn(t), visGraph("Elsewhere flow", "Written in"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("revise through another project's grant err = %v, want ErrNotFound", err)
	}
	var head, revs int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT head_revision FROM visual_documents WHERE id = $1::uuid`, foreign.ID).Scan(&head); err != nil {
		t.Fatalf("read the foreign head: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_revisions WHERE document_id = $1::uuid`, foreign.ID).Scan(&revs); err != nil {
		t.Fatalf("count the foreign revisions: %v", err)
	}
	if head != 1 || revs != 1 {
		t.Errorf("foreign document = head %d / %d revisions, want the 1/1 it was: the refused write touched nothing",
			head, revs)
	}

	// A document of this project in a chat the grant does not name is the same
	// miss at this layer, and the same answer: the store does not get to confirm
	// which of the two the caller meant.
	sibling := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, visProfileID(t, f), "sibling chat")
	own := f.leaseTurn(t, sibling)
	doc, _, err := s.PublishVisual(f.ctx, f.project, sibling, own, visGraph("Sibling flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("publish into the sibling chat: %v", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, own,
		visGraph("Sibling flow", "Login + refresh"), noRedact); !errors.Is(err, ErrNotFound) {
		t.Errorf("revise through another conversation's grant err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.ReviseVisual(f.ctx, f.project, sibling, doc.ID, 1, own,
		visGraph("Sibling flow", "Login + refresh"), noRedact); err != nil {
		t.Errorf("the same revise through the grant that does reach it: %v", err)
	}
}

// TestVisualLensMismatchIsASentinel is the store half of the 422: a revise that
// changes the lens is refused with a name of its own, so a route maps a rule
// instead of guessing at an unclassified error and answering 500.
func TestVisualLensMismatchIsASentinel(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}

	got, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, 1, f.visTurn(t), visTree("Checkout flow"), noRedact)
	if !errors.Is(err, ErrVisualLensMismatch) {
		t.Fatalf("lens change err = %v, want ErrVisualLensMismatch", err)
	}
	// It is not a compare-and-swap miss: telling the agent to rebase onto an
	// unmoved head would send it away to retry a write that will fail again.
	if errors.Is(err, ErrVisualConflict) {
		t.Errorf("lens refusal also reads as ErrVisualConflict: %v", err)
	}
	if got.ID != doc.ID || got.Lens != "graph" || got.HeadRevision != 1 {
		t.Errorf("refused revise returned %+v, want the document it refused on", got)
	}
}

// TestVisualListIsCappedAtTheDocumentedMax is api/openapi.yaml's `maxItems: 200`
// on VisualList enforced by the statement rather than by the caller's restraint: a
// 201-document conversation must not answer a body that violates the schema it is
// served under, and what it drops is the oldest activity, not the newest.
func TestVisualListIsCappedAtTheDocumentedMax(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	turn := f.visTurn(t)

	// Rows written by hand: the cap is a read rule, and 201 publishes would each
	// need a turn of their own to say the same thing about a SELECT.
	if _, err := f.pool.Exec(f.ctx, `
		INSERT INTO visual_documents
			(project_id, conversation_id, created_by_turn_id, title, lens, head_revision, updated_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, 'bulk ' || g, 'graph', 1,
		       now() - make_interval(mins => g)
		FROM generate_series (1, 201) g`, f.project, f.conv, turn); err != nil {
		t.Fatalf("seed 201 documents: %v", err)
	}

	docs, err := s.ListVisuals(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals: %v", err)
	}
	if len(docs) != visListLimit {
		t.Fatalf("list length = %d, want the documented max of %d", len(docs), visListLimit)
	}
	if docs[0].Title != "bulk 1" || docs[len(docs)-1].Title != "bulk 200" {
		t.Errorf("list ends = %q … %q, want the newest 200 (bulk 1 first, bulk 201 cut)",
			docs[0].Title, docs[len(docs)-1].Title)
	}
	if !docs[0].UpdatedAt.After(docs[len(docs)-1].UpdatedAt) {
		t.Error("the capped list is not newest-first")
	}
}

// TestVisualRevisionSummaries is the read the browser's revision switcher needs in
// one round trip (ADR-0097 § 2): every revision of one document, ascending, with no
// bodies in it, inside the project that owns the document — and the staleness flag
// it carries is the stored one, which MarkStale writes and, today, nothing else
// does (see the deferral recorded on MarkStale and in ADR-0097 § 4).
func TestVisualRevisionSummaries(t *testing.T) {
	f := visSetup(t)
	s := f.store()
	doc, _, err := s.PublishVisual(f.ctx, f.project, f.conv, f.visTurn(t), visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual: %v", err)
	}
	for i, label := range []string{"Login + refresh", "Login + refresh + retry"} {
		if _, _, err := s.ReviseVisual(f.ctx, f.project, f.conv, doc.ID, i+1,
			f.visTurn(t), visGraph("Checkout flow", label), noRedact); err != nil {
			t.Fatalf("revise to %s: %v", label, err)
		}
	}

	revs, err := s.ListRevisionSummaries(f.ctx, f.project, doc.ID)
	if err != nil {
		t.Fatalf("ListRevisionSummaries: %v", err)
	}
	if len(revs) != 3 {
		t.Fatalf("history = %+v, want three revisions", revs)
	}
	for i, r := range revs {
		if r.Revision != i+1 {
			t.Errorf("revisions[%d] = %d, want %d (ascending from the publish)", i, r.Revision, i+1)
		}
		if r.CreatedAt.IsZero() {
			t.Errorf("revisions[%d].created_at is zero; a switcher labels its rows with it", i)
		}
		if r.Stale {
			t.Errorf("revisions[%d].stale = true, want false: nothing computes the flag yet", i)
		}
	}

	// The project scope is in the statement: another tenant's read of this
	// document's history is the same miss every other read here gives.
	if _, err := s.ListRevisionSummaries(f.ctx, f.otherProject, doc.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("ListRevisionSummaries(through another project) err = %v, want ErrNotFound", err)
	}
	if _, err := s.ListRevisionSummaries(f.ctx, f.project, visRandomUUID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("ListRevisionSummaries(unknown document) err = %v, want ErrNotFound", err)
	}

	// MarkStale is the flag's only writer, and it writes the flag alone: the body
	// of an immutable revision is the same bytes after the flip, and the document's
	// updated_at does not move, because recomputing a cached answer is not activity.
	var bodyBefore string
	var headUpdatedBefore time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT body::text FROM visual_revisions WHERE document_id = $1::uuid AND revision = 2`,
		doc.ID).Scan(&bodyBefore); err != nil {
		t.Fatalf("read revision 2: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&headUpdatedBefore); err != nil {
		t.Fatalf("read the document's updated_at: %v", err)
	}
	if err := s.MarkStale(f.ctx, f.project, doc.ID, 2); err != nil {
		t.Fatalf("MarkStale: %v", err)
	}
	revs, err = s.ListRevisionSummaries(f.ctx, f.project, doc.ID)
	if err != nil {
		t.Fatalf("ListRevisionSummaries after the flip: %v", err)
	}
	if !revs[1].Stale || revs[0].Stale || revs[2].Stale {
		t.Errorf("history after MarkStale(2) = %+v, want only revision 2 stale", revs)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.project, doc.ID, 2); err != nil || !rev.Stale {
		t.Errorf("GetVisual(2) after the flip = stale %v, err %v; a read serves the stored flag", rev.Stale, err)
	}
	var bodyAfter string
	var headUpdatedAfter time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT body::text FROM visual_revisions WHERE document_id = $1::uuid AND revision = 2`,
		doc.ID).Scan(&bodyAfter); err != nil {
		t.Fatalf("re-read revision 2: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at FROM visual_documents WHERE id = $1::uuid`, doc.ID).Scan(&headUpdatedAfter); err != nil {
		t.Fatalf("re-read the document's updated_at: %v", err)
	}
	if bodyAfter != bodyBefore {
		t.Error("MarkStale changed an immutable body")
	}
	if !headUpdatedAfter.Equal(headUpdatedBefore) {
		t.Errorf("document updated_at moved %v → %v: refreshing a rail must not reorder it",
			headUpdatedBefore, headUpdatedAfter)
	}
}

// visNoRefs is one valid graph body whose every node carries no ref at all:
// the shape ADR-0097 § 4 names as unflipeable — with no path to intersect, no
// turn can make it stale.
func visNoRefs(title string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"` + title +
		`","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing"}]}}`)
}

// TestVisualMarkStaleForChangedPaths is ADR-0097 § 4's flip as the worker calls
// it at turn end: ONE statement that takes the turn's changed paths and marks
// stale the conversation's revisions an earlier turn wrote. Every assertion here
// is a different arm of that one statement — the ref intersect (graph refs and
// tree entries both match, a no-ref document cannot), the earlier-turn ordering
// (this turn's own publish survives the flip of the paths it moved), the
// conversation and project fences (a flip names one chat and touches no other),
// the idempotence that makes a retry free, and the cap that makes a monster
// manifest bounded rather than fatal.
func TestVisualMarkStaleForChangedPaths(t *testing.T) {
	f := visSetup(t)
	s := f.store()

	// The earlier turn: one graph (refs internal/api/auth.go), one tree
	// (entry internal/visuals), one no-ref graph, and one graph on a path
	// the cap test pushes past the limit.
	turn1 := f.visTurn(t)
	docG, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn1, visGraph("Checkout flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(graph): %v", err)
	}
	docT, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn1, visTree("Folder view"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(tree): %v", err)
	}
	docN, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn1, visNoRefs("No refs"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(no refs): %v", err)
	}
	docB, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn1,
		[]byte(`{"schema":"visual-doc/v1","lens":"tree","title":"Beyond the cap","tree":{"root":"communication","entries":[{"path":"beyond.txt","type":"file","state":"changed"}]}}`),
		noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(beyond): %v", err)
	}

	// The flipping turn: later than every publish above, and itself the author
	// of one more revision over the same path — the same-turn case the ADR's
	// wording exists to exclude.
	turn2 := f.visTurn(t)
	docSame, _, err := s.PublishVisual(f.ctx, f.project, f.conv, turn2, visGraph("Checkout flow v2", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(same turn): %v", err)
	}

	// The no-op arms answer first, cheaply and without an error: an empty path
	// set never reaches the statement, and a well-formed turn that is not a
	// row flips nothing (the flip's WHERE reads the turn, it does not trust it).
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, nil); err != nil || n != 0 {
		t.Errorf("empty paths = (%d, %v), want (0, nil) as a no-op", n, err)
	}
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, visRandomUUID(), []string{"internal/api/auth.go"}); err != nil || n != 0 {
		t.Errorf("unknown flip turn = (%d, %v), want (0, nil): no turn row, no answer about its time", n, err)
	}

	// The intersect: one changed path matches the graph's ref and nothing else.
	// The tree, the no-ref graph and the same-turn publish all survive the call.
	n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2,
		[]string{"internal/api/auth.go", "untracked/elsewhere.go", ""})
	if err != nil {
		t.Fatalf("MarkStaleForChangedPaths: %v", err)
	}
	if n != 1 {
		t.Errorf("flipped %d revisions, want exactly 1", n)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.project, docG.ID, 1); err != nil || !rev.Stale {
		t.Errorf("the ref-matched revision reads stale %v (err %v), want stale: the flag IS the flip's answer", rev.Stale, err)
	}
	list, err := s.ListVisuals(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("ListVisuals after flip: %v", err)
	}
	headStale := make(map[string]bool, len(list))
	for _, d := range list {
		headStale[d.ID] = d.HeadStale
	}
	if !headStale[docG.ID] {
		t.Error("the list does not expose head_stale=true after MarkStaleForChangedPaths")
	}
	if headStale[docT.ID] {
		t.Error("the list exposes head_stale=true for an untouched head")
	}
	for _, tc := range []struct{ what, id string }{
		{"tree (no intersecting entry)", docT.ID},
		{"no-ref graph (cannot be made stale)", docN.ID},
		{"same-turn publish (a turn does not stale its own diagram)", docSame.ID},
	} {
		if _, rev, err := s.GetVisual(f.ctx, f.project, tc.id, 0); err != nil || rev.Stale {
			t.Errorf("%s reads stale %v (err %v), want fresh", tc.what, rev.Stale, err)
		}
	}

	// Idempotence: a retried flip marks nothing twice and unmarks nothing once.
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, []string{"internal/api/auth.go"}); err != nil || n != 0 {
		t.Errorf("second flip = (%d, %v), want (0, nil): already-stale rows stay stale", n, err)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.project, docG.ID, 1); err != nil || !rev.Stale {
		t.Errorf("the retried flip un-marked the revision (stale %v, err %v)", rev.Stale, err)
	}

	// The other lens intersects too: the tree's entry path is a ref.
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, []string{"internal/visuals"}); err != nil || n != 1 {
		t.Errorf("tree flip = (%d, %v), want (1, nil)", n, err)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.project, docT.ID, 1); err != nil || !rev.Stale {
		t.Errorf("the tree revision reads stale %v (err %v), want stale", rev.Stale, err)
	}

	// The cap: 5000 paths are the whole statement, and a match past the cap is
	// truncated away rather than widening the statement. The SAME call also
	// proves dedupe and empty-drop cost nothing: the matching path is the 5001st
	// name, behind 5000 distinct dummies.
	filler := make([]string, 0, visStaleMaxPaths+1)
	for i := 0; i < visStaleMaxPaths; i++ {
		filler = append(filler, fmt.Sprintf("filler/%05d.txt", i))
	}
	filler = append(filler, "beyond.txt")
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, filler); err != nil || n != 0 {
		t.Errorf("over-cap flip = (%d, %v), want (0, nil): the tail past the cap is truncated, not consulted", n, err)
	}
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, append([]string{"beyond.txt"}, filler...)); err != nil || n != 1 {
		t.Errorf("in-cap flip = (%d, %v), want (1, nil)", n, err)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.project, docB.ID, 1); err != nil || !rev.Stale {
		t.Errorf("the in-cap revision reads stale %v (err %v), want stale", rev.Stale, err)
	}

	// The conversation fence: an earlier-turn document of the OTHER
	// conversation, flipped through this chat's turn, reads fresh — and the
	// project fence is the same statement's other column: this project's flip
	// names no other tenant's document.
	otherTurn := f.leaseTurn(t, f.otherConv)
	docOther, _, err := s.PublishVisual(f.ctx, f.otherProject, f.otherConv, otherTurn, visGraph("Foreign flow", "Login"), noRedact)
	if err != nil {
		t.Fatalf("PublishVisual(other conversation): %v", err)
	}
	if n, err := s.MarkStaleForChangedPaths(f.ctx, f.project, f.conv, turn2, []string{"internal/api/auth.go"}); err != nil || n != 0 {
		t.Errorf("cross-conversation flip = (%d, %v), want (0, nil)", n, err)
	}
	if _, rev, err := s.GetVisual(f.ctx, f.otherProject, docOther.ID, 1); err != nil || rev.Stale {
		t.Errorf("the other conversation's revision reads stale %v (err %v), want fresh", rev.Stale, err)
	}

	// A malformed triple is the same ErrNotFound every scoped read here gives:
	// the flip refuses before it touches the statement.
	if _, err := s.MarkStaleForChangedPaths(f.ctx, "not-a-uuid", f.conv, turn2, []string{"x"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("malformed project err = %v, want ErrNotFound", err)
	}

	// The rail agrees with the row: the cached answers the revision list
	// carries are the flipped ones, and the flip moved no document's
	// updated_at — recomputing an advisory flag is not activity.
	var moved time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at FROM visual_documents WHERE id = $1::uuid`, docG.ID).Scan(&moved); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	revs, err := s.ListRevisionSummaries(f.ctx, f.project, docG.ID)
	if err != nil {
		t.Fatalf("ListRevisionSummaries: %v", err)
	}
	if len(revs) != 1 || !revs[0].Stale {
		t.Errorf("summaries = %+v, want the one revision reading stale", revs)
	}
}
