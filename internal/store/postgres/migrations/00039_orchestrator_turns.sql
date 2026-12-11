-- +goose Up
-- ADR-0095: a turn the project orchestrator sent on behalf of a person.
-- submitted_via gains 'orchestrator'; submitted_by_conversation_id names the
-- orchestrator conversation, set exactly when submitted_via is 'orchestrator'.

ALTER TABLE conversation_turns
    ADD COLUMN submitted_by_conversation_id uuid REFERENCES conversations (id);

ALTER TABLE conversation_turns
    DROP CONSTRAINT conversation_turns_submitted_via_is_honest;

ALTER TABLE conversation_turns
    ADD CONSTRAINT conversation_turns_submitted_via_is_honest
        CHECK (submitted_via IN ('human', 'schedule', 'issue_trigger', 'child_run', 'orchestrator'));

ALTER TABLE conversation_turns
    ADD CONSTRAINT conversation_turns_orchestrator_names_conversation
        CHECK ((submitted_via = 'orchestrator') = (submitted_by_conversation_id IS NOT NULL));

-- +goose Down

ALTER TABLE conversation_turns
    DROP CONSTRAINT IF EXISTS conversation_turns_orchestrator_names_conversation;

ALTER TABLE conversation_turns
    DROP CONSTRAINT IF EXISTS conversation_turns_submitted_via_is_honest;

ALTER TABLE conversation_turns
    ADD CONSTRAINT conversation_turns_submitted_via_is_honest
        CHECK (submitted_via IN ('human', 'schedule', 'issue_trigger', 'child_run'));

ALTER TABLE conversation_turns
    DROP COLUMN IF EXISTS submitted_by_conversation_id;
