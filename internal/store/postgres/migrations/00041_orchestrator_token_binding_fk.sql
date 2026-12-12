-- +goose Up
-- ADR-0095: a binding delete must not fail on a token that still names it.
-- ON DELETE SET NULL leaves the token row standing (its revocation history
-- survives; binding_id itself is cleared), and a BEFORE DELETE trigger revokes the binding's
-- live tokens in the deleting transaction itself, so a deleted binding's token
-- is dead immediately — no reconciler pass, no unbound-token sweep, and no
-- window in which a dead token still authenticates.
ALTER TABLE orchestrator_tokens DROP CONSTRAINT orchestrator_tokens_binding_id_fkey;
ALTER TABLE orchestrator_tokens
    ADD CONSTRAINT orchestrator_tokens_binding_id_fkey
    FOREIGN KEY (binding_id) REFERENCES acp_session_bindings (id) ON DELETE SET NULL;

-- 00040's index on binding_id is partial (WHERE revoked_at IS NULL), so the
-- FK's SET NULL action cannot use it: on every binding delete Postgres would
-- otherwise scan orchestrator_tokens for the rows to null. A plain index on
-- the FK column serves both that action and the trigger's lookup.
CREATE INDEX orchestrator_tokens_binding_id_all_idx ON orchestrator_tokens (binding_id);

-- +goose StatementBegin
-- The tokens table lives in the bindings table's own schema: the body names it
-- through TG_TABLE_SCHEMA, and the function's search_path is pg_catalog only,
-- so no schema on the deleting session's path can shadow it. SECURITY DEFINER
-- (the migration owner) so a role that may delete bindings needs no UPDATE
-- grant on orchestrator_tokens; the body refuses any other trigger table and
-- updates only orchestrator_tokens in that table's schema.
CREATE FUNCTION orchestrator_tokens_revoke_on_binding_delete() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog
AS $$
BEGIN
    -- A definer function: refuse to run for any table but the bindings table
    -- (someone attaching it elsewhere must not borrow the owner's rights).
    IF TG_TABLE_NAME OPERATOR(pg_catalog.<>) 'acp_session_bindings' THEN
        RAISE EXCEPTION 'orchestrator_tokens_revoke_on_binding_delete fires only on acp_session_bindings';
    END IF;
    EXECUTE format('UPDATE %I.orchestrator_tokens SET revoked_at = now() WHERE binding_id = $1 AND revoked_at IS NULL',
                   TG_TABLE_SCHEMA)
    USING OLD.id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION orchestrator_tokens_revoke_on_binding_delete() FROM PUBLIC;

CREATE TRIGGER orchestrator_tokens_revoke_on_binding_delete_trigger
    BEFORE DELETE ON acp_session_bindings
    FOR EACH ROW
    EXECUTE FUNCTION orchestrator_tokens_revoke_on_binding_delete();

-- +goose Down
DROP TRIGGER IF EXISTS orchestrator_tokens_revoke_on_binding_delete_trigger ON acp_session_bindings;
DROP FUNCTION IF EXISTS orchestrator_tokens_revoke_on_binding_delete();
DROP INDEX IF EXISTS orchestrator_tokens_binding_id_all_idx;
ALTER TABLE orchestrator_tokens DROP CONSTRAINT orchestrator_tokens_binding_id_fkey;
ALTER TABLE orchestrator_tokens
    ADD CONSTRAINT orchestrator_tokens_binding_id_fkey
    FOREIGN KEY (binding_id) REFERENCES acp_session_bindings (id);
