package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
)

// TestOrchestratorTokensMintResolveRevoke pins ADR-0095 § 4: a token is minted
// only for an open orchestrator conversation of the named project and owner;
// it resolves to exactly that scope; only its hash is stored; and expiry,
// revocation and archiving the conversation each end it with the same
// indistinguishable error.
func TestOrchestratorTokensMintResolveRevoke(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)

	projectID, userID, profileID := migM2Fixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (project_id, user_id, role) VALUES ($1, $2, 'contributor') ON CONFLICT DO NOTHING`, projectID, userID); err != nil {
		t.Fatalf("add membership: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM memberships WHERE project_id = $1 AND user_id = $2`, projectID, userID)
	})
	chat := migM2Conversation(t, ctx, pool, projectID, userID, profileID, "plain chat")
	orch := migM2Conversation(t, ctx, pool, projectID, userID, profileID, "orchestrator")
	if _, err := pool.Exec(ctx, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1`, orch); err != nil {
		t.Fatalf("mark orchestrator: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET orchestrator_profile_id = $2 WHERE id = $1`, projectID, profileID); err != nil {
		t.Fatalf("set orchestrator profile: %v", err)
	}

	// The mint stamps created_at/expires_at from the database clock (a fast
	// worker clock must not stretch a token's life), so the clock pin here is
	// the database clock's neighbourhood rather than a fixed date: the expiry
	// checks below still pin a store clock an hour past the mint.
	now := time.Now()
	s := &OrchestratorTokenStore{Pool: pool, Now: func() time.Time { return now }}

	// Refusals: a plain chat, the wrong project owner.
	if _, _, err := s.MintOrchestratorToken(ctx, projectID, chat, userID, time.Hour); err == nil {
		t.Error("minted a token for a plain chat; want refusal")
	}
	var other string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (organization_id, display_name, email)
		SELECT id, 'Orch Other', 'orch-other@example.test' FROM organizations WHERE slug = 'default'
		RETURNING id`).Scan(&other); err != nil {
		t.Fatalf("insert other user: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, other); err != nil {
			t.Errorf("cleanup other user: %v", err)
		}
	})
	if _, _, err := s.MintOrchestratorToken(ctx, projectID, orch, other, time.Hour); err == nil {
		t.Error("minted a token for someone who does not own the orchestrator; want refusal")
	}
	if _, _, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, 0); err == nil {
		t.Error("minted a token with zero ttl; want refusal")
	}

	token, scope, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !strings.HasPrefix(token, OrchestratorTokenPrefix) || len(token) != len(OrchestratorTokenPrefix)+43 {
		t.Errorf("token shape = %d chars with prefix %q; want cot_ + 43", len(token), token[:4])
	}
	// The table holds the hash, never the token.
	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM orchestrator_tokens WHERE conversation_id = $1
		AND position(convert_to($2, 'UTF8') in token_sha256) > 0`, orch, token).Scan(&stored); err != nil {
		t.Fatalf("scan for plaintext: %v", err)
	}
	if stored != 0 {
		t.Error("the token's plaintext is in orchestrator_tokens")
	}

	got, err := s.ResolveOrchestratorToken(ctx, token)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.ProjectID != projectID || got.ConversationID != orch || got.UserID != userID || got.TokenID != scope.TokenID {
		t.Errorf("resolved scope = %+v, want project %s conversation %s user %s", got, projectID, orch, userID)
	}

	// A removed owner's token is dead; re-adding the owner as a viewer does
	// not revive it (only a writing member's token resolves).
	if _, err := pool.Exec(ctx, `UPDATE memberships SET role = 'viewer' WHERE project_id = $1 AND user_id = $2`, projectID, userID); err != nil {
		t.Fatalf("demote: %v", err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, token); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("viewer owner's token err = %v, want ErrOrchestratorTokenInvalid", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE memberships SET role = 'contributor' WHERE project_id = $1 AND user_id = $2`, projectID, userID); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// Malformed and unknown tokens.
	for _, bad := range []string{"", "cot_short", strings.Replace(token, "cot_", "xot_", 1), token[:len(token)-1] + "A"} {
		if bad == token {
			continue
		}
		if _, err := s.ResolveOrchestratorToken(ctx, bad); !errors.Is(err, ErrOrchestratorTokenInvalid) {
			t.Errorf("resolve(%q…) err = %v, want ErrOrchestratorTokenInvalid", bad[:min(len(bad), 8)], err)
		}
	}

	// Expiry is the database clock's: a resolver whose own clock is behind
	// still refuses a token past its expires_at.
	if _, err := pool.Exec(ctx, `UPDATE orchestrator_tokens SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE token_sha256 = $1`, hashOrchestratorToken(token)); err != nil {
		t.Fatalf("expire: %v", err)
	}
	earlier := &OrchestratorTokenStore{Pool: pool, Now: func() time.Time { return now.Add(-6 * time.Hour) }}
	if _, err := earlier.ResolveOrchestratorToken(ctx, token); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("expired token err = %v, want ErrOrchestratorTokenInvalid", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE orchestrator_tokens SET expires_at = now() + interval '1 hour' WHERE token_sha256 = $1`, hashOrchestratorToken(token)); err != nil {
		t.Fatalf("unexpire: %v", err)
	}

	// Revocation.
	n, err := s.RevokeOrchestratorTokens(ctx, orch)
	if err != nil || n != 1 {
		t.Fatalf("revoke = %d, %v; want 1, nil", n, err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, token); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("revoked token err = %v, want ErrOrchestratorTokenInvalid", err)
	}

	// Revoking one token by id leaves the conversation's other tokens alone
	// (a closing session must not cancel the next session's token).
	tA, scA, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour)
	if err != nil {
		t.Fatalf("mint A: %v", err)
	}
	tB, _, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour)
	if err != nil {
		t.Fatalf("mint B: %v", err)
	}
	if err := s.RevokeOrchestratorToken(ctx, scA.TokenID); err != nil {
		t.Fatalf("revoke A: %v", err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, tA); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("revoked token A err = %v, want ErrOrchestratorTokenInvalid", err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, tB); err != nil {
		t.Errorf("token B after revoking A: %v, want valid", err)
	}

	// A project without an orchestrator profile accepts none of its tokens.
	if _, err := pool.Exec(ctx, `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1`, projectID); err != nil {
		t.Fatalf("clear profile: %v", err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, tB); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("token of a project with the orchestrator off err = %v, want ErrOrchestratorTokenInvalid", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET orchestrator_profile_id = $2 WHERE id = $1`, projectID, profileID); err != nil {
		t.Fatalf("restore profile: %v", err)
	}

	// Turning the orchestrator off through the settings write revokes the
	// project's live tokens in the same transaction.
	var ver int
	var org string
	if err := pool.QueryRow(ctx, `SELECT version, organization_id::text FROM projects WHERE id = $1`, projectID).Scan(&ver, &org); err != nil {
		t.Fatalf("project version: %v", err)
	}
	if _, err := (&ProjectStore{Pool: pool}).SetProjectSettings(ctx, Caller{UserID: userID, OrganizationID: org, IsOrgAdmin: true}, projectID,
		ProjectSettings{OrchestratorProfileSet: true}, ver); err != nil {
		t.Fatalf("clear orchestrator through settings: %v", err)
	}
	var live int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM orchestrator_tokens WHERE project_id = $1 AND revoked_at IS NULL`, projectID).Scan(&live); err != nil || live != 0 {
		t.Errorf("live tokens after turning the orchestrator off = %d (%v), want 0", live, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET orchestrator_profile_id = $2 WHERE id = $1`, projectID, profileID); err != nil {
		t.Fatalf("restore profile: %v", err)
	}

	// Archiving the orchestrator ends a fresh token too.
	token2, _, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour)
	if err != nil {
		t.Fatalf("mint second: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversations SET status = 'archived' WHERE id = $1`, orch); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := s.ResolveOrchestratorToken(ctx, token2); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Errorf("token of an archived orchestrator err = %v, want ErrOrchestratorTokenInvalid", err)
	}
	if _, _, err := s.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour); err == nil {
		t.Error("minted a token for an archived orchestrator; want refusal")
	}
}

// TestAPIOrchestratorResolver: the api adapter turns a valid token into the
// owner's principal plus the scope, and any invalid token into
// api.ErrUnauthenticated (so the middleware answers 401, not 503).
func TestAPIOrchestratorResolver(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, profileID := migM2Fixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (project_id, user_id, role) VALUES ($1, $2, 'contributor') ON CONFLICT DO NOTHING`, projectID, userID); err != nil {
		t.Fatalf("add membership: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM memberships WHERE project_id = $1 AND user_id = $2`, projectID, userID)
	})
	orch := migM2Conversation(t, ctx, pool, projectID, userID, profileID, "orchestrator")
	if _, err := pool.Exec(ctx, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1`, orch); err != nil {
		t.Fatalf("mark orchestrator: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET orchestrator_profile_id = $2 WHERE id = $1`, projectID, profileID); err != nil {
		t.Fatalf("set orchestrator profile: %v", err)
	}
	tokens := &OrchestratorTokenStore{Pool: pool}
	token, _, err := tokens.MintOrchestratorToken(ctx, projectID, orch, userID, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	r := APIOrchestratorResolver{Tokens: tokens}
	p, sc, err := r.ResolveOrchestrator(ctx, token)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p.UserID != userID || p.OrganizationID == "" || p.DisplayName == "" {
		t.Errorf("principal = %+v, want the owner with org and name", p)
	}
	if sc.ProjectID != projectID || sc.ConversationID != orch {
		t.Errorf("scope = %+v, want %s/%s", sc, projectID, orch)
	}
	if _, _, err := r.ResolveOrchestrator(ctx, "cot_nope"); !errors.Is(err, api.ErrUnauthenticated) {
		t.Errorf("invalid token err = %v, want api.ErrUnauthenticated", err)
	}
}
