-- +goose Up
-- ADR-0095 note 13: 00041's binding-delete trigger function becomes SECURITY
-- DEFINER (the migration owner), so a role that may delete bindings needs no
-- UPDATE grant on orchestrator_tokens. A definer function must not lend the
-- owner's rights elsewhere: it refuses any trigger table but
-- acp_session_bindings, keeps search_path = pg_catalog and names the tokens
-- table through TG_TABLE_SCHEMA, and PUBLIC may not execute it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION orchestrator_tokens_revoke_on_binding_delete() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog
AS $$
BEGIN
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

-- +goose Down
GRANT EXECUTE ON FUNCTION orchestrator_tokens_revoke_on_binding_delete() TO PUBLIC;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION orchestrator_tokens_revoke_on_binding_delete() RETURNS trigger
    LANGUAGE plpgsql SECURITY INVOKER
    SET search_path = pg_catalog
AS $$
BEGIN
    EXECUTE format('UPDATE %I.orchestrator_tokens SET revoked_at = now() WHERE binding_id = $1 AND revoked_at IS NULL',
                   TG_TABLE_SCHEMA)
    USING OLD.id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
