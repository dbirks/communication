-- +goose Up
-- ADR-0095: an orchestrator token names the agent-session binding it was
-- minted for, so whoever closes that binding (a replacing session, the
-- reconciler after the worker died) revokes exactly that token.
ALTER TABLE orchestrator_tokens
    ADD COLUMN binding_id uuid REFERENCES acp_session_bindings (id);

CREATE INDEX orchestrator_tokens_binding_idx ON orchestrator_tokens (binding_id)
    WHERE binding_id IS NOT NULL AND revoked_at IS NULL;

-- +goose Down
DROP INDEX orchestrator_tokens_binding_idx;
ALTER TABLE orchestrator_tokens DROP COLUMN binding_id;
