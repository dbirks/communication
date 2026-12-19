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
)

// VisualsTokenPrefix marks an ADR-0097 § 2 visuals token so a leaked one is
// recognizable in a secret scan, exactly as OrchestratorTokenPrefix does for
// ADR-0095's kind. The rest is 32 random bytes, base64url (RawURL), so a minted
// token is `vis_` plus exactly 43 characters of [A-Za-z0-9_-] — the shape the CLI
// refuses any other file for (cmd/communication/visuals.go's visTokenShape,
// `^vis_[A-Za-z0-9_-]{43}$`) and the shape the redaction guards recognise:
// internal/api/visuals.go's visTokenInText and this package's visLiveToken both
// refuse a document body naming `(cot|vis)_…`, so a visuals token a turn can read
// cannot be smuggled into a diagram, at the route or at the store.
const VisualsTokenPrefix = "vis_"

// ErrVisualsTokenInvalid is every reason a presented visuals token does not
// authenticate: unknown, malformed, expired, revoked, archived conversation, a
// profile whose flag is off or that is no longer the profile its turn was stamped
// with, a publishing
// turn whose lease is gone, or an owner who lost writing membership. One error on
// purpose — the caller answers 401 and must not tell a probe which of those it
// hit. It is postgres.ErrNotFound so the whole "no such credential" family reads
// as one sentinel at this layer; api maps it to api.ErrUnauthenticated.
var ErrVisualsTokenInvalid = fmt.Errorf("%w: visuals token", ErrNotFound)

// ErrVisualsMintRefused is the typed refusal of a mint that would create a token
// with no valid reason to exist: no such turn, the turn not a turn of that
// conversation in that project, the conversation archived, the owner not the
// person the conversation belongs to or no longer a writing member, the profile
// unknown, not the profile the turn was stamped with, or its visuals_enabled off, or
// the turn holding no live lease. It is deliberately NOT the same sentinel as
// ErrVisualsTokenInvalid: a mint runs with an authenticated caller who is owed to
// know that *their* request was refused, while a resolve answer must stay
// indistinguishable.
var ErrVisualsMintRefused = errors.New("postgres: visuals token mint refused")

// VisualsTokenScope is what a valid visuals token binds (ADR-0097 § 2): the one
// conversation it may write into, the project that conversation lives in, the turn
// whose lease bounds its life, the person whose narrowed authority it carries,
// and the profile whose opt-in made it mintable (the profile its turn was stamped
// with). It names no organization and no
// roles because it holds neither.
type VisualsTokenScope struct {
	TokenID        string
	ProjectID      string
	ConversationID string
	TurnID         string
	UserID         string
	ProfileID      string
	ExpiresAt      time.Time
}

// VisualsTokenStore mints, resolves and revokes visuals tokens. Only the SHA-256
// of a token is ever stored (migration 00045); the string exists in one turn's
// token file and nowhere else.
//
// The type mirrors OrchestratorTokenStore on purpose — one-statement check plus
// insert, database clock on every timestamp, live-state re-checks at resolve —
// with the ADR-0097 narrowing: the bound is a turn, not a session, and the opt-in
// is the agent profile's own flag rather than the project's orchestrator pointer.
// There is deliberately no injected clock: created_at/expires_at and every expiry
// comparison come from the database clock, so a worker clock hours fast cannot
// stretch a token's life (the rule OrchestratorTokenStore follows, and the reason
// its Now field exists only to pin a neighbourhood in tests).
type VisualsTokenStore struct {
	Pool *pgxpool.Pool
}

func hashVisualsToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// visLiveTurnLease is the liveness predicate the mint, the resolve and the extend
// apply to the token's turn. It is visuals.go's visLiveLease — the write fence in
// the publish/revise transaction — restated for the credential: ADR-0097 § 2 says a
// turn whose lease dies takes its token with it, and a token minted for a turn that
// is not live would be one with no reason to exist.
//
// It is a DUPLICATE of that constant, and deliberately so: the two cannot share one
// without editing visuals.go, because that one names the turn `t` and this one
// names it `ct` (the mint's statement already binds `t` to the credential row). One
// duplicated predicate with a name for its twin is the cheaper failure mode than a
// silent drift between the fence that authorizes a write and the fence that
// authorizes the credential that reaches it, so
// TestVisualsTokenLeasePredicateMatchesTheWriteFence asserts the two texts agree
// after the alias is normalized away.
const visLiveTurnLease = `ct.status IN ('leased', 'running') AND ct.lease_expires_at > now()`

// Mint creates a token for one turn of one conversation, valid for ttl, and
// returns the token string plus the scope the store enforced. The returned string
// is the only copy: the caller writes it to the turn's token file and keeps
// nothing.
//
// The life it grants is ADR-0097 § 2's bound, enforced in this one statement:
// `expires_at = LEAST(now() + ttl, ct.lease_expires_at)`. A caller may ask for a
// shorter token, never a token that outlives the lease of the turn it is minted
// for — 72 h requested on a turn with 30 s of lease left mints 30 s, and a turn
// whose lease is already gone is refused rather than minted short.
// The mint's RETURNING hands back the `expires_at` the store actually wrote, so the
// caller never believes it holds the ttl it asked for. Nothing here reads a Go
// clock: the clamp compares the database's `now()` with the database's
// `lease_expires_at`, which is why a worker whose clock runs hours fast cannot
// stretch a credential either — it would have to move the turn's lease, and the
// lease is written by the control plane.
//
// Extending is a separate call, not a re-mint, because the worker's lease renewal
// happens on a credential the agent's session already holds (see Extend).
//
// The mint binds the profile the TURN was stamped with
// (`conversation_turns.agent_profile_id`, ADR-0068/00023), falling back through the
// conversation's current profile only for the rows 00023 left NULL — the COALESCE
// rule that migration states for readers. A conversation whose profile moved
// between turns cannot mint on its new profile for a turn that ran on the old one,
// which is the same "the claim's stamped profile, not the conversation's" posture
// MintOrchestratorTokenOnProfile takes.
//
// Refusals (ErrVisualsMintRefused, nothing written): a ttl shorter than a
// microsecond (it would truncate to `now()` and die on the row's
// CHECK (expires_at > created_at) as a raw 23514 rather than as a typed refusal), a
// turn that is not a live-leased turn of that conversation in that project, an
// archived conversation, a userID that is not the conversation's owner or has lost
// writing membership, and — the two ADR-0097 § 2 opt-in rules — a profile row
// without visuals_enabled = true, or a profile that is not the one the turn was
// stamped with. The check and the insert are one statement with the profile row
// locked FOR SHARE, so a profile write that turns visuals off (which revokes that
// profile's live tokens in its own transaction, see RevokeForProfile) cannot slip
// between the check and the insert and leave a token the off write never saw.
func (s *VisualsTokenStore) Mint(ctx context.Context, projectID, conversationID, turnID, userID, profileID string, ttl time.Duration) (string, VisualsTokenScope, error) {
	if s == nil || s.Pool == nil {
		return "", VisualsTokenScope{}, errors.New("postgres: visuals token store has no pool")
	}
	if ttl < time.Microsecond {
		return "", VisualsTokenScope{}, fmt.Errorf("%w: ttl %v must be at least a microsecond", ErrVisualsMintRefused, ttl)
	}
	for _, id := range []struct{ name, value string }{
		{"project", projectID}, {"conversation", conversationID}, {"turn", turnID},
		{"owner", userID}, {"profile", profileID},
	} {
		if !prjValidUUID(id.value) {
			return "", VisualsTokenScope{}, fmt.Errorf("%w: %s id %q is not a uuid", ErrVisualsMintRefused, id.name, id.value)
		}
	}
	projectID, conversationID, turnID = prjCleanUUID(projectID), prjCleanUUID(conversationID), prjCleanUUID(turnID)
	userID, profileID = prjCleanUUID(userID), prjCleanUUID(profileID)

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", VisualsTokenScope{}, fmt.Errorf("postgres: visuals token randomness: %w", err)
	}
	token := VisualsTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	scope := VisualsTokenScope{
		ProjectID: projectID, ConversationID: conversationID, TurnID: turnID,
		UserID: userID, ProfileID: profileID,
	}
	err := s.Pool.QueryRow(ctx, `
		WITH ok AS (
			SELECT ct.lease_expires_at
			FROM conversation_turns ct
			JOIN conversations c ON c.id = ct.conversation_id
			JOIN agent_profiles p
			  ON p.id = COALESCE(ct.agent_profile_id, c.agent_profile_id)
			JOIN memberships m ON m.project_id = c.project_id AND m.user_id = c.created_by
			  AND m.role IN ('maintainer', 'contributor')
			WHERE ct.id = $3 AND c.id = $2 AND c.project_id = $1
			  AND c.created_by = $5
			  AND c.status <> 'archived'
			  AND p.id = $6 AND p.visuals_enabled
			  AND `+visLiveTurnLease+`
			FOR SHARE OF p)
		INSERT INTO visuals_tokens
		    (id, token_sha256, project_id, conversation_id, turn_id, owner_user_id,
		     profile_id, created_at, expires_at)
		SELECT uuidv7(), $7, $1, $2, $3, $5, $6, now(),
		       LEAST(now() + make_interval(secs => $4::double precision),
		             ok.lease_expires_at)
		FROM ok
		RETURNING id, expires_at`,
		projectID, conversationID, turnID, ttl.Seconds(), userID, profileID,
		hashVisualsToken(token)).
		Scan(&scope.TokenID, &scope.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", VisualsTokenScope{}, fmt.Errorf(
			"%w: turn %s is not a live turn of conversation %s of project %s owned by %s on an opted-in profile stamped for that turn",
			ErrVisualsMintRefused, turnID, conversationID, projectID, userID)
	}
	if err != nil {
		return "", VisualsTokenScope{}, fmt.Errorf("postgres: insert visuals token: %w", err)
	}
	return token, scope, nil
}

// Resolve returns the scope of a presented token, or ErrVisualsTokenInvalid (which
// is ErrNotFound). Like the orchestrator resolver this does not look up a
// revocation and stop there: it re-checks the live state on every call, so a token
// dies the moment its reason dies —
//
//   - revoked, or past expires_at on the database clock;
//   - the conversation archived, or its project row gone;
//   - the profile row gone, its visuals_enabled turned off, or no longer the
//     profile the token's turn was stamped with (a turn stamped NULL is read
//     through the conversation's profile, the 00023 rule the mint applies);
//   - the turn no longer a turn of that conversation, or no longer holding a live
//     lease (ADR-0097 § 2: the turn's lease is the token's life);
//   - the owner no longer a maintainer or contributor of that project — the same
//     check ResolveOrchestratorToken applies, and with the same non-permanence: a
//     demotion kills the token, re-promotion inside the TTL revives it.
//
// A malformed token (wrong prefix, wrong length) is refused before the database is
// asked, so a probe cannot spend a query per guess.
func (s *VisualsTokenStore) Resolve(ctx context.Context, token string) (VisualsTokenScope, error) {
	if s == nil || s.Pool == nil {
		return VisualsTokenScope{}, errors.New("postgres: visuals token store has no pool")
	}
	if !strings.HasPrefix(token, VisualsTokenPrefix) || len(token) != len(VisualsTokenPrefix)+43 {
		return VisualsTokenScope{}, ErrVisualsTokenInvalid
	}
	var sc VisualsTokenScope
	err := s.Pool.QueryRow(ctx, `
		SELECT t.id, t.project_id, t.conversation_id, t.turn_id, t.owner_user_id, t.profile_id,
		       t.expires_at
		FROM visuals_tokens t
		JOIN conversations c ON c.id = t.conversation_id
		JOIN projects pr ON pr.id = t.project_id AND pr.id = c.project_id
		JOIN agent_profiles p ON p.id = t.profile_id
		JOIN conversation_turns ct ON ct.id = t.turn_id AND ct.conversation_id = t.conversation_id
		JOIN memberships m ON m.project_id = t.project_id AND m.user_id = t.owner_user_id
		  AND m.role IN ('maintainer', 'contributor')
		WHERE t.token_sha256 = $1
		  AND t.revoked_at IS NULL
		  AND t.expires_at > now() -- the database clock, like the mint
		  AND c.status <> 'archived'
		  AND COALESCE(ct.agent_profile_id, c.agent_profile_id) = t.profile_id
		  AND p.visuals_enabled
		  AND `+visLiveTurnLease,
		hashVisualsToken(token)).
		Scan(&sc.TokenID, &sc.ProjectID, &sc.ConversationID, &sc.TurnID, &sc.UserID,
			&sc.ProfileID, &sc.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return VisualsTokenScope{}, ErrVisualsTokenInvalid
	}
	if err != nil {
		return VisualsTokenScope{}, fmt.Errorf("postgres: resolve visuals token: %w", err)
	}
	return sc, nil
}

// RevokeForTurn ends every live token of one turn and returns how many it revoked.
// This is the turn-end revoke ADR-0097 § 2 states (the worker's turn teardown, and
// the reconciler's lost-worker pass for turns it disconnects). A turn id that
// holds no live token revokes nothing and is not an error; the id must be a uuid.
// revoked_at is the database clock.
func (s *VisualsTokenStore) RevokeForTurn(ctx context.Context, turnID string) (int64, error) {
	return s.revokeBy(ctx, "turn_id", turnID, "turn")
}

// RevokeForTurnTx is RevokeForTurn inside the caller's transaction. The
// reconciler uses it with the turn's interrupt or lost-worker write so the
// credential's revocation commits or rolls back with the state change that
// ended its authority.
func RevokeForTurnTx(ctx context.Context, q prjQuerier, turnID string) (int64, error) {
	return revokeVisualsTokensBy(ctx, q, "turn_id", turnID, "turn")
}

// RevokeForConversation ends every live token of one conversation. A chat
// close/archive write must call it in that write's transaction when archiving
// is implemented; Resolve independently refuses tokens of archived
// conversations in the meantime. See RevokeForTurn for the invariants (count,
// idempotence, database clock).
func (s *VisualsTokenStore) RevokeForConversation(ctx context.Context, conversationID string) (int64, error) {
	return s.revokeBy(ctx, "conversation_id", conversationID, "conversation")
}

// RevokeForProfile ends every live token minted on one agent profile.
//
// This is the function the profile write path calls when it takes visuals_enabled
// from true to false (ADR-0097 § 2: switching the flag off revokes the tokens it
// opted in), and it must run in the same transaction as the UPDATE of the profile
// row — the mint holds that row FOR SHARE while it checks the flag and inserts, so
// inside one transaction the two serialize and no token survives the write that
// turned its authority off. Its wired call site is agent_profiles_write.go's
// profile-update transaction (revokeVisualsOnProfileWrite there), which runs the
// transaction-taking RevokeForProfileTx rather than this pool-level form so the
// revoke and the profile UPDATE commit or roll back together. A profile
// version-restore write that starts naming the column owes the same call in its
// own transaction; the snapshot carries no opt-in today, so the restore cannot move
// the flag and has nothing to revoke.
//
// Resolve re-checks the flag on every call regardless, so a token this function
// misses answers 401 anyway; the revoke is what makes the revocation a fact of the
// write rather than a window until the next request. A delete of the profile row
// itself needs more than this call, because the FK is NO ACTION and a revoked row
// still names the profile: the token rows must be deleted with it (the consequence
// migration 00045 states for the purge order).
//
// The same limit holds for the flag, and the window is worth stating rather than
// papering over: "no token survives the write that turned its authority off" is
// true of the ROW at commit time, not of a request already in flight. The revoke
// serializes against the mint (the mint's FOR SHARE lock on the profile row) and it
// makes Resolve answer 401 from that instant, but a request that already passed
// Resolve and is inside PublishVisual's transaction is fenced by the turn lease
// alone — visuals.go's visLiveLease is what that write checks, not this flag and not
// revoked_at. So the worst an opted-out profile's in-flight publish can do is finish
// the one publish whose credential had already been validated, with at most one
// request in that window; it cannot mint again, cannot publish after its lease dies,
// and cannot publish a second document. The fence that closes the window is the turn
// lease (ADR-0097 § 2: the lease is the credential's life), and turning visuals off
// for a profile mid-turn is a display/authority decision, not a way to abort a write
// the server already accepted.
func (s *VisualsTokenStore) RevokeForProfile(ctx context.Context, profileID string) (int64, error) {
	if s == nil || s.Pool == nil {
		return 0, errors.New("postgres: visuals token store has no pool")
	}
	return RevokeForProfileTx(ctx, s.Pool, profileID)
}

// RevokeForProfileTx is RevokeForProfile inside the caller's transaction, for the
// one caller that must be inside a transaction: the profile write that turns
// visuals off (ADR-0097 § 2, and ADR-0097's own rollback bullet — "a profile write
// revokes that profile's live visuals tokens in the same transaction"). Run it on
// the same pgx.Tx that UPDATEd the profile row and the two serialize against the
// mint's FOR SHARE lock in one commit: either the flag is off and its tokens are
// revoked, or neither happened. A write rolled back revoked nothing.
//
// It is a package function rather than a *VisualsTokenStore method because the
// transaction carries the connection: the store's Pool field would be a lie about
// where the statement runs.
func RevokeForProfileTx(ctx context.Context, q prjQuerier, profileID string) (int64, error) {
	return revokeVisualsTokensBy(ctx, q, "profile_id", profileID, "profile")
}

// Extend is the renewal half of ADR-0097 § 2's TTL bullet: "the mint sets
// expires_at to the turn's current lease_expires_at, and the worker extends it with
// each successful lease renewal". It raises the expires_at of one turn's LIVE tokens
// to that turn's CURRENT lease_expires_at, never lowering one (a token minted for 5 s
// under a 30 s lease stays a 5 s token; a token clamped to a lease that has since
// been renewed grows with it) and never touching a revoked row.
//
// It runs on the database clock against the turn's own row in one statement, so the
// token can never outlive the lease the control plane thinks the turn holds: a turn
// whose lease is gone extends nothing and reports 0, which is the worker's cue that
// it lost the turn rather than that it has no tokens. A worker calls this right after
// the lease renewal it is granted, from the turn teardown path when it does not.
//
// A turn id that names no live token is not an error (0, nil); the id must be a uuid.
// Re-minting instead is not a substitute: the agent's ACP session fixed its
// Authorization header at session/new (the caveat ADR-0097 § 2 states and inherits
// from ADR-0095), so the credential in that session is the one that has to be kept
// alive.
func (s *VisualsTokenStore) Extend(ctx context.Context, turnID string) (int64, error) {
	if s == nil || s.Pool == nil {
		return 0, errors.New("postgres: visuals token store has no pool")
	}
	if !prjValidUUID(turnID) {
		return 0, fmt.Errorf("postgres: extend visuals tokens: turn id %q is not a uuid", turnID)
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE visuals_tokens t SET expires_at = GREATEST(t.expires_at, ct.lease_expires_at)
		FROM conversation_turns ct
		WHERE ct.id = t.turn_id AND t.turn_id = $1::uuid
		  AND t.revoked_at IS NULL
		  AND `+visLiveTurnLease, prjCleanUUID(turnID))
	if err != nil {
		return 0, fmt.Errorf("postgres: extend visuals tokens of turn %s: %w", turnID, err)
	}
	return tag.RowsAffected(), nil
}

// revokeBy is the pool-backed form of the three scope revokes.
func (s *VisualsTokenStore) revokeBy(ctx context.Context, column, id, what string) (int64, error) {
	if s == nil || s.Pool == nil {
		return 0, errors.New("postgres: visuals token store has no pool")
	}
	return revokeVisualsTokensBy(ctx, s.Pool, column, id, what)
}

// revokeVisualsTokensBy is the one revoke statement behind every scope: live rows
// only (an already revoked row keeps the revoked_at that records when it first
// died), the database clock as that value, and the partial index on
// (conversation_id, profile_id, turn_id) over live rows doing the lookup. It takes
// a prjQuerier so the same statement runs on the pool (a standalone revoke) or on
// the profile write's transaction (RevokeForProfileTx).
func revokeVisualsTokensBy(ctx context.Context, q prjQuerier, column, id, what string) (int64, error) {
	if q == nil {
		return 0, errors.New("postgres: revoke visuals tokens by " + what + ": no querier")
	}
	if !prjValidUUID(id) {
		return 0, fmt.Errorf("postgres: revoke visuals tokens by %s: %q is not a uuid", what, id)
	}
	tag, err := q.Exec(ctx, `
		UPDATE visuals_tokens SET revoked_at = now()
		WHERE `+column+` = $1::uuid AND revoked_at IS NULL`, prjCleanUUID(id))
	if err != nil {
		return 0, fmt.Errorf("postgres: revoke visuals tokens by %s: %w", what, err)
	}
	return tag.RowsAffected(), nil
}
