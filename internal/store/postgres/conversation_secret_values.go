package postgres

// ConversationSecretValues is ADR-0097 § 3's secret scan for the agent's visuals
// writes, and the reason `api.VisualsDeps` takes a *provider* rather than a static
// hook.
//
// The threat is the one RunSecretValues (run_secret_values.go) closes for
// `artifact.publish`, wearing different clothes: an agent on a visuals-enabled
// profile is handed its turn's mounts — `env` included, ADR-0018 D4 — and its
// diagram repeats one of those values into a body, which is a row any member of
// the project can read back for as long as the conversation stands. The store's
// own defence (internal/store/postgres/visuals.go visPrepare) can only scrub with
// what it is handed, and API replicas are stateless: the plaintext lives on the
// worker that materialized it, so a static `func(string) (string, int)` mounted
// once at serve cannot name it. Handing every turn a blank redactor is the false
// claim ADR-0097 § 3 used to carry, and this file is what replaces it.
//
// So the scan asks the ledger instead of the unit, exactly as § 4 step 9 does.
// `secret_materializations` records every turn-scope delivery this project made
// and to which turn, so "which values could anything in this conversation have
// held" is a join. Declared-but-never-delivered mounts are deliberately not
// resolved, for all three reasons run_secret_values.go's header gives: no process
// ever held the value, resolving it would assert an authorization that never
// happened (turning fail-closed into fail-randomly over a dropped allowlist
// entry), and it would widen plaintext exposure past the conversation's own
// history. Attempt-scope rows are excluded on the same reading: a pipeline
// process is not this chat's agent, and its mounts are scanned where they are
// held (§ 4 step 9), not here.
//
// Values are never logged and never persisted: they are decrypted into clones
// held by the returned hook, and the handler wipes them the moment its write
// returns. A conversation that held no secret values needs no keyring and gets a
// nil hook, which the store reads honestly as "nothing to scrub"; a conversation
// whose ledger says values were delivered and which this process cannot decrypt is
// an error, and the route answers 503 with no row written (ADR-0020 D4's rule that
// "the scanner is broken" must stay distinguishable from "the scanner saw
// nothing").

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/secrets"
)

// ConversationSecretValues answers "which secret values did this conversation
// hold" for the visuals write paths. It resolves through the same
// secrets.Resolver + keyring path the materializer uses — one path from
// ciphertext to plaintext in this process, so the scan cannot become a second,
// weaker one.
type ConversationSecretValues struct {
	Pool *pgxpool.Pool
	// Secrets is the version source plus the keyring (the *SecretStore serve
	// already builds for its own secret routes). A nil Keys is refused by
	// secrets.NewResolver, so a keyring-less replica fails the write rather than
	// quietly scanning nothing.
	Secrets *SecretStore
}

// conversationScope is the conversation's own tenant pair: the resolver's scope
// axis is checked against the row, never against whatever the caller asserted.
type conversationScope struct {
	organizationID string
	projectID      string
}

// ListForConversation returns the conversation's materialized (secret, version)
// pairs with the ids the ledger gives them, in the conversation's own scope.
// Correlation is the ledger's: `m.turn_id` joined to `conversation_turns.id`, and
// `m.project_id = $1` means a row that somehow crossed projects yields nothing
// rather than another project's value.
//
// The profile that travelled with each row is the identity that passed the
// allowlist axis when the value was delivered: the turn's stamped profile, with
// the conversation's current one behind it for rows written before 00023. The
// organization comes from the project the conversation names, never from the
// caller.
//
// A conversation that was never handed a value returns an empty slice: a fact
// about the project's mounts, not a failure.
func (v *ConversationSecretValues) ListForConversation(ctx context.Context, projectID, conversationID string) ([]runSecretRef, conversationScope, error) {
	none := conversationScope{}
	if v == nil || v.Pool == nil {
		return nil, none, errors.New("postgres: conversation secret scanner has no pool")
	}
	if !prjValidUUID(projectID) || !prjValidUUID(conversationID) {
		return nil, none, errors.New("postgres: conversation secret scanner needs a project and a conversation id")
	}
	rows, err := v.Pool.Query(ctx, `
		SELECT p.organization_id::text, m.project_id::text,
		       m.secret_id::text, m.secret_version,
		       COALESCE(t.agent_profile_id::text, cv.agent_profile_id::text, '')
		FROM secret_materializations m
		JOIN conversation_turns t   ON t.id = m.turn_id
		JOIN conversations cv       ON cv.id = t.conversation_id AND m.project_id = cv.project_id
		JOIN projects p             ON p.id = cv.project_id
		WHERE t.conversation_id = $2::uuid AND m.project_id = $1::uuid
		  AND m.attempt_id IS NULL
		ORDER BY m.secret_id, m.secret_version`, projectID, conversationID)
	if err != nil {
		return nil, none, fmt.Errorf("postgres: list conversation materializations: %w", err)
	}
	defer rows.Close()

	var (
		refs  []runSecretRef
		orgID string
		prjID string
	)
	seen := map[[2]string]bool{}
	for rows.Next() {
		var ref runSecretRef
		if err := rows.Scan(&orgID, &prjID, &ref.secretID, &ref.version, &ref.profileID); err != nil {
			return nil, none, fmt.Errorf("postgres: scan conversation materialization: %w", err)
		}
		// Same secret, same version, same profile: one resolve. A long chat
		// re-materializes the same value on nearly every turn.
		key := [2]string{ref.secretID, fmt.Sprint(ref.version) + "\x00" + ref.profileID}
		if seen[key] {
			continue
		}
		seen[key] = true
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, none, fmt.Errorf("postgres: read conversation materializations: %w", err)
	}
	if len(refs) > 0 && prjID == "" {
		// Unreachable given the join; the guard stands so a scanner can never be
		// talked into an unscoped resolve by a row shape that changed.
		return nil, none, errors.New("postgres: conversation materialization row names no project")
	}
	return refs, conversationScope{organizationID: orgID, projectID: prjID}, nil
}

// Values resolves the plaintext of everything the conversation held, in the
// ledger's order. Every caller is responsible for wiping what it gets: the
// returned slices are the only copies.
//
// Any refusal is returned as an error and the partially-resolved set is wiped
// first, so a conversation with one unreadable secret publishes nothing at all
// rather than publishing a scan over the subset that happened to decrypt.
func (v *ConversationSecretValues) Values(ctx context.Context, projectID, conversationID string) ([][]byte, error) {
	refs, scope, err := v.ListForConversation(ctx, projectID, conversationID)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(refs))
	wipe := func() {
		for _, clone := range out {
			clear(clone)
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	if v.Secrets == nil || v.Secrets.Keys == nil {
		wipe()
		return nil, errors.New("postgres: conversation secret scanner has no keyring")
	}
	resolver, err := secrets.NewResolver(v.Secrets, v.Secrets.Keys)
	if err != nil {
		wipe()
		return nil, err
	}
	for _, ref := range refs {
		// Authorized:true means what it means in unit_secrets.go and in
		// RunSecretValues: the role question was answered when the mount was
		// declared through the gated API, and the ledger row proves this exact
		// version was already delivered to this conversation under this profile.
		// This call re-opens a value that already exists in the conversation's
		// history; it authorizes nothing new. A profile since dropped from the
		// allowlist, or a version since revoked, fails here — which is the write
		// failing, never an unscrubbed body shipping.
		res, err := resolver.Resolve(ctx, secrets.Attempt{
			ProjectID: scope.projectID, OrganizationID: scope.organizationID,
			AgentProfileID: ref.profileID, Authorized: true,
		}, ref.secretID, ref.version)
		if err != nil {
			wipe()
			return nil, fmt.Errorf("postgres: resolve conversation secret %s for the visuals scan: %s",
				ref.secretID, resolveFailureReason(err))
		}
		clone := append([]byte(nil), res.Value.Bytes()...)
		// The resolver's own buffer is done with: the clone is the only copy.
		res.Value.Zero()
		out = append(out, clone)
	}
	return out, nil
}

// APIVisualsDeps is the visuals mount serve registers, built in one place so the
// secret scan cannot be left out of it. A replica with no keyring gets a Redactor
// that ERRORS on any conversation the ledger says holds a value — the write then
// answers 503 and stores nothing — rather than a nil hook that quietly stores
// whatever it was handed: ADR-0097 § 3's promise is fail-closed, and this is the
// only seam through which the routes are mounted.
func APIVisualsDeps(pool *pgxpool.Pool, keys secrets.KeyProvider, conversations api.VisualsConversations) api.VisualsDeps {
	scanner := &ConversationSecretValues{Pool: pool, Secrets: &SecretStore{Pool: pool, Keys: keys}}
	return api.VisualsDeps{
		Store:         APIVisualStore{S: &VisualStore{Pool: pool}},
		Tokens:        APIVisualsTokens{Tokens: &VisualsTokenStore{Pool: pool}},
		Conversations: conversations,
		Redactor:      scanner.Redactor,
	}
}

// Redactor is the shape `api.VisualsDeps.Redactor` wants: one call per write, and
// a hook that has counted nothing before this request. A nil hook means the
// conversation holds no secret values at all, which the store reports honestly as
// redaction_count 0. The values live in the closure until wipe runs, so a handler
// holds it only as long as its own write — and wipe is never nil, so the defer
// needs no guard.
func (v *ConversationSecretValues) Redactor(ctx context.Context, projectID, conversationID string) (redact func(string) (string, int), wipe func(), err error) {
	values, err := v.Values(ctx, projectID, conversationID)
	if err != nil {
		return nil, nil, err
	}
	if len(values) == 0 {
		return nil, func() {}, nil
	}
	// The hook is built per call rather than reused: its replacement count is this
	// request's, and a shared hook would report the conversation's whole history
	// against one body.
	hook := redactionHook(values)
	return hook, func() {
		for _, value := range values {
			clear(value)
		}
	}, nil
}
