package postgres

// ADR-0097 § 2's credential, tested on a real PostgreSQL: a mint that lands only
// for a live turn of an opted-in conversation, clamped to that turn's lease rather
// than to the ttl its caller asked for, and bound to the profile the turn was stamped
// with; a resolve that re-checks the live state rather than trusting the row
// (expired, revoked, unknown, flag off, the turn's profile swapped, lease gone, owner
// demoted — all one indistinguishable answer); the extend that follows a lease
// renewal; the three revokes, including the one the profile write path owes the flag;
// the hash-only rule read as a scan of the stored row rather than a promise in a
// comment; what the credential does and does not block when a conversation is purged;
// and a migration round trip that drops the credential and leaves its neighbours
// standing. The two mount seams over this store — api.VisualsTokens and
// api.VisualsStore — are visuals_api_test.go.
//
// The fixture is migM2Fixture's (org, project, profile, user) plus a membership,
// because both the mint and the resolve demand a writing member, and one turn
// written in the state a real claim produces (leased, worker, deadline 30 s out,
// fencing token from the sequence) — visuals.go's visLiveLease is this store's own
// mint precondition, so a queued turn mints nothing. The fixture turn is deliberately
// NOT stamped with a profile: 00023 left that column nullable and its readers on a
// COALESCE, so every test here exercises the fallback, and
// TestVisualsTokenMintBindsTheTurnsStampedProfile stamps a turn of its own for the
// other half. The seeded 'Claude Code'
// profile reads visuals_enabled = false (migration 00043's default), so the
// positive cases flip the column by hand and restore it in cleanup: no production
// profile write sets it yet, and a test must not pretend otherwise.
//
// Cleanup is registered before anything the tests add, so a fixture that fails half
// built still takes its rows with it, and it runs in the dependency order the
// migration states: the credentials and the documents first, because both name a
// turn, and the turn's FK is NO ACTION — a token is revoked, not erased with its
// turn.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

// visTokFixture is the conversation a token is minted for, plus the knobs the
// refusal cases turn.
type visTokFixture struct {
	pool       *pgxpool.Pool
	ctx        context.Context
	project    string
	user       string
	profile    string // the conversation's current profile, visuals off to start
	convStatus string // the fixture conversation's own status, read back at setup
	otherProf  string // a second opted-in profile, for the swapped-profile refusal
	conv       string
	turn       string // one live (leased) turn of conv
	tokens     *VisualsTokenStore
}

func visTokSetup(t *testing.T) *visTokFixture {
	t.Helper()
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)

	workerID := migM2Worker(t, ctx, pool, "vis-token")
	projectID, userID, profileID := migM2Fixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `
		INSERT INTO memberships (project_id, user_id, role)
		VALUES ($1, $2, 'contributor') ON CONFLICT DO NOTHING`, projectID, userID); err != nil {
		t.Fatalf("add membership: %v", err)
	}
	conv := migM2Conversation(t, ctx, pool, projectID, userID, profileID, "visuals tokens")
	// The fixture's own status, so the live-state test can put it back rather than
	// guess at a vocabulary the conversation table checks.
	var convStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM conversations WHERE id = $1::uuid`, conv).
		Scan(&convStatus); err != nil {
		t.Fatalf("read the fixture conversation's status: %v", err)
	}
	// Registered before anything this feature adds, so a fixture that fails half
	// built still takes its rows with it rather than leaving a project a later
	// run's migM2Fixture cannot delete.
	t.Cleanup(func() {
		bg := context.Background()
		// The order is the dependency order: a credential and a visual document both
		// name a turn, a turn names its conversation, and the profile a token named
		// goes last.
		for _, q := range []string{
			`DELETE FROM visuals_tokens WHERE project_id = $1`,
			`DELETE FROM visual_documents WHERE project_id = $1`,
			`DELETE FROM outbox WHERE global_seq IN (SELECT global_seq FROM domain_events WHERE project_id = $1)`,
			`DELETE FROM domain_events WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)`,
			`DELETE FROM conversation_turns WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)`,
			`DELETE FROM conversation_control WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)`,
			`DELETE FROM conversations WHERE project_id = $1`,
			`DELETE FROM memberships WHERE project_id = $1`,
			`UPDATE agent_profiles SET visuals_enabled = false
			   WHERE organization_id = (SELECT organization_id FROM projects WHERE id = $1)`,
		} {
			if _, err := pool.Exec(bg, q, projectID); err != nil {
				t.Errorf("visuals token cleanup %q: %v", q, err)
			}
		}
		if _, err := pool.Exec(bg, `DELETE FROM agent_profiles WHERE name LIKE 'vis-token-other-%'`); err != nil {
			t.Errorf("visuals token cleanup (the second profile): %v", err)
		}
	})
	var turn string
	if err := pool.QueryRow(ctx, `
		INSERT INTO conversation_turns
		    (conversation_id, prompt, submitted_by, status, worker_id, lease_expires_at, fencing_token)
		VALUES ($1::uuid, 'visuals token turn', $2::uuid, 'leased', $3::uuid,
		        now() + make_interval(secs => 30), nextval('conversation_turn_fencing_seq'))
		RETURNING id::text`, conv, userID, workerID).Scan(&turn); err != nil {
		t.Fatalf("insert leased turn: %v", err)
	}
	// A second profile, opted in, so a profile swap is a real conversation moved to
	// another live profile and not an unknown id.
	var otherProf string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, visuals_enabled)
		SELECT id, 'vis-token-other-' || $1, 'claude', 'ask', true
		FROM organizations WHERE slug = 'default' RETURNING id::text`,
		migFixtureToken(t)).Scan(&otherProf); err != nil {
		t.Fatalf("insert the other profile: %v", err)
	}

	return &visTokFixture{pool: pool, ctx: ctx, project: projectID, user: userID,
		profile: profileID, otherProf: otherProf, conv: conv, convStatus: convStatus,
		turn: turn, tokens: &VisualsTokenStore{Pool: pool}}
}

// optIn turns the fixture conversation's profile on: the write ADR-0097 § 2's
// opt-in stands for. cleanup puts the seeded profile back as 00043 left it.
func (f *visTokFixture) optIn(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = true WHERE id = $1::uuid`, f.profile); err != nil {
		t.Fatalf("opt the profile in: %v", err)
	}
}

// liveTokens counts this fixture's live tokens, so a refusal test can show that a
// refusal wrote nothing.
func (f *visTokFixture) liveTokens(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visuals_tokens WHERE project_id = $1::uuid AND revoked_at IS NULL`,
		f.project).Scan(&n); err != nil {
		t.Fatalf("count live tokens: %v", err)
	}
	return n
}

// renew pushes the fixture turn's lease into the future: the worker's lease
// renewal is what this stands for.
func (f *visTokFixture) renew(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversation_turns SET lease_expires_at = now() + make_interval(secs => 30)
		 WHERE id = $1::uuid`, f.turn); err != nil {
		t.Fatalf("renew turn lease: %v", err)
	}
}

// expireLease kills the fixture turn's lease without touching its status.
func (f *visTokFixture) expireLease(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversation_turns SET lease_expires_at = now() - make_interval(secs => 1) WHERE id = $1::uuid`,
		f.turn); err != nil {
		t.Fatalf("expire turn lease: %v", err)
	}
}

// setProfile moves the fixture conversation onto another profile.
func (f *visTokFixture) setProfile(t *testing.T, profileID string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversations SET agent_profile_id = $2::uuid WHERE id = $1::uuid`, f.conv, profileID); err != nil {
		t.Fatalf("move conversation to profile %s: %v", profileID, err)
	}
}

// setConversationStatus moves the fixture conversation to another status.
func (f *visTokFixture) setConversationStatus(t *testing.T, status string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversations SET status = $2 WHERE id = $1::uuid`, f.conv, status); err != nil {
		t.Fatalf("set the conversation's status to %s: %v", status, err)
	}
}

// visTokenShape is the CLI's own grammar (cmd/communication/visuals.go:140-144,
// the guard that refuses a token file before any request is sent), repeated HERE
// rather than imported because the CLI is package main and its regexp is not
// reachable from a test of the store that writes the file. The two texts must not
// drift: a mint the CLI will not read is a credential nobody can use, and a prefix
// the store mints that the redaction guards do not match (`(cot|vis)_…`) is a
// credential a document body can carry. The literal is why this is a regexp and
// not a comparison against VisualsTokenPrefix.
var visTokenShape = regexp.MustCompile(`^vis_[A-Za-z0-9_-]{43}$`)

// TestVisualsTokensMintAndResolve is the happy path and the hash rule at once.
func TestVisualsTokensMintAndResolve(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)

	token, scope, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	// The shape is the CLI's grammar, so what this store mints is what the worker
	// writes to a token file and what the redaction guards refuse in a body.
	if !visTokenShape.MatchString(token) {
		t.Errorf("minted token %q does not match the CLI's %s", token, visTokenShape)
	}
	if VisualsTokenPrefix != "vis_" {
		t.Errorf("VisualsTokenPrefix = %q, want %q (ADR-0097 § 2)", VisualsTokenPrefix, "vis_")
	}
	if !strings.HasPrefix(token, VisualsTokenPrefix) || len(token) != len(VisualsTokenPrefix)+43 {
		t.Errorf("token = %d chars, prefix %q; want %s plus 43 base64url chars",
			len(token), token[:min(4, len(token))], VisualsTokenPrefix)
	}
	if scope.TokenID == "" || scope.ExpiresAt.IsZero() {
		t.Errorf("scope = %+v, want the row id and the database-stamped expiry back", scope)
	}
	// ADR-0097 § 2's TTL bound, read as data: the hour this call asked for is not
	// the life it got — the fixture's turn has 30 s of lease, and the mint clamps to
	// that deadline (TestVisualsTokenTTLIsBoundByTheLease is the bound with numbers
	// on it; this is the same rule seen from the happy path).
	var lease time.Time
	if err := f.pool.QueryRow(f.ctx,
		`SELECT lease_expires_at FROM conversation_turns WHERE id = $1::uuid`, f.turn).
		Scan(&lease); err != nil {
		t.Fatalf("read the turn's lease deadline: %v", err)
	}
	if !scope.ExpiresAt.Equal(lease) {
		t.Errorf("expires_at = %v, want the turn's lease_expires_at %v (the mint clamps, it does not obey the caller)",
			scope.ExpiresAt, lease)
	}

	got, err := f.tokens.Resolve(f.ctx, token)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.TokenID != scope.TokenID || got.ProjectID != f.project || got.ConversationID != f.conv ||
		got.TurnID != f.turn || got.UserID != f.user || got.ProfileID != f.profile {
		t.Errorf("resolved scope = %+v, want token %s of project %s conversation %s turn %s user %s profile %s",
			got, scope.TokenID, f.project, f.conv, f.turn, f.user, f.profile)
	}

	// Only the SHA-256 is stored. The check reads the WHOLE ROW as the database
	// renders it (`t::text`, not a column list), so a column added later cannot
	// quietly start carrying the credential without this assertion noticing: the
	// plaintext must appear nowhere, and the hash must be exactly sha256(token).
	var rowText string
	if err := f.pool.QueryRow(f.ctx,
		`SELECT t::text FROM visuals_tokens t WHERE id = $1::uuid`, scope.TokenID).Scan(&rowText); err != nil {
		t.Fatalf("read the stored row: %v", err)
	}
	if strings.Contains(rowText, token) {
		t.Error("the token's plaintext is recoverable from its visuals_tokens row")
	}
	if !strings.Contains(strings.ToLower(rowText), fmt.Sprintf("%x", sha256.Sum256([]byte(token)))) {
		t.Errorf("the stored row does not carry the token's SHA-256: %s", rowText)
	}

	// Two mints of one turn are two tokens: neither's revoke can touch the other.
	token2, scope2, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("second mint: %v", err)
	}
	if token2 == token || scope2.TokenID == scope.TokenID {
		t.Error("two mints produced one token; the credential is not random")
	}
}

// TestVisualsTokensMintRefused is every refusal, each of which must write nothing:
// the flag off, a profile that is not the conversation's, an unknown profile, a
// foreign triple, a stranger, a ttl that is not a lifetime, and a turn with no live
// lease.
func TestVisualsTokensMintRefused(t *testing.T) {
	f := visTokSetup(t)

	// ADR-0097 § 2's opt-in, stated as a mint rule: the seeded profile arrives
	// opted out, so this is the default deployment's answer.
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on a profile with visuals_enabled = false err = %v, want ErrVisualsMintRefused", err)
	}
	f.optIn(t)

	// A profile that exists and is opted in, but is not the one this turn answers to:
	// the mint binds the profile the turn records (00023's COALESCE — the
	// conversation's current profile while the turn itself is unstamped), not the
	// caller's word. TestVisualsTokenMintBindsTheTurnsStampedProfile is the same rule
	// with a stamped turn, where the two disagree.
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.otherProf, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on a profile the conversation does not use err = %v, want ErrVisualsMintRefused", err)
	}
	// The same rule from the other side: move the chat to the opted-in profile and
	// that becomes the mintable one, while the profile it left refuses.
	f.setProfile(t, f.otherProf)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on the profile the conversation left err = %v, want ErrVisualsMintRefused", err)
	}
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.otherProf, time.Hour); err != nil {
		t.Errorf("mint on the conversation's current opted-in profile: %v, want success", err)
	}
	f.setProfile(t, f.profile)

	var stranger string
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO users (organization_id, display_name, email)
		SELECT id, 'VisTok Stranger', 'vis-tok-stranger@example.test' FROM organizations WHERE slug = 'default'
		RETURNING id::text`).Scan(&stranger); err != nil {
		t.Fatalf("insert the stranger: %v", err)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1::uuid`, stranger); err != nil {
			t.Errorf("cleanup stranger: %v", err)
		}
	})

	for _, c := range []struct {
		name                               string
		project, conv, turn, user, profile string
	}{
		{"unknown profile", f.project, f.conv, f.turn, f.user, genUUID()},
		{"unknown conversation", f.project, genUUID(), f.turn, f.user, f.profile},
		{"a turn of no conversation", f.project, f.conv, genUUID(), f.user, f.profile},
		{"a stranger as the owner", f.project, f.conv, f.turn, stranger, f.profile},
		{"another project", genUUID(), f.conv, f.turn, f.user, f.profile},
	} {
		if _, _, err := f.tokens.Mint(f.ctx, c.project, c.conv, c.turn, c.user, c.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
			t.Errorf("mint for %s err = %v, want ErrVisualsMintRefused", c.name, err)
		}
	}
	for _, malformed := range []struct{ name, project, conv, turn, user, profile string }{
		{"a malformed project id", "not-a-uuid", f.conv, f.turn, f.user, f.profile},
		{"a malformed profile id", f.project, f.conv, f.turn, f.user, "not-a-uuid"},
	} {
		_, _, err := f.tokens.Mint(f.ctx, malformed.project, malformed.conv, malformed.turn, malformed.user, malformed.profile, time.Hour)
		if !errors.Is(err, ErrVisualsMintRefused) {
			t.Errorf("mint with %s err = %v, want ErrVisualsMintRefused", malformed.name, err)
		}
	}

	for _, ttl := range []time.Duration{0, -time.Minute, time.Nanosecond, time.Microsecond - 1} {
		if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, ttl); !errors.Is(err, ErrVisualsMintRefused) {
			t.Errorf("mint with ttl %v err = %v, want ErrVisualsMintRefused", ttl, err)
		}
	}
	// The sub-microsecond refusals above are a typed refusal, not the row's
	// CHECK (expires_at > created_at) firing: make_interval would round such a ttl to
	// zero and the insert would die as a raw 23514 the caller cannot tell from a bug.
	// That nothing was written is the liveTokens count below.

	// A turn whose lease is dead has no authority to hand out: the fence visuals.go
	// applies to a write is applied to the credential too.
	f.expireLease(t)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on a turn with a dead lease err = %v, want ErrVisualsMintRefused", err)
	}
	f.renew(t)

	// Every refusal above wrote nothing: only the one successful mint stands.
	if n := f.liveTokens(t); n != 1 {
		t.Errorf("live tokens after the refusals = %d, want the one successful mint", n)
	}
}

// TestVisualsTokensExpiredRevokedUnknown is the refusal family that must be
// indistinguishable: expiry (on the database clock, not the caller's), revocation,
// an unknown string and a malformed one all answer the one sentinel.
func TestVisualsTokensExpiredRevokedUnknown(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	token, scope, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// Expiry is the database clock's: a client whose own clock is hours behind
	// still learns the token is dead.
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE visuals_tokens SET created_at = now() - interval '2 hours',
		       expires_at = now() - make_interval(secs => 1) WHERE id = $1::uuid`, scope.TokenID); err != nil {
		t.Fatalf("expire the token: %v", err)
	}
	_, err = f.tokens.Resolve(f.ctx, token)
	if !errors.Is(err, ErrVisualsTokenInvalid) || !errors.Is(err, ErrNotFound) {
		t.Errorf("expired token err = %v, want ErrVisualsTokenInvalid and ErrNotFound", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE visuals_tokens SET expires_at = now() + interval '1 hour' WHERE id = $1::uuid`, scope.TokenID); err != nil {
		t.Fatalf("unexpire the token: %v", err)
	}

	// Revocation by turn (the turn-end revoke).
	n, err := f.tokens.RevokeForTurn(f.ctx, f.turn)
	if err != nil || n != 1 {
		t.Fatalf("RevokeForTurn = %d, %v; want 1, nil", n, err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("revoked token err = %v, want ErrVisualsTokenInvalid", err)
	}
	if n, err := f.tokens.RevokeForTurn(f.ctx, f.turn); err != nil || n != 0 {
		t.Errorf("second RevokeForTurn = %d, %v; want 0, nil (idempotent)", n, err)
	}
	if _, err := f.tokens.RevokeForTurn(f.ctx, "not-a-uuid"); err == nil {
		t.Error("RevokeForTurn accepted a malformed id; want a refusal")
	}

	// Unknown and malformed strings: one answer, and the cheap one.
	if _, err := f.tokens.Resolve(f.ctx, VisualsTokenPrefix+strings.Repeat("A", 43)); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("unknown token err = %v, want ErrVisualsTokenInvalid", err)
	}
	for _, bad := range []string{"", "vis_short", strings.Replace(token, "vis_", "xvt_", 1),
		token[:len(token)-1] + "A", "cot_" + token[len("vis_"):],
	} {
		if _, err := f.tokens.Resolve(f.ctx, bad); !errors.Is(err, ErrVisualsTokenInvalid) {
			t.Errorf("resolve(%q…) err = %v, want ErrVisualsTokenInvalid", bad[:min(len(bad), 8)], err)
		}
	}

	// A revoked row survives: the revocation is a fact, not a delete.
	var rows int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visuals_tokens WHERE id = $1::uuid AND revoked_at IS NOT NULL`, scope.TokenID).Scan(&rows); err != nil {
		t.Fatalf("read the revoked row: %v", err)
	}
	if rows != 1 {
		t.Errorf("revoked row count = %d, want 1 (a revoked token is ended, not erased)", rows)
	}
}

// TestVisualsTokensLiveStateRefusals is the resolve half of ADR-0097 § 2: the row
// stands and the answer is still no, because the credential's reason is gone. An
// owner who lost the project, an archived conversation, a lease that died, a
// swapped profile and an off flag all read the same way — and the first three are
// reversible, because a resolve reads live state rather than writing a revocation.
func TestVisualsTokensLiveStateRefusals(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Fatalf("resolve before the refusals: %v", err)
	}

	refuse := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
			t.Errorf("%s: err = %v, want ErrVisualsTokenInvalid", what, err)
		}
	}
	// Membership lost — the check the orchestrator resolver applies, and with the
	// same non-permanence: re-promoting inside the TTL revives the token along with
	// the authority it carries.
	refuse("a demoted owner",
		`UPDATE memberships SET role = 'viewer' WHERE project_id = $1::uuid AND user_id = $2::uuid`,
		f.project, f.user)
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE memberships SET role = 'contributor' WHERE project_id = $1::uuid AND user_id = $2::uuid`,
		f.project, f.user); err != nil {
		t.Fatalf("restore membership: %v", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token after the owner is restored: %v, want valid", err)
	}

	refuse("an archived conversation",
		`UPDATE conversations SET status = 'archived' WHERE id = $1::uuid`, f.conv)
	f.setConversationStatus(t, f.convStatus)
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token after the conversation is %s again: %v, want valid", f.convStatus, err)
	}

	refuse("a lease that died mid-turn",
		`UPDATE conversation_turns SET lease_expires_at = now() - make_interval(secs => 1) WHERE id = $1::uuid`, f.turn)
	f.renew(t)
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token after the lease is renewed: %v, want valid (the worker's renewal extends it)", err)
	}

	refuse("the profile swapped out from under the chat",
		`UPDATE conversations SET agent_profile_id = $2::uuid WHERE id = $1::uuid`, f.conv, f.otherProf)
	f.setProfile(t, f.profile)

	refuse("the flag turned off",
		`UPDATE agent_profiles SET visuals_enabled = false WHERE id = $1::uuid`, f.profile)
	f.optIn(t)

	// And each condition, restored, leaves the same token working again: no revoke
	// happened anywhere, which is the difference between this and RevokeForTurn.
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token with every live-state condition restored: %v, want valid", err)
	}

	// A completed turn is a turn with no lease, so the token that turn minted is
	// done even though nothing revoked it.
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversation_turns SET status = 'completed', finished_at = now() WHERE id = $1::uuid`,
		f.turn); err != nil {
		t.Fatalf("complete the turn: %v", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("token of a completed turn err = %v, want ErrVisualsTokenInvalid", err)
	}
}

// TestVisualsTokensRevokeForProfile is ADR-0097 § 2's rule for the opt-in write:
// turning visuals off ends the tokens that flag opted in, and only those. The
// profile write path calls this in the same transaction as its UPDATE (see
// RevokeForProfile's doc and revokeVisualsOnProfileWrite in
// agent_profiles_write.go); this test drives the pool-level primitive directly,
// and visuals_profile_revoke_test.go drives it through a real profile write.
func TestVisualsTokensRevokeForProfile(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)

	// A second opted-in profile with a conversation and a live turn of its own, so
	// the revoke can be shown to leave a neighbour alone.
	var conv2, turn2 string
	conv2 = migM2Conversation(t, f.ctx, f.pool, f.project, f.user, f.otherProf, "visuals tokens other profile")
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO conversation_turns
		    (conversation_id, prompt, submitted_by, status, worker_id, lease_expires_at, fencing_token)
		VALUES ($1::uuid, 'other profile turn', $2::uuid, 'leased',
		        (SELECT worker_id FROM conversation_turns WHERE id = $3::uuid),
		        now() + make_interval(secs => 30), nextval('conversation_turn_fencing_seq'))
		RETURNING id::text`, conv2, f.user, f.turn).Scan(&turn2); err != nil {
		t.Fatalf("insert the second turn: %v", err)
	}

	mine, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint on the opted-in profile: %v", err)
	}
	theirs, _, err := f.tokens.Mint(f.ctx, f.project, conv2, turn2, f.user, f.otherProf, time.Hour)
	if err != nil {
		t.Fatalf("mint on the other opted-in profile: %v", err)
	}

	n, err := f.tokens.RevokeForProfile(f.ctx, f.profile)
	if err != nil || n != 1 {
		t.Fatalf("RevokeForProfile = %d, %v; want 1, nil", n, err)
	}
	if _, err := f.tokens.Resolve(f.ctx, mine); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("token of the profile turned off err = %v, want ErrVisualsTokenInvalid", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, theirs); err != nil {
		t.Errorf("token of a profile left enabled: %v, want valid (a revoke is scoped)", err)
	}
	if _, err := f.tokens.RevokeForProfile(f.ctx, f.profile); err != nil {
		t.Errorf("second RevokeForProfile: %v, want no error", err)
	}
	if _, err := f.tokens.RevokeForProfile(f.ctx, "not-a-uuid"); err == nil {
		t.Error("RevokeForProfile accepted a malformed id; want a refusal")
	}

	// RevokeForConversation ends a chat's tokens whatever profile minted them.
	fresh, _, err := f.tokens.Mint(f.ctx, f.project, conv2, turn2, f.user, f.otherProf, time.Hour)
	if err != nil {
		t.Fatalf("mint for the second conversation: %v", err)
	}
	if n, err := f.tokens.RevokeForConversation(f.ctx, conv2); err != nil || n != 2 {
		t.Fatalf("RevokeForConversation = %d, %v; want 2, nil (the neighbour's token plus the fresh one)", n, err)
	}
	for _, tok := range []string{theirs, fresh} {
		if _, err := f.tokens.Resolve(f.ctx, tok); !errors.Is(err, ErrVisualsTokenInvalid) {
			t.Errorf("token after RevokeForConversation err = %v, want ErrVisualsTokenInvalid", err)
		}
	}
}

// visTokenLabelBody is a valid graph document whose one node label IS the token
// string — the shape ADR-0097 § 3 refuses, an agent smuggling the credential it
// was handed into a diagram anybody can read. `escaped` writes the label's first
// character as `\u0076`, which is the same string to the parser and nothing to a
// regexp over the raw request bytes: the canonical-text check exists for it.
func visTokenLabelBody(token string, escaped bool) []byte {
	label := token
	if escaped {
		label = `\u0076` + token[1:]
	}
	return []byte(`{"schema":"visual-doc/v1","lens":"graph","title":"carried token",` +
		`"graph":{"kind":"flow","nodes":[{"id":"a","label":"` + label +
		`","state":"existing"}],"edges":[]}}`)
}

// TestVisualsTokenCarriedInBodyIsRefused proves the mint and the redaction guards
// speak the same prefix: a token this store just minted, placed in a visual body
// label, is refused by the store's own publish path (visuals.go's visLiveToken).
// Were the mint still writing a prefix the guard does not match, every assertion
// below would fail with a green publish — the document would land with a live
// credential inside it, readable by everyone in the project.
func TestVisualsTokenCarriedInBodyIsRefused(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !visTokenShape.MatchString(token) {
		t.Fatalf("minted token %q does not match the guard shape", token)
	}
	store := &VisualStore{Pool: f.pool}

	for _, c := range []struct {
		name    string
		body    []byte
		wantRef bool
	}{
		// The control: the same document with a clean label lands. Without this the
		// refusal could be the validator rejecting the body for an unrelated reason.
		{"a clean label", visGraph("Checkout flow", "Login"), false},
		{"the minted token as a label", visTokenLabelBody(token, false), true},
		{"the minted token escaped", visTokenLabelBody(token, true), true},
	} {
		doc, _, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn, c.body, noRedact)
		if !c.wantRef {
			if err != nil {
				t.Fatalf("%s: PublishVisual: %v (the control must land)", c.name, err)
			}
			if doc.HeadRevision != 1 {
				t.Errorf("%s: published at revision %d, want 1", c.name, doc.HeadRevision)
			}
			continue
		}
		if !errors.Is(err, ErrVisualCarriesToken) {
			t.Errorf("%s: PublishVisual err = %v, want ErrVisualCarriesToken", c.name, err)
		}
		if err != nil && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the refusal echoes the credential: %v", c.name, err)
		}
		// A refused body writes no document, so the count stands at the control's one.
		var n int
		if qerr := f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM visual_documents WHERE project_id = $1::uuid`, f.project).Scan(&n); qerr != nil {
			t.Fatalf("%s: count documents: %v", c.name, qerr)
		}
		if n != 1 {
			t.Errorf("%s: visual_documents rows = %d, want the clean control's 1", c.name, n)
		}
	}

	// And the guard recognises the credential's own 43-character body, not just any
	// `vis_` text: a short `vis_` label is an ordinary label and must still publish.
	if _, _, err := store.PublishVisual(f.ctx, f.project, f.conv, f.turn,
		visGraph("Prefix alone", "vis_stub"), noRedact); err != nil {
		t.Errorf("publish with a short vis_ label: %v, want success (the guard matches a token's length)", err)
	}
}

// TestVisualsTokenMigration00045RoundTrip applies 00045, drops it, re-applies it:
// the table and its two indexes are gone between, 00043's tables and flag are not,
// and the shape on the far side is the shape the migration wrote.
func TestVisualsTokenMigration00045RoundTrip(t *testing.T) {
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})

	// `mine` marks the objects 00045 itself creates, which are the only ones the
	// reset removes: visual_documents and the profile flag are 00043's, and a
	// downgrade of the credential must leave standing exactly what it did not
	// create — a drop that reached sideways into the tables the token authorizes
	// writes into would be a data-loss bug hiding in a Down section.
	checks := []struct {
		what, sql string
		mine      bool
	}{
		{"visuals_tokens",
			`SELECT count(*) FROM pg_class WHERE relname = 'visuals_tokens' AND relkind = 'r'`, true},
		{"the turn index",
			`SELECT count(*) FROM pg_indexes WHERE tablename = 'visuals_tokens'
			   AND indexname = 'visuals_tokens_turn_idx'`, true},
		{"the partial live-scope index",
			`SELECT count(*) FROM pg_indexes WHERE tablename = 'visuals_tokens'
			   AND indexname = 'visuals_tokens_live_scope_idx'`, true},
		{"visual_documents",
			`SELECT count(*) FROM pg_class WHERE relname = 'visual_documents' AND relkind = 'r'`, false},
		{"agent_profiles.visuals_enabled",
			`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public'
			   AND table_name = 'agent_profiles' AND column_name = 'visuals_enabled'`, false},
	}
	shapes := func(present bool) {
		t.Helper()
		for _, c := range checks {
			var n int
			if err := db.QueryRowContext(ctx, c.sql).Scan(&n); err != nil {
				t.Fatalf("check %s: %v", c.what, err)
			}
			want := present || !c.mine
			if (n > 0) != want {
				t.Errorf("%s present = %v, want %v", c.what, n > 0, want)
			}
		}
	}
	shapes(true)

	// The FK form is the orchestrator table's final one: CASCADE down the ownership
	// chain, NO ACTION on the turn a token names and on the profile that opted in.
	rows, err := db.QueryContext(ctx, `
		SELECT a.attname, c.confdeltype
		FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
		WHERE c.contype = 'f' AND c.conrelid = 'visuals_tokens'::regclass`)
	if err != nil {
		t.Fatalf("read visuals_tokens foreign keys: %v", err)
	}
	found := map[string]string{}
	for rows.Next() {
		var col, del string
		if err := rows.Scan(&col, &del); err != nil {
			t.Fatalf("scan visuals_tokens foreign key: %v", err)
		}
		found[col] = del
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read visuals_tokens foreign keys: %v", err)
	}
	rows.Close()
	for col, want := range map[string]string{
		"project_id": "c", "conversation_id": "c", "owner_user_id": "c",
		"turn_id": "a", "profile_id": "a",
	} {
		got, ok := found[col]
		if !ok {
			t.Errorf("visuals_tokens carries no foreign key on %s", col)
			continue
		}
		if got != want {
			t.Errorf("visuals_tokens.%s on-delete = %q, want %q (c = CASCADE, a = NO ACTION)", col, got, want)
		}
	}

	// The hash column's shape is the rule the store relies on: unique, 32 bytes.
	var unique bool
	if err := db.QueryRowContext(ctx, `
		SELECT i.indisunique FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = 'visuals_tokens'::regclass AND a.attname = 'token_sha256'`).Scan(&unique); err != nil {
		t.Fatalf("read the token_sha256 unique index: %v", err)
	}
	if !unique {
		t.Error("token_sha256 is not unique: two live rows could carry one credential")
	}
	var hashCheck string
	if err := db.QueryRowContext(ctx, `
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'visuals_tokens'::regclass AND contype = 'c'
		  AND pg_get_constraintdef(oid) LIKE '%token_sha256%'`).Scan(&hashCheck); err != nil {
		t.Fatalf("read the hash length CHECK: %v", err)
	}
	if !strings.Contains(hashCheck, "32") {
		t.Errorf("hash length CHECK = %q, want the fixed 32-byte length", hashCheck)
	}

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 44); err != nil {
		t.Fatalf("goose down to 44: %v", err)
	}
	shapes(false)

	if err := Migrate(ctx, url); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	shapes(true)
}

// TestVisualsTokenRowHoldsItsTurn is the NO ACTION half of the migration read as
// behaviour, before and after a revoke. A token row — live or revoked — is a claim on
// the turn it names: deleting that turn is refused, because a credential must be ended
// by a revoke that leaves its revoked_at (the audit answer "when did this stop working")
// rather than by a delete that looks like housekeeping and erases the history. Only
// the conversation's own cascade frees the turn, and TestVisualsTokenConversationCascadeFreesItsTurn
// runs that purge (and the bare deletes that do not reach it) rather than asserting it
// here — and that refusal writes nothing, which the middle assertion is for.
func TestVisualsTokenRowHoldsItsTurn(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); err != nil {
		t.Fatalf("mint: %v", err)
	}
	for _, stage := range []string{"live", "revoked"} {
		_, err := f.pool.Exec(f.ctx, `DELETE FROM conversation_turns WHERE id = $1::uuid`, f.turn)
		if err == nil {
			t.Errorf("%s: deleting a turn a visuals token names was accepted", stage)
		} else if code := migPgCode(t, err); code != "23503" {
			t.Errorf("%s: turn delete code = %s, want 23503", stage, code)
		}
		var rows int
		if err := f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM visuals_tokens WHERE project_id = $1::uuid`, f.project).Scan(&rows); err != nil {
			t.Fatalf("count tokens: %v", err)
		}
		if rows != 1 {
			t.Errorf("%s: token rows after the refused delete = %d, want 1 (a refusal deletes nothing)", stage, rows)
		}
		if stage == "live" {
			if n, err := f.tokens.RevokeForTurn(f.ctx, f.turn); err != nil || n != 1 {
				t.Fatalf("RevokeForTurn = %d, %v; want 1, nil", n, err)
			}
		}
	}
	// The credential rows gone — deleted here by hand, which is how a purge reaches
	// them (see TestVisualsTokenConversationCascadeFreesItsTurn) — and the turn is
	// deletable again: what blocked it was the row, not a lock.
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM visuals_tokens WHERE project_id = $1::uuid`, f.project); err != nil {
		t.Fatalf("delete the credential rows: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM conversation_control WHERE conversation_id = $1::uuid`, f.conv); err != nil {
		t.Fatalf("delete the control row: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM conversation_turns WHERE conversation_id = $1::uuid`, f.conv); err != nil {
		t.Errorf("delete the turns once no credential names them: %v", err)
	}
}

// TestVisualsTokenTTLIsBoundByTheLease is ADR-0097 § 2's TTL bullet and its
// Verification-2 "TTL bound" case read as numbers: the mint clamps what it grants to
// the turn's own lease deadline on the database clock, in the same statement that
// checks the lease. The reviewer's concrete input is the first case — a 72 h request
// against the fixture's 30 s lease must NOT mint 72 h — and the rest of the file
// (every mint passing time.Hour) depends on that clamp being the rule rather than a
// polite suggestion.
func TestVisualsTokenTTLIsBoundByTheLease(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)

	lease := func() time.Time {
		t.Helper()
		var v time.Time
		if err := f.pool.QueryRow(f.ctx,
			`SELECT lease_expires_at FROM conversation_turns WHERE id = $1::uuid`, f.turn).Scan(&v); err != nil {
			t.Fatalf("read the turn's lease deadline: %v", err)
		}
		return v
	}

	// A ttl longer than the lease grants the lease, exactly: the deadline the row
	// carries IS the turn's, not something computed from the caller's request.
	asked := 72 * time.Hour
	_, long, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, asked)
	if err != nil {
		t.Fatalf("mint 72h on a 30s lease: %v", err)
	}
	live := lease()
	if !long.ExpiresAt.Equal(live) {
		t.Errorf("mint(%v).ExpiresAt = %v, want the turn's lease_expires_at %v", asked, long.ExpiresAt, live)
	}
	if d := time.Until(long.ExpiresAt); d > time.Minute {
		t.Errorf("the clamped token still lives %v, want the fixture lease's ~30s", d)
	}

	// A ttl shorter than the lease grants the ttl: the clamp is an upper bound, not a
	// floor, so a caller may hand out a shorter credential than the turn deserves.
	_, short, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, 10*time.Second)
	if err != nil {
		t.Fatalf("mint 10s on a 30s lease: %v", err)
	}
	if !short.ExpiresAt.Before(live) {
		t.Errorf("mint(10s).ExpiresAt = %v, want it to precede the lease deadline %v", short.ExpiresAt, live)
	}
	if d := time.Until(short.ExpiresAt); d < 8*time.Second || d > 12*time.Second {
		t.Errorf("mint(10s).ExpiresAt is %v from now, want the requested 10s on the database clock", d)
	}

	// Nothing this store minted outruns the lease it was minted under, and no Go
	// clock entered the computation: the comparison is the row against the turn.
	var outrunning int
	if err := f.pool.QueryRow(f.ctx, `
		SELECT count(*) FROM visuals_tokens t JOIN conversation_turns ct ON ct.id = t.turn_id
		WHERE t.project_id = $1::uuid AND t.expires_at > ct.lease_expires_at`, f.project).Scan(&outrunning); err != nil {
		t.Fatalf("check the tokens against their turns' leases: %v", err)
	}
	if outrunning != 0 {
		t.Errorf("%d token(s) outlive their turn's lease", outrunning)
	}

	// A turn whose lease is already gone has no deadline to clamp to and no authority
	// to hand out: refused, not minted with expires_at in the past (which the row's
	// CHECK (expires_at > created_at) would otherwise reject as an untyped 23514).
	f.expireLease(t)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on a dead lease err = %v, want ErrVisualsMintRefused", err)
	}
	var rows int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visuals_tokens WHERE project_id = $1::uuid`, f.project).Scan(&rows); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if rows != 2 {
		t.Errorf("token rows after the dead-lease refusal = %d, want the two earlier mints (a refusal writes nothing)", rows)
	}
	f.renew(t)
}

// TestVisualsTokenExtendFollowsTheLease is the renewal half of ADR-0097 § 2's TTL
// bullet ("the worker extends it with each successful lease renewal"), which the
// clamp alone does not give: a turn that renews its lease must not watch its
// credential expire at the old deadline, and a turn that stopped renewing must not
// keep one alive. Everything is the database clock's, and the worker never learns
// more than the count.
func TestVisualsTokenExtendFollowsTheLease(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	token, scope, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	rowExpiry := func() (time.Time, time.Time) {
		t.Helper()
		var exp, lease time.Time
		if err := f.pool.QueryRow(f.ctx, `
			SELECT t.expires_at, ct.lease_expires_at FROM visuals_tokens t
			JOIN conversation_turns ct ON ct.id = t.turn_id
			WHERE t.id = $1::uuid`, scope.TokenID).Scan(&exp, &lease); err != nil {
			t.Fatalf("read the token and its turn: %v", err)
		}
		return exp, lease
	}

	// Nothing to gain: the token already sits at the current deadline, so the extend
	// is a no-op that still reports the token it considered.
	before, _ := rowExpiry()
	if n, err := f.tokens.Extend(f.ctx, f.turn); err != nil || n != 1 {
		t.Fatalf("Extend with nothing to extend = %d, %v; want 1, nil", n, err)
	}
	if after, _ := rowExpiry(); !after.Equal(before) {
		t.Errorf("expires_at moved %v -> %v with the lease unmoved", before, after)
	}

	// The worker renewed the lease; the credential follows it to the new deadline.
	// This is the case the clamp alone could not serve: without Extend the token dies
	// mid-turn while the turn itself stays live.
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE conversation_turns SET lease_expires_at = now() + make_interval(secs => 120)
		 WHERE id = $1::uuid`, f.turn); err != nil {
		t.Fatalf("renew the lease to 120s: %v", err)
	}
	if n, err := f.tokens.Extend(f.ctx, f.turn); err != nil || n != 1 {
		t.Fatalf("Extend after a renewal = %d, %v; want 1, nil", n, err)
	}
	after, lease := rowExpiry()
	if !after.Equal(lease) {
		t.Errorf("expires_at = %v, want the turn's new lease deadline %v", after, lease)
	}
	if !after.After(before) {
		t.Errorf("expires_at = %v, want it raised past the pre-renewal %v", after, before)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("the renewed token err = %v, want valid", err)
	}

	// A lease that is gone extends nothing: the fence is the lease, so a worker that
	// lost the turn learns that from the count rather than from a longer credential.
	f.expireLease(t)
	if n, err := f.tokens.Extend(f.ctx, f.turn); err != nil || n != 0 {
		t.Errorf("Extend on a dead lease = %d, %v; want 0, nil", n, err)
	}
	if stale, _ := rowExpiry(); !stale.Equal(after) {
		t.Errorf("a dead lease still moved expires_at %v -> %v", after, stale)
	}
	f.renew(t)

	// A revoked token is not revived by its turn's renewal, and a turn with no
	// tokens is not an error.
	if n, err := f.tokens.RevokeForTurn(f.ctx, f.turn); err != nil || n != 1 {
		t.Fatalf("RevokeForTurn = %d, %v; want 1, nil", n, err)
	}
	if n, err := f.tokens.Extend(f.ctx, f.turn); err != nil || n != 0 {
		t.Errorf("Extend after a revoke = %d, %v; want 0, nil (a revoked credential stays dead)", n, err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversation_turns SET lease_expires_at = now() + make_interval(secs => 300) WHERE id = $1::uuid`,
		f.turn); err != nil {
		t.Fatalf("move the lease out again: %v", err)
	}
	if exp, _ := rowExpiry(); !exp.Equal(after) {
		t.Errorf("Extend revived a revoked credential: expires_at %v -> %v", after, exp)
	}
	if n, err := f.tokens.Extend(f.ctx, genUUID()); err != nil || n != 0 {
		t.Errorf("Extend for a turn that holds nothing = %d, %v; want 0, nil", n, err)
	}
	if _, err := f.tokens.Extend(f.ctx, "not-a-uuid"); err == nil {
		t.Error("Extend accepted a malformed turn id; want a refusal")
	}
	if _, err := (&VisualsTokenStore{}).Extend(context.Background(), f.turn); err == nil {
		t.Error("Extend on a store without a pool returned no error")
	}
}

// TestVisualsTokenMintBindsTheTurnsStampedProfile is ADR-0068 read into the
// credential: a conversation switches profiles BETWEEN turns and every turn records
// the profile it ran on, so the profile a token may be minted for is the one the
// turn was stamped with — not whatever the conversation happens to name now. The
// orchestrator store already takes this posture for a claim's stamped profile
// (MintOrchestratorTokenOnProfile); a per-turn credential has to, or a turn that ran
// on an opted-out profile could be handed a token by a later profile switch.
func TestVisualsTokenMintBindsTheTurnsStampedProfile(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t) // f.profile on; f.otherProf arrives opted in (00043's column)

	// The fixture's turn must stop competing for the conversation's one active turn
	// slot (conversation_turns_one_active_idx) before a second turn can exist.
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE conversation_turns SET status = 'completed', finished_at = now() WHERE id = $1::uuid`,
		f.turn); err != nil {
		t.Fatalf("complete the fixture turn: %v", err)
	}
	var turn2 string
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO conversation_turns
		    (conversation_id, prompt, submitted_by, status, worker_id, lease_expires_at,
		     fencing_token, agent_profile_id)
		VALUES ($1::uuid, 'stamped turn', $2::uuid, 'leased',
		        (SELECT worker_id FROM conversation_turns WHERE id = $3::uuid),
		        now() + make_interval(secs => 30), nextval('conversation_turn_fencing_seq'),
		        $4::uuid)
		RETURNING id::text`, f.conv, f.user, f.turn, f.otherProf).Scan(&turn2); err != nil {
		t.Fatalf("insert a turn stamped on the other profile: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := f.pool.Exec(bg, `DELETE FROM visuals_tokens WHERE turn_id = $1::uuid`, turn2); err != nil {
			t.Errorf("cleanup the stamped turn's tokens: %v", err)
		}
		if _, err := f.pool.Exec(bg, `DELETE FROM conversation_turns WHERE id = $1::uuid`, turn2); err != nil {
			t.Errorf("cleanup the stamped turn: %v", err)
		}
	})

	// The conversation still names f.profile, which is opted in, and that is exactly
	// the profile this turn does NOT answer to.
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, turn2, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint on the conversation's profile for a turn stamped elsewhere err = %v, want ErrVisualsMintRefused", err)
	}
	if n := f.liveTokens(t); n != 0 {
		t.Errorf("live tokens after that refusal = %d, want 0", n)
	}
	token, scope, err := f.tokens.Mint(f.ctx, f.project, f.conv, turn2, f.user, f.otherProf, time.Hour)
	if err != nil {
		t.Fatalf("mint on the turn's stamped profile: %v", err)
	}
	if scope.ProfileID != f.otherProf {
		t.Errorf("scope.ProfileID = %s, want the stamped %s", scope.ProfileID, f.otherProf)
	}

	// Move the conversation onto the profile the turn did NOT run on: the mint for
	// that turn now follows the stamp rather than the conversation, and the token
	// already minted keeps working — its authority came from the turn's profile, and
	// what kills it is that profile's flag or the turn's lease, not the chat's config.
	f.setProfile(t, f.profile)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, turn2, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("mint after the chat moved away from the turn's profile err = %v, want ErrVisualsMintRefused", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("the stamped turn's token after the chat moved: %v, want valid (the stamp, not the conversation, is its profile)", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = false WHERE id = $1::uuid`, f.otherProf); err != nil {
		t.Fatalf("opt the stamped profile out: %v", err)
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("token of an opted-out stamped profile err = %v, want ErrVisualsTokenInvalid", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = true WHERE id = $1::uuid`, f.otherProf); err != nil {
		t.Fatalf("opt the stamped profile back in: %v", err)
	}

	// And the COALESCE half, stated: a turn with no stamp (the rows 00023 left, and
	// the fixture's own) answers to the conversation's current profile.
	f.setProfile(t, f.otherProf)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); !errors.Is(err, ErrVisualsMintRefused) {
		t.Errorf("unstamped turn, mint on the profile the conversation left err = %v, want ErrVisualsMintRefused", err)
	}
}

// TestVisualsTokenConversationCascadeFreesItsTurn is the purge claim behind
// TestVisualsTokenRowHoldsItsTurn, run rather than commented. The claim is worth
// running: a NO ACTION on the turn nested under a CASCADE on the conversation is
// exactly the shape migration 00041 had to fix for the orchestrator token's binding,
// and if the outer CASCADE could not clear the inner NO ACTION, no conversation purge
// would ever finish. What the database actually does, in three steps:
//
//  1. A bare DELETE of the project or the conversation is refused before the
//     credential is consulted at all — 00003 gives conversations and turns NO ACTION
//     children of their own (memberships, conversation_control, the turn rows), so no
//     single-table cascade exists at either level. The visuals token is NOT what
//     blocks it, and the refusal must name some other constraint.
//  2. The credential DOES block the turn purge on its own (visuals_tokens_turn_id_fkey
//     named in the error) — which is the point of the NO ACTION, and the reason the
//     purge has to go at the conversation.
//  3. One statement that takes the conversation together with its turns succeeds, and
//     visuals_tokens.conversation_id's CASCADE carries the live credential away with
//     it. The nested NO ACTION does not deadlock the cascade: Postgres checks it after
//     the whole statement, by which time both the referencing credential and the
//     referenced turn are gone.
func TestVisualsTokenConversationCascadeFreesItsTurn(t *testing.T) {
	f := visTokSetup(t)
	f.optIn(t)
	if _, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.profile, time.Hour); err != nil {
		t.Fatalf("mint: %v", err)
	}

	refused := func(what, sql string, args ...any) string {
		t.Helper()
		_, err := f.pool.Exec(f.ctx, sql, args...)
		if err == nil {
			t.Fatalf("%s: the database accepted a delete the schema should refuse", what)
		}
		if code := migPgCode(t, err); code != "23503" {
			t.Fatalf("%s: code = %s, want 23503 (%v)", what, code, err)
		}
		return err.Error()
	}

	if msg := refused("a bare project delete",
		`DELETE FROM projects WHERE id = $1::uuid`, f.project); strings.Contains(msg, "visuals_tokens") {
		t.Errorf("a project delete was refused because of the credential: %s", msg)
	}
	msg := refused("a bare conversation delete",
		`DELETE FROM conversations WHERE id = $1::uuid`, f.conv)
	if strings.Contains(msg, "visuals_tokens") {
		t.Errorf("a conversation delete was refused because of the credential, which is not this table's job: %s", msg)
	}
	var rows int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM visuals_tokens WHERE project_id = $1::uuid`, f.project).Scan(&rows); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if rows != 1 {
		t.Fatalf("token rows after the refused deletes = %d, want 1 (a refusal deletes nothing)", rows)
	}

	// The turn purge on its own, however, is the credential's business — this is the
	// NO ACTION working as designed, and what makes the CASCADE in step 3 the only
	// automatic way out.
	msg = refused("a bare turn delete",
		`DELETE FROM conversation_turns WHERE conversation_id = $1::uuid`, f.conv)
	if !strings.Contains(msg, "visuals_tokens_turn_id_fkey") {
		t.Errorf("a turn delete err = %s, want it to name visuals_tokens_turn_id_fkey", msg)
	}

	// One statement, the whole conversation: control row, turns and the chat itself.
	// The CASCADE below the conversation takes the live credential, and the audit
	// history that survives is exactly the rows a revoke would have left (there are
	// none here: a purge is not a revoke, which is why the revoke tests above read
	// revoked_at rather than this one).
	if _, err := f.pool.Exec(f.ctx, `
		WITH c AS (DELETE FROM conversation_control WHERE conversation_id = $1::uuid),
		     t AS (DELETE FROM conversation_turns WHERE conversation_id = $1::uuid)
		DELETE FROM conversations WHERE id = $1::uuid`, f.conv); err != nil {
		t.Fatalf("purge the conversation in one statement: %v", err)
	}
	for _, q := range []struct {
		what, sql string
	}{
		{"the credential rows", `SELECT count(*) FROM visuals_tokens WHERE project_id = $1::uuid`},
		{"the turn rows", `SELECT count(*) FROM conversation_turns WHERE conversation_id = $1::uuid`},
		{"the conversation", `SELECT count(*) FROM conversations WHERE id = $1::uuid`},
	} {
		if err := f.pool.QueryRow(f.ctx, q.sql, f.conv).Scan(&rows); err != nil {
			t.Fatalf("count %s: %v", q.what, err)
		}
		if rows != 0 {
			t.Errorf("%s after the conversation purge = %d, want 0 (the cascade freed the turn by taking the credential with it)", q.what, rows)
		}
	}
	// The credential is gone rather than revoked; that is a purge, and this test is
	// why migration 00045's comment may point at it instead of asserting it.
}

// TestVisualsTokenLeasePredicateMatchesTheWriteFence needs no database. The mint,
// the resolve and the extend share one liveness predicate; the write path shares
// another one (visuals.go's visLiveLease) that says the same thing through a
// different table alias, which is why the two are separate constants in separate
// files. Separate constants drift: if the write fence ever admits an 'interrupted'
// turn or compares the deadline differently, the credential would keep authorizing
// writes the fence no longer does. Normalizing the alias away, the two texts must be
// the same string.
func TestVisualsTokenLeasePredicateMatchesTheWriteFence(t *testing.T) {
	normalize := func(s string) string {
		s = strings.ReplaceAll(s, "ct.", "@")
		s = strings.ReplaceAll(s, "t.", "@")
		return strings.Join(strings.Fields(s), " ")
	}
	if got, want := normalize(visLiveTurnLease), normalize(visLiveLease); got != want {
		t.Errorf("the credential's lease predicate drifted from the write fence's:\n token: %s\n write: %s", got, want)
	}
}
