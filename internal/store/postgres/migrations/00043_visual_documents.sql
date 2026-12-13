-- 00043 — ADR-0097 § 3 (agent visuals): two tables and one profile flag.
--
-- What is here and why:
--
--   * visual_documents — the identity and the head pointer of one visual
--     document in one conversation. `title` and `lens` are carried on the
--     document row because the list reads (the chat's "Shows" rail, the bearer
--     list) must answer without loading a body; both come from the parsed body,
--     which is the only authority for them, so the writer never takes them from
--     a caller's word. `head_revision` is the compare-and-swap target of
--     `revise`: it moves only by the insert-plus-bump transaction, never by an
--     UPDATE of a stored body.
--   * visual_revisions — the fact. Immutable: the store has no UPDATE of `body`
--     or of `turn_id`, and the primary key is (document_id, revision) so a
--     replayed insert is a key violation rather than a second head. `body` is
--     jsonb and is *the redacted body* — what a reader sees is what was stored.
--     `stale` is the cached staleness answer ADR-0097 § 4 computes on read, and
--     it is the only column here a later write may change.
--   * agent_profiles.visuals_enabled — the per-profile opt-in spec 08 demands
--     and ADR-0097 § 2 states plainly: a token is minted only for a profile
--     with the flag on. NOT NULL DEFAULT false keeps every existing profile
--     (and every team deployment) exactly as opted out as it is today; the
--     local profile's bootstrap opts its own seeded profile in by writing the
--     column, which is not this migration's business.
--
-- Forward-only per ADR-0013: the Down section exists for test resets only, and
-- it goes in dependency order — revisions, then documents, then the column —
-- which is the order ADR-0097's own Migration/rollback section states and the
-- order the statements at the bottom of this file are written in: a
-- documents-first drop would fail on the revisions' foreign key.

-- +goose Up
CREATE TABLE visual_documents (
    id                  uuid        PRIMARY KEY DEFAULT uuidv7(),
    project_id          uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    conversation_id     uuid        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    created_by_turn_id  uuid        NOT NULL REFERENCES conversation_turns (id),
    title               text        NOT NULL CHECK (length (title) BETWEEN 1 AND 200),
    lens                text        NOT NULL CHECK (lens IN ('graph', 'tree')),
    head_revision       integer     NOT NULL CHECK (head_revision >= 1),
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- The list read of one conversation, newest activity first.
CREATE INDEX visual_documents_project_conversation_idx
    ON visual_documents (project_id, conversation_id, updated_at);

CREATE TABLE visual_revisions (
    document_id uuid     NOT NULL REFERENCES visual_documents (id) ON DELETE CASCADE,
    revision    integer  NOT NULL CHECK (revision >= 1),
    body        jsonb    NOT NULL,
    turn_id     uuid     NOT NULL REFERENCES conversation_turns (id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    stale       boolean  NOT NULL DEFAULT false,
    PRIMARY KEY (document_id, revision)
);

ALTER TABLE agent_profiles
    ADD COLUMN visuals_enabled boolean NOT NULL DEFAULT false;

-- +goose Down
DROP TABLE visual_revisions;
DROP TABLE visual_documents;
ALTER TABLE agent_profiles DROP COLUMN visuals_enabled;
