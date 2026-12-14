-- 00045 — ADR-0097 § 2 (agent visuals): the visuals token, the credential the
-- `visuals` tool service authenticates with.
--
-- What is here and why:
--
--   * visuals_tokens — the agent-held credential, shaped from orchestrator_tokens
--     (00038, in the form 00040..00042 left it) and narrowed to one turn:
--       - only the SHA-256 of the token is stored (`token_sha256`, unique, fixed
--         32-byte length), so a database read cannot hand out a live credential;
--         the token string exists in the turn's token file and nowhere else;
--       - bound to (project, conversation, owner) exactly as the orchestrator
--         token is, plus `turn_id`: the authority lasts one turn, not one
--         session, so the row names the turn whose lease bounds it and whose
--         end revokes it (RevokeForTurn);
--       - `profile_id` records the agent profile the mint checked — the row that
--         carries `visuals_enabled` (00043). The mint refuses unless that flag
--         is on AND the profile is the one the turn was stamped with
--         (`conversation_turns.agent_profile_id`, 00023, read through the
--         conversation for the rows 00023 left NULL). Resolve re-checks both live,
--         so switching the flag off kills the token from that moment; a revoke is
--         the eager half of that write (RevokeForProfileTx, in the profile write's
--         own transaction) rather than a window until the next resolve. Note the
--         divergence from 00036/00038, whose profile pointers are
--         `ON DELETE SET NULL`: this column cannot follow that rule, because a
--         credential with no profile would be a live authority with no recorded
--         opt-in — see the NO ACTION consequence below;
--       - `expires_at` is ADR-0097 § 2's bound, computed in the mint's own
--         statement as LEAST(now() + ttl, <the turn's lease_expires_at>): a caller
--         may mint a shorter credential than the turn deserves, never a longer one,
--         and the worker raises it with Extend as it renews the lease. It comes from
--         the database clock at mint (never a worker's) and every expiry comparison
--         reads `now()` in the database too, the same discipline that keeps a fast
--         worker clock from stretching an orchestrator token's life;
--         CHECK (expires_at > created_at) makes an already-dead mint
--         unrepresentable, which is why the store refuses a ttl under a microsecond
--         rather than letting the insert die as a raw 23514;
--       - `revoked_at IS NOT NULL` is a deliberate end: turn over, conversation
--         closed, owner removed, profile's flag off. Revoked rows survive for
--         the audit history, exactly like orchestrator revocations.
--   * The FK form is 00038's final one: CASCADE down the ownership chain
--     (project, conversation, user — a gone tenant takes its credentials with
--     it), NO ACTION on the turn and the profile (a token must be revoked, not
--     erased by a delete that thinks it is tidying up history or repainting a
--     profile). The consequences are stated where they bite, and both are tested
--     rather than assumed (visuals_tokens_test.go's
--     TestVisualsTokenRowHoldsItsTurn and
--     TestVisualsTokenConversationCascadeFreesItsTurn):
--       - a turn cannot be deleted while any credential names it, live or revoked:
--         the purge path that works is the conversation's, and ONE statement that
--         deletes the conversation with its turns succeeds — the NO ACTION on the
--         turn nested under this CASCADE does not deadlock it (the shape migration
--         00041 had to fix for an orchestrator binding), because Postgres checks it
--         after the statement, when both sides are gone, and the CASCADE has carried
--         the credential rows away. A bare DELETE at the project or conversation
--         level is refused first by 00003's own NO ACTION children (memberships,
--         conversation_control, the turn rows), so no single-table cascade exists at
--         either level and none should be claimed here;
--       - a profile delete is refused while a token names it, and a revoke does NOT
--         unblock it: RevokeForProfile sets revoked_at and leaves the row, which
--         still names the profile. Removing the rows is what frees the delete, the
--         same teardown obligation migration 00043 places on a visual document's
--         history — so the flag write calls RevokeForProfile to make the revocation
--         atomic, never to make room for a delete. The partial index on
--         (conversation_id, profile_id, turn_id)
--     over live rows serves the three revoke-by-scope statements without a full
--     scan, and the plain turn_id index serves the turn-end revoke, which names
--     only the turn.
--
-- Forward-only per ADR-0013: one new table, no touched rows. The Down section
-- exists for test resets only.

-- +goose Up
CREATE TABLE visuals_tokens (
    id              uuid        PRIMARY KEY,
    token_sha256    bytea       NOT NULL UNIQUE CHECK (length(token_sha256) = 32),
    project_id      uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    conversation_id uuid        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    turn_id         uuid        NOT NULL REFERENCES conversation_turns (id),
    owner_user_id   uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id      uuid        NOT NULL REFERENCES agent_profiles (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    revoked_at      timestamptz,
    CHECK (expires_at > created_at)
);

CREATE INDEX visuals_tokens_turn_idx ON visuals_tokens (turn_id);

CREATE INDEX visuals_tokens_live_scope_idx ON visuals_tokens (conversation_id, profile_id, turn_id)
    WHERE revoked_at IS NULL;

-- +goose Down
-- Test-reset only; production is forward-only (ADR-0013).
DROP TABLE IF EXISTS visuals_tokens;
