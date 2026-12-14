package postgres

// ADR-0097 § 3's scan for the visuals writes, on a real PostgreSQL and through the
// routes serve mounts. The point of this file is the sentence serve used to carry —
// "the publishing conversation's materialized secrets are scrubbed out of the body
// before the row exists" — proven rather than claimed: a diagram that repeats a
// value its own turn was handed is stored with the marker, the row reports the
// replacement, and a replica that cannot open the value refuses the write instead
// of storing it.
//
// The delivery travels through `RecordMaterialization`, which is the exact insert
// UnitSecrets.Materialize makes once a value is in the unit (secrets.go:741): what
// the scan reads is the ledger, so the test writes the ledger the way production
// does and then asks the scanner what it says. The keyring is secKeyring's, the
// secret is created through CreateSecret (the same sealed write path the API uses),
// and the fixture conversation, its opted-in profile and its live leased turn are
// visuals_tokens_test.go's.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/secrets"
)

const crsvSentinel = "ghp_conversationScanSentinel0123456"

// crsvFixture is the visuals-token fixture plus the secret write path, one worker
// and the ledger row's own facts.
type crsvFixture struct {
	f        *visTokFixture
	store    *SecretStore
	workerID string
	orgID    string
	slug     func(string) string
}

func crsvSetup(t *testing.T) *crsvFixture {
	t.Helper()
	f := visTokSetup(t)
	f.optIn(t)
	ctx := f.ctx
	var org string
	if err := f.pool.QueryRow(ctx, `SELECT organization_id::text FROM projects WHERE id = $1::uuid`,
		f.project).Scan(&org); err != nil {
		t.Fatalf("read the fixture project's organization: %v", err)
	}
	// CreateSecret asks the role question the gated API asks, and the fixture's own
	// membership is a contributor's, so this is an upsert rather than an insert.
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO memberships (project_id, user_id, role)
		VALUES ($1::uuid, $2::uuid, 'maintainer')
		ON CONFLICT (project_id, user_id) DO UPDATE SET role = 'maintainer'`,
		f.project, f.user); err != nil {
		t.Fatalf("grant maintainer: %v", err)
	}
	x := &crsvFixture{
		f:        f,
		store:    &SecretStore{Pool: f.pool, Keys: secKeyring(t)},
		workerID: migM2Worker(t, ctx, f.pool, "crsv"),
		orgID:    org,
		slug:     func(label string) string { return "crsv-" + migFixtureToken(t) + "-" + label },
	}
	t.Cleanup(func() {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM secret_materializations WHERE project_id = $1`,
			`DELETE FROM secret_mounts WHERE project_id = $1`,
			`DELETE FROM secret_versions WHERE secret_id IN
				(SELECT id FROM secret_metadata WHERE project_id = $1)`,
			`DELETE FROM secret_metadata WHERE project_id = $1`,
			`DELETE FROM visual_revisions WHERE document_id IN
				(SELECT id FROM visual_documents WHERE project_id = $1)`,
			`DELETE FROM visual_documents WHERE project_id = $1`,
		} {
			if _, err := f.pool.Exec(bg, q, f.project); err != nil {
				t.Errorf("conversation secret cleanup %q: %v", q, err)
			}
		}
	})
	return x
}

// deliver creates one secret and records its delivery to one turn, which is the
// state a unit that was handed the value is in.
func (x *crsvFixture) deliver(t *testing.T, label, value, turnID string) string {
	t.Helper()
	caller := Caller{UserID: x.f.user, OrganizationID: x.orgID}
	secret, err := x.store.CreateSecret(x.f.ctx, caller, x.f.project, NewSecret{
		Slug: x.slug(label), Purpose: "conversation visuals scan fixture", DeliveryMode: "env",
		Profiles: []string{x.f.profile}, Value: []byte(value),
	})
	if err != nil {
		t.Fatalf("CreateSecret(%s): %v", label, err)
	}
	if _, err := x.store.RecordMaterialization(x.f.ctx, NewSecretMaterialization{
		SecretID: secret.ID, SecretVersion: secret.CurrentVersion,
		OrganizationID: x.orgID, ProjectID: x.f.project, TurnID: turnID, WorkerID: x.workerID,
		DeliveryMode: "env", Target: "CRSV_" + strings.ToUpper(label),
	}, events.SecretMaterializedPayload{
		SecretID: secret.ID, ProjectID: x.f.project, Slug: secret.Slug,
		Version: secret.CurrentVersion, DeliveryMode: "env", EnvName: "CRSV_" + strings.ToUpper(label),
		Lifecycle: "turn", Mode: "env", TurnID: turnID,
		PolicyDigest: m4Digest("policy/" + label),
	}); err != nil {
		t.Fatalf("record materialization %s: %v", label, err)
	}
	return secret.ID
}

// crsvServer mounts the routes THROUGH THE ONE CONSTRUCTOR serve calls:
// postgres.APIVisualsDeps. Passing nil keys is how a keyring-less replica is
// modelled — the ledger still names the value, the scan still refuses, and the only
// honest answer is 503 with no row. A test that assembled its own VisualsDeps would
// prove something about itself rather than about the mount.
func (x *crsvFixture) server(t *testing.T, keys bool) *api.Server {
	t.Helper()
	var kr secrets.KeyProvider
	if keys {
		kr = x.store.Keys
	}
	srv := api.New(api.Config{ReplicaName: "r", Version: "dev", PublicURL: "http://localhost:8080"},
		nil, nil, nil)
	api.RegisterVisuals(srv, APIVisualsDeps(x.f.pool, kr, APIConversationStore{S: &CnvStore{Pool: x.f.pool}}))
	return srv
}

// crsvBearerCall sends one request carrying a visuals token.
func crsvBearerCall(t *testing.T, srv *api.Server, token, method, path string, body any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// TestConversationSecretValuesScansItsOwnConversationOnly is the correlation rule:
// what one chat held is scanned for that chat's writes, and a value delivered to a
// different conversation of the same project does not travel with the scan.
func TestConversationSecretValuesScansItsOwnConversationOnly(t *testing.T) {
	x := crsvSetup(t)
	f := x.f
	other := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, f.profile, "the other chat")
	otherTurn := crsvLeaseTurn(t, x, other)

	x.deliver(t, "own", crsvSentinel, f.turn)
	x.deliver(t, "elsewhere", "ghp_otherConversationValue-fedcba987654", otherTurn)

	values, err := (&ConversationSecretValues{Pool: f.pool, Secrets: x.store}).Values(f.ctx, f.project, f.conv)
	if err != nil {
		t.Fatalf("Values: %v", err)
	}
	if len(values) != 1 || string(values[0]) != crsvSentinel {
		t.Fatalf("Values = %q, want exactly this conversation's own delivered value", firstRunes(values))
	}
	// The other conversation's scan finds its own and not this one's.
	others, err := (&ConversationSecretValues{Pool: f.pool, Secrets: x.store}).Values(f.ctx, f.project, other)
	if err != nil {
		t.Fatalf("Values(other): %v", err)
	}
	if len(others) != 1 || string(others[0]) == crsvSentinel {
		t.Fatalf("Values(other) = %q, want the other conversation's value alone", firstRunes(others))
	}
	// A conversation with no delivery is a fact and not a failure, and the hook it
	// gets is nil so the store reports redaction_count 0.
	quiet := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, f.profile, "no secrets here")
	redact, wipe, err := (&ConversationSecretValues{Pool: f.pool, Secrets: x.store}).Redactor(f.ctx, f.project, quiet)
	if err != nil {
		t.Fatalf("Redactor(quiet conversation): %v", err)
	}
	defer wipe()
	if redact != nil {
		t.Error("Redactor returned a hook for a conversation the ledger says holds nothing")
	}
	_ = crsvLeaseTurn(t, x, quiet)
}

// TestVisualsPublishStoresTheConversationSecretRedacted is the claim made true
// through the HTTP surface: a body that repeats a value this conversation was
// handed lands as [REDACTED], the revision reports the replacement, and the read
// serves what was stored rather than what was sent.
func TestVisualsPublishStoresTheConversationSecretRedacted(t *testing.T) {
	x := crsvSetup(t)
	f := x.f
	x.deliver(t, "own", crsvSentinel, f.turn)

	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	srv := x.server(t, true)
	code, body := crsvBearerCall(t, srv, token, "POST", "/api/v1/visuals/publish", map[string]any{
		"conversation_id": f.conv, "body": json.RawMessage(visGraphLeaking(crsvSentinel)),
	})
	if code != 201 {
		t.Fatalf("publish through the real mount: %d %s", code, body)
	}
	var out struct {
		Document struct {
			ID string `json:"id"`
		} `json:"document"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode the publish answer: %v (%s)", err, body)
	}

	// The column AND its event: ADR-0097 § 3 journals the count, so a body that was
	// scrubbed has to be provably scrubbed in both places the write touches.
	var stored string
	if err := f.pool.QueryRow(f.ctx,
		`SELECT body::text FROM visual_revisions WHERE document_id = $1::uuid AND revision = 1`,
		out.Document.ID).Scan(&stored); err != nil {
		t.Fatalf("read the stored revision: %v", err)
	}
	var count int
	if err := f.pool.QueryRow(f.ctx, `
		SELECT (payload->>'redaction_count')::int FROM domain_events
		 WHERE type = 'visual.created' AND payload->>'document_id' = $1::text
		   AND (payload->>'revision')::int = 1`, out.Document.ID).Scan(&count); err != nil {
		t.Fatalf("read the visual.created event: %v", err)
	}
	if strings.Contains(stored, crsvSentinel) {
		t.Errorf("the stored body still carries the value the conversation was handed: %s", stored)
	}
	if !strings.Contains(stored, "[REDACTED]") {
		t.Errorf("the stored body carries no redaction marker: %s", stored)
	}
	if count < 1 {
		t.Errorf("redaction_count = %d, want at least 1: the scan ran and must say so", count)
	}
}

// TestVisualsPublishRefusesAnUnscannableConversation is the fail-closed half, and
// the half the old `Redact: nil` mount could not express at all: the ledger says
// this conversation holds a value, this process cannot open it, so nothing is
// written and the answer is 503 with a code rather than a silent 201 over an
// unscrubbed body.
func TestVisualsPublishRefusesAnUnscannableConversation(t *testing.T) {
	x := crsvSetup(t)
	f := x.f
	x.deliver(t, "own", crsvSentinel, f.turn)

	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	before := crsvDocCount(t, f)
	srv := x.server(t, false) // the same mount with no keyring
	code, body := crsvBearerCall(t, srv, token, "POST", "/api/v1/visuals/publish", map[string]any{
		"conversation_id": f.conv, "body": json.RawMessage(visGraphLeaking(crsvSentinel)),
	})
	if code != 503 {
		t.Fatalf("publish with an unresolvable scan: %d %s, want 503", code, body)
	}
	if !strings.Contains(body, "redaction_unavailable") {
		t.Errorf("the refusal names no actionable code: %s", body)
	}
	if strings.Contains(body, crsvSentinel) || strings.Contains(body, "keyring") {
		t.Errorf("the refusal echoed the value or the scanner's internals: %s", body)
	}
	if after := crsvDocCount(t, f); after != before {
		t.Errorf("documents = %d, want %d: an unscanned body writes nothing", after, before)
	}
	// And the same scanner on a conversation that holds nothing still publishes:
	// the failure is the value set's, not a blanket refusal that would punish every
	// chat for one unreadable secret.
	quiet := migM2Conversation(t, f.ctx, f.pool, f.project, f.user, f.profile, "unscanned but empty")
	if _, _, err := (&VisualStore{Pool: f.pool}).PublishVisual(f.ctx, f.project, quiet,
		crsvLeaseTurn(t, x, quiet), visGraph("Checkout flow", "Login"), nil); err != nil {
		t.Fatalf("publish into a conversation with no values: %v", err)
	}
}

// crsvLeaseTurn writes a live turn of a named conversation in the shape a claim
// produces, because a second conversation needs its own leased turn to be writable
// at all (visuals.go's mint and publish both refuse a turn that is not live).
func crsvLeaseTurn(t *testing.T, x *crsvFixture, conv string) string {
	t.Helper()
	var id string
	if err := x.f.pool.QueryRow(x.f.ctx, `
		INSERT INTO conversation_turns
		    (conversation_id, prompt, submitted_by, status, worker_id, lease_expires_at, fencing_token)
		VALUES ($1::uuid, 'conversation scan turn', $2::uuid, 'leased', $3::uuid,
		        now() + make_interval(secs => 30), nextval('conversation_turn_fencing_seq'))
		RETURNING id::text`, conv, x.f.user, x.workerID).Scan(&id); err != nil {
		t.Fatalf("lease a turn of %s: %v", conv, err)
	}
	return id
}

func crsvDocCount(t *testing.T, f *visTokFixture) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visual_documents WHERE project_id = $1::uuid`, f.project).Scan(&n); err != nil {
		t.Fatalf("count documents: %v", err)
	}
	return n
}

// visGraphLeaking is a valid graph whose node label repeats a secret value — the
// shape of the accident § 3 is written against: the agent was handed the value in
// its environment, printed it into a label, and meant no harm.
func visGraphLeaking(value string) []byte {
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"Auth flow","graph":{"kind":"flow",` +
		`"nodes":[{"id":"a","label":"token is ` + value + `","state":"existing",` +
		`"refs":[{"path":"internal/api/visuals.go","line":12}]},` +
		`{"id":"b","label":"Store","state":"proposed"}],` +
		`"edges":[{"id":"a-b","from":"a","to":"b","state":"proposed"}]}}`)
}
