-- 00037 — ADR-0093 point 1 (prepare the repository's declared environment):
-- repositories gains the one column the repository page's environment
-- override picker needs, so a maintainer can tell the worker which
-- environment kind the repository's chats prepare.
--
-- What is here and why:
--
--   * repositories.environment_override — the override the worker hands its
--     environment preparation: 'auto' (detect from the declaration files),
--     'none' (never prepare, base image even when a declaration file exists)
--     or one of the five kinds (mise, tool-versions, devbox, devenv, flake).
--     The same word set environment.ParseOverride accepts, pinned here as a
--     CHECK so a hand-written psql statement cannot plant a value the worker
--     would refuse at Detect time.
--   * NOT NULL DEFAULT 'auto' — unlike ADR-0086's nullable profile id, every
--     repository always has an answer, and 'auto' (detection) is the answer
--     that existed before the column: the default backfills every existing
--     row with the behavior it already had, so nothing changes for anyone
--     who never touched the picker. There is no "unset" state to represent,
--     so the column is not nullable.
--   * No FK, no trigger, no index: the value is a closed vocabulary owned by
--     the CHECK, read on the repository row and in the worker's turn read,
--     and written by one PATCH — the same profile as default_agent_profile_id
--     (00036) minus the reference.
--
-- Forward-only per ADR-0003/0013: one new NOT NULL column with a default, no
-- row rewritten, no existing column touched. The Down section exists for test
-- resets only.

-- +goose Up
ALTER TABLE repositories
    ADD COLUMN environment_override text NOT NULL DEFAULT 'auto'
        CHECK (environment_override IN
               ('auto', 'none', 'mise', 'tool-versions', 'devbox', 'devenv', 'flake'));

-- +goose Down
-- Test-reset only; production is forward-only (ADR-0013).
ALTER TABLE repositories DROP COLUMN IF EXISTS environment_override;
