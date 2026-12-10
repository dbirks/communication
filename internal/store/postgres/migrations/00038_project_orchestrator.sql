-- 00038 — ADR-0095 (a project orchestrator): the storage the orchestrator needs.
--
-- What is here and why:
--
--   * projects.orchestrator_profile_id — the agent profile the project's
--     orchestrator session runs. NULL is "this project has no orchestrator", a
--     real state (the default for every existing project). ON DELETE SET NULL for
--     the same reason as default_agent_profile_id (00036): deleting a profile
--     must not refuse or orphan.
--   * repositories.orchestrator_answers — how far the orchestrator may answer
--     permission prompts raised by sessions in this repository (ADR-0095 § 6):
--     'off' (never; prompts stay with people), 'routine' (only in-sandbox
--     prompts), 'all'. NOT NULL DEFAULT 'off': every existing repository keeps
--     the behavior it had — no agent answers its prompts.
--   * conversations.kind — 'chat' for every conversation that exists, or
--     'orchestrator' for the project's orchestrator session. The session tool
--     service refuses orchestrator conversations as targets (no recursion).
--     At most one open orchestrator per (project, owner): a partial unique index
--     over status <> 'archived'.
--   * permission_requests: decided_by_kind gains 'orchestrator'. An orchestrator
--     answer names the person it acted for in decided_by (the orchestrator acts
--     with that person's narrowed authority, ADR-0095 § 3) and the orchestrator
--     conversation in the new decided_by_conversation_id, so "who answered this
--     and on whose behalf" is one row read.
--   * orchestrator_tokens — the agent-held credential (ADR-0095 § 4). Only the
--     SHA-256 of the token is stored; the token itself exists in the pod's token
--     file and nowhere else. Bound to one project, one orchestrator
--     conversation and its owner; expires_at bounds it to the turn lease and
--     revoked_at ends it early (conversation closed, access lost).
--
-- Forward-only per ADR-0003/0013: additive columns with defaults, one new
-- table, one CHECK widened. The Down section exists for test resets only.

-- +goose Up
ALTER TABLE projects
    ADD COLUMN orchestrator_profile_id uuid
        REFERENCES agent_profiles (id) ON DELETE SET NULL;

ALTER TABLE repositories
    ADD COLUMN orchestrator_answers text NOT NULL DEFAULT 'off'
        CHECK (orchestrator_answers IN ('off', 'routine', 'all'));

ALTER TABLE conversations
    ADD COLUMN kind text NOT NULL DEFAULT 'chat'
        CHECK (kind IN ('chat', 'orchestrator'));

-- One open (not archived) orchestrator per project and owner.
CREATE UNIQUE INDEX conversations_one_orchestrator
    ON conversations (project_id, created_by)
    WHERE kind = 'orchestrator' AND status <> 'archived';

ALTER TABLE permission_requests
    ADD COLUMN decided_by_conversation_id uuid REFERENCES conversations (id);

ALTER TABLE permission_requests
    DROP CONSTRAINT permission_requests_decided_by_kind_check;
ALTER TABLE permission_requests
    ADD CONSTRAINT permission_requests_decided_by_kind_check
        CHECK (decided_by_kind IN ('user', 'policy', 'orchestrator'));

ALTER TABLE permission_requests
    DROP CONSTRAINT permission_request_decision_is_answered;
ALTER TABLE permission_requests
    ADD CONSTRAINT permission_request_decision_is_answered CHECK (
        (status = 'decided' AND decision_option_id IS NOT NULL
           AND ((decided_by_kind = 'user'   AND decided_by IS NOT NULL)
             OR (decided_by_kind = 'policy' AND decided_by_policy IS NOT NULL)
             OR (decided_by_kind = 'orchestrator' AND decided_by IS NOT NULL
                 AND decided_by_conversation_id IS NOT NULL)))
     OR (status <> 'decided' AND decided_by IS NULL
        AND decision_option_id IS NULL AND decided_by_policy IS NULL
        AND decided_by_conversation_id IS NULL)
    );

CREATE TABLE orchestrator_tokens (
    id              uuid        PRIMARY KEY,
    token_sha256    bytea       NOT NULL UNIQUE CHECK (length(token_sha256) = 32),
    project_id      uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    conversation_id uuid        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    revoked_at      timestamptz,
    CHECK (expires_at > created_at)
);
CREATE INDEX orchestrator_tokens_conversation ON orchestrator_tokens (conversation_id);

-- +goose Down
-- Test-reset only; production is forward-only (ADR-0013).
DROP TABLE IF EXISTS orchestrator_tokens;
ALTER TABLE permission_requests
    DROP CONSTRAINT permission_request_decision_is_answered;
ALTER TABLE permission_requests
    ADD CONSTRAINT permission_request_decision_is_answered CHECK (
        (status = 'decided' AND decision_option_id IS NOT NULL
           AND ((decided_by_kind = 'user'   AND decided_by IS NOT NULL)
             OR (decided_by_kind = 'policy' AND decided_by_policy IS NOT NULL)))
     OR (status <> 'decided' AND decided_by IS NULL
        AND decision_option_id IS NULL AND decided_by_policy IS NULL)
    );
ALTER TABLE permission_requests
    DROP CONSTRAINT permission_requests_decided_by_kind_check;
ALTER TABLE permission_requests
    ADD CONSTRAINT permission_requests_decided_by_kind_check
        CHECK (decided_by_kind IN ('user', 'policy'));
ALTER TABLE permission_requests DROP COLUMN IF EXISTS decided_by_conversation_id;
DROP INDEX IF EXISTS conversations_one_orchestrator;
ALTER TABLE conversations DROP COLUMN IF EXISTS kind;
ALTER TABLE repositories DROP COLUMN IF EXISTS orchestrator_answers;
ALTER TABLE projects DROP COLUMN IF EXISTS orchestrator_profile_id;
