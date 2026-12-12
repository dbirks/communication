package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/api"
)

// OrchestratorTokenPrefix marks an ADR-0095 orchestrator token so a leaked one
// is recognizable in a secret scan; the rest is 32 random bytes, base64url.
const OrchestratorTokenPrefix = "cot_"

// ErrOrchestratorTokenInvalid is every reason a presented token does not
// authenticate: unknown, malformed, expired, revoked, or its orchestrator
// conversation no longer open. One error on purpose — the caller answers 401
// and must not tell a probe which of those it hit.
var ErrOrchestratorTokenInvalid = errors.New("postgres: orchestrator token invalid")

// OrchestratorScope is what a valid token binds (ADR-0095 § 4): the project the
// orchestrator may act in, its own conversation, and the person whose narrowed
// authority it acts with.
type OrchestratorScope struct {
	TokenID        string
	ProjectID      string
	ConversationID string
	UserID         string
	ExpiresAt      time.Time
}

// OrchestratorTokenStore mints, resolves and revokes orchestrator tokens. Only
// the SHA-256 of a token is ever stored (migration 00038).
type OrchestratorTokenStore struct {
	Pool *pgxpool.Pool
	// Now is the clock; nil uses time.Now. Tests pin it.
	Now func() time.Time
}

func (s *OrchestratorTokenStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func hashOrchestratorToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// MintOrchestratorToken creates a token for one orchestrator conversation,
// valid for ttl. It refuses a conversation that is not an open orchestrator in
// projectID owned by userID — a token for anything else must not exist. The
// returned string is the only copy of the token; the caller hands it to the
// pod's token file and keeps nothing.
func (s *OrchestratorTokenStore) MintOrchestratorToken(ctx context.Context, projectID, conversationID, userID string, ttl time.Duration) (string, OrchestratorScope, error) {
	return s.mint(ctx, projectID, conversationID, userID, "", ttl)
}

// MintOrchestratorTokenOnProfile is MintOrchestratorToken for a session that
// launches profileID (the claim's stamped profile, which may differ from the
// conversation's): the token exists only when that profile is still the
// project's orchestrator profile.
func (s *OrchestratorTokenStore) MintOrchestratorTokenOnProfile(ctx context.Context, projectID, conversationID, userID, profileID string, ttl time.Duration) (string, OrchestratorScope, error) {
	if profileID == "" {
		return "", OrchestratorScope{}, errors.New("postgres: an orchestrator token needs the profile its session launches")
	}
	return s.mint(ctx, projectID, conversationID, userID, profileID, ttl)
}

func (s *OrchestratorTokenStore) mint(ctx context.Context, projectID, conversationID, userID, profileID string, ttl time.Duration) (string, OrchestratorScope, error) {
	if ttl <= 0 {
		return "", OrchestratorScope{}, fmt.Errorf("postgres: orchestrator token ttl %v must be positive", ttl)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", OrchestratorScope{}, fmt.Errorf("postgres: token randomness: %w", err)
	}
	token := OrchestratorTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	scope := OrchestratorScope{
		ProjectID: projectID, ConversationID: conversationID, UserID: userID,
	}
	// One statement checks and inserts: the project row is locked FOR SHARE,
	// so turning the orchestrator off (which revokes the project's tokens in
	// its own transaction) cannot slip between the check and the insert and
	// leave a token it never saw. created_at/expires_at come from the database
	// clock, not s.now(): the reconciler sweep and every expiry comparison
	// read the database's time, so a worker clock hours fast must not stretch
	// a token's life. expires_at is RETURNED so the caller holds exactly what
	// the store enforced.
	err := s.Pool.QueryRow(ctx, `
		WITH ok AS (
			SELECT 1 FROM conversations c
			JOIN projects p ON p.id = c.project_id
			JOIN memberships m ON m.project_id = c.project_id AND m.user_id = c.created_by
			  AND m.role IN ('maintainer', 'contributor')
			WHERE c.id = $2 AND c.project_id = $3 AND c.created_by = $4
			  AND c.agent_profile_id = p.orchestrator_profile_id
			  AND ($6::text = '' OR p.orchestrator_profile_id::text = $6::text)
			  AND c.kind = 'orchestrator' AND c.status <> 'archived'
			FOR SHARE OF p)
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, created_at, expires_at)
		SELECT uuidv7(), $1, $3, $2, $4, now(), now() + make_interval(secs => $5::double precision) FROM ok
		RETURNING id, expires_at`,
		hashOrchestratorToken(token), conversationID, projectID, userID, ttl.Seconds(), profileID).
		Scan(&scope.TokenID, &scope.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", OrchestratorScope{}, fmt.Errorf("postgres: conversation %s is not an open orchestrator of project %s owned by %s", conversationID, projectID, userID)
	}
	if err != nil {
		return "", OrchestratorScope{}, fmt.Errorf("postgres: insert orchestrator token: %w", err)
	}
	return token, scope, nil
}

// ResolveOrchestratorToken returns the scope of a presented token, or
// ErrOrchestratorTokenInvalid. Valid means: known hash, not revoked, not
// expired, and its conversation still an open orchestrator.
func (s *OrchestratorTokenStore) ResolveOrchestratorToken(ctx context.Context, token string) (OrchestratorScope, error) {
	if !strings.HasPrefix(token, OrchestratorTokenPrefix) || len(token) != len(OrchestratorTokenPrefix)+43 {
		return OrchestratorScope{}, ErrOrchestratorTokenInvalid
	}
	var sc OrchestratorScope
	err := s.Pool.QueryRow(ctx, `
		SELECT t.id, t.project_id, t.conversation_id, t.user_id, t.expires_at
		FROM orchestrator_tokens t
		JOIN conversations c ON c.id = t.conversation_id
		JOIN projects p ON p.id = t.project_id
		-- These JOINs are the refusal itself: this resolver does not look up a
		-- revocation, it re-checks the live state on every resolve. A token
		-- whose conversation or project row is gone, whose conversation is
		-- archived or no longer the project's orchestrator, or whose owner lost
		-- writing membership is refused from that moment. A demotion is not
		-- permanent: promoting the owner back inside the TTL revives the token
		-- along with the authority it carries. Revocation rows are written only
		-- by deliberate session ends: the worker's own revoke on session close,
		-- the launch that replaces a session, CloseBinding, the reconciler's
		-- lost-session and sweep passes, and clearing the project's orchestrator
		-- profile.
		JOIN memberships m ON m.project_id = t.project_id AND m.user_id = t.user_id
		  AND m.role IN ('maintainer', 'contributor')
		WHERE t.token_sha256 = $1
		  AND c.agent_profile_id = p.orchestrator_profile_id
		  AND t.revoked_at IS NULL
		  AND t.expires_at > now() -- the database clock, like the mint and the sweep
		  AND c.kind = 'orchestrator' AND c.status <> 'archived'`,
		hashOrchestratorToken(token)).
		Scan(&sc.TokenID, &sc.ProjectID, &sc.ConversationID, &sc.UserID, &sc.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OrchestratorScope{}, ErrOrchestratorTokenInvalid
	}
	if err != nil {
		return OrchestratorScope{}, fmt.Errorf("postgres: resolve orchestrator token: %w", err)
	}
	return sc, nil
}

// RevokeOrchestratorTokens ends every live token of one orchestrator
// conversation and returns how many it revoked. No production path calls it:
// the production ends revoke by token id or by binding (the worker's revoke
// on session close, the launch that replaces a session, CloseBinding, the
// reconciler's lost-session and sweep passes) or are enforced by refusing the
// token at resolve time (an archived conversation, a removed owner, a project
// without an orchestrator profile — see ResolveOrchestratorToken's JOINs).
// It is the store primitive for a whole-conversation revoke. revoked_at is
// the database clock.
func (s *OrchestratorTokenStore) RevokeOrchestratorTokens(ctx context.Context, conversationID string) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE orchestrator_tokens SET revoked_at = now()
		WHERE conversation_id = $1 AND revoked_at IS NULL`, conversationID)
	if err != nil {
		return 0, fmt.Errorf("postgres: revoke orchestrator tokens: %w", err)
	}
	return tag.RowsAffected(), nil
}

// RevokeOrchestratorToken ends one token by id (the worker's live session
// closing — a production path). Revoking an already revoked or unknown id is
// not an error; the id must be a uuid (the worker only passes ids this store
// minted). revoked_at is the database clock.
func (s *OrchestratorTokenStore) RevokeOrchestratorToken(ctx context.Context, tokenID string) error {
	if _, err := s.Pool.Exec(ctx, `
		UPDATE orchestrator_tokens SET revoked_at = now()
		WHERE id = $1::uuid AND revoked_at IS NULL`, tokenID); err != nil {
		return fmt.Errorf("postgres: revoke orchestrator token: %w", err)
	}
	return nil
}

// APIOrchestratorResolver is the api.OrchestratorResolver over the token store
// and the users table: a valid token resolves to the person it acts for (their
// current name and organization) and its project/conversation scope. Every
// invalid token is api.ErrUnauthenticated.
type APIOrchestratorResolver struct {
	Tokens *OrchestratorTokenStore
}

var _ api.OrchestratorResolver = APIOrchestratorResolver{}

// ResolveOrchestrator implements api.OrchestratorResolver.
func (r APIOrchestratorResolver) ResolveOrchestrator(ctx context.Context, token string) (*api.Principal, api.OrchestratorScope, error) {
	sc, err := r.Tokens.ResolveOrchestratorToken(ctx, token)
	if errors.Is(err, ErrOrchestratorTokenInvalid) {
		return nil, api.OrchestratorScope{}, api.ErrUnauthenticated
	}
	if err != nil {
		return nil, api.OrchestratorScope{}, err
	}
	p := &api.Principal{UserID: sc.UserID}
	var email *string
	err = r.Tokens.Pool.QueryRow(ctx, `
		SELECT organization_id, display_name, email FROM users WHERE id = $1`, sc.UserID).
		Scan(&p.OrganizationID, &p.DisplayName, &email)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, api.OrchestratorScope{}, api.ErrUnauthenticated
	}
	if err != nil {
		return nil, api.OrchestratorScope{}, fmt.Errorf("postgres: orchestrator principal: %w", err)
	}
	if email != nil {
		p.Email = *email
	}
	return p, api.OrchestratorScope{ProjectID: sc.ProjectID, ConversationID: sc.ConversationID}, nil
}
