-- 00044 — ADR-0096 § 2 (L-D2) and § 3 (L-D3): the `os_user` execution policy
-- and the in-place folder's recorded policy. Contract and schema only; no
-- behaviour rides this file, and every writer that could name the new value is
-- still closed (the store refuses `os_user` unless the deployment says it is
-- `communication local`, and the team API never says it).
--
-- What is here and why:
--
--   * agent_profiles.permission_mode gains a fifth recorded value, `os_user`.
--     It is a value of the PERMISSION axis, never a new sandbox_enforcement
--     mode: ADR-0096 § 2.5 keeps `required`, `permissive-dev` and `disabled`
--     untouched (internal/domain/sandbox.go), so no unsandboxed local run can
--     ever read as a sandboxed one and no team-mode vocabulary moves.
--   * The pair CHECK is the mode's own claim, enforced here rather than
--     trusted to the writer, exactly as 00025 does for
--     autonomous_within_sandbox. `os_user` states that the process runs as the
--     user's own OS account with that account's filesystem reach, so it may
--     only stand beside an enforcement axis that makes no boundary claim:
--     `permissive-dev` or `disabled`. A row pairing `os_user` with `required`
--     is a contradiction — the profile would say "sandboxed" and "unsandboxed"
--     in the same breath — and the database refuses it. `local` registers its
--     worker as `permissive-dev` (cmd/communication/local.go), so the honest
--     arm is the reachable one.
--   * workers.local_profile is how a worker says "I am this installation's
--     local worker", which nothing could say before: the registry carried only
--     name/hostname/version plus the sandbox facts (00001, 00004, 00005). It is
--     NOT NULL DEFAULT false, so every worker row that exists today — and every
--     team worker that registers tomorrow — is a non-local worker unchanged.
--     This migration only adds the column; B2 writes it and the claim guard
--     reads it.
--   * repositories.kind / local_vcs / execution_policy, plus their pair CHECK,
--     are L-D3's in-place folders recorded on the entity ADR-0067 already binds
--     conversations to (no parallel `local_folders` table, so the binding
--     chain, the repo page and the thread filter keep working). `kind` is the
--     closed vocabulary git/local_folder with `git` as the default, so an
--     untouched repository is exactly what it was. `local_vcs` says what the
--     folder's version control is (`git` or explicitly `none`) and is NOT NULL
--     by the pair rule, never "unset", because L-D3 § 4 requires the UI to say
--     "no checkpoint, no rollback" for the non-git case rather than guess.
--     `execution_policy` is L-D2 § 2's explicit per-folder opt-in: a folder is
--     chatted in only after its policy is chosen, and `os_user` is the only
--     policy there is to choose, so the column admits exactly that one value.
--     `git_url` keeps holding `file:///abs/path` for a local folder — an
--     accepted form already (internal/api/projects.go) — so no column moves.
--
-- Forward-only per ADR-0013: no existing row changes meaning (no row can carry
-- `os_user` before this migration, and every repositories row satisfies the pair
-- CHECK through the `kind` default). The Down section exists for test resets
-- only.

-- +goose Up
ALTER TABLE agent_profiles
    DROP CONSTRAINT agent_profiles_permission_mode_check;

ALTER TABLE agent_profiles
    ADD CONSTRAINT agent_profiles_permission_mode_check
    CHECK (permission_mode IN ('ask', 'preapproved_within_sandbox', 'deny',
                               'autonomous_within_sandbox', 'os_user'));

ALTER TABLE agent_profiles
    ADD CONSTRAINT agent_profiles_os_user_needs_unsandboxed_enforcement
    CHECK (permission_mode <> 'os_user'
           OR sandbox_enforcement IN ('permissive-dev', 'disabled'));

ALTER TABLE workers
    ADD COLUMN local_profile boolean NOT NULL DEFAULT false;

ALTER TABLE repositories
    ADD COLUMN kind text NOT NULL DEFAULT 'git' CHECK (kind IN ('git', 'local_folder'));

ALTER TABLE repositories
    ADD COLUMN local_vcs text CHECK (local_vcs IS NULL OR local_vcs IN ('git', 'none'));

ALTER TABLE repositories
    ADD COLUMN execution_policy text CHECK (execution_policy IS NULL OR execution_policy = 'os_user');

ALTER TABLE repositories
    ADD CONSTRAINT repositories_local_folder_pair CHECK (
        (kind = 'local_folder' AND execution_policy IS NOT NULL AND local_vcs IS NOT NULL)
        OR (kind = 'git' AND execution_policy IS NULL AND local_vcs IS NULL));

-- +goose Down
-- Two of the three shapes refuse this reset on their own, and the third cannot,
-- so the guard below is what makes the file honest about it:
--
--   * agent_profiles: restoring the four-value permission_mode CHECK fails with
--     `check constraint "agent_profiles_permission_mode_check" is violated by
--     some row` while any profile still carries `os_user`. Postgres refuses the
--     reset; nothing is deleted. (Observed, and asserted by
--     TestLocalProfileMigration00044RoundTrip.)
--   * repositories: a DROP COLUMN validates NOTHING — dropping `kind` would
--     silently erase a live folder's recorded policy, and a later `up` would
--     hand the same row back as a `kind='git'` repository whose git_url is the
--     folder path. So the DO block below REFUSES the reset while any
--     `repositories` row has `kind = 'local_folder'`, before a single drop runs,
--     which is the only way this file can honestly say a folder binding is never
--     deleted by a rollback.
--   * workers.local_profile is dropped without a guard, and that claim is
--     deliberately small: the column carries a registration fact a worker
--     re-states on its next registration (L2-B2 writes it), not a policy somebody
--     chose, so no user decision is lost with it.
--
-- The rule for a test reset that does hold folder rows or `os_user` profiles is
-- the same one 00025's Down states for autonomous_within_sandbox: delete the rows
-- explicitly, never from this file.
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM repositories WHERE kind = 'local_folder') THEN
        RAISE EXCEPTION
            '00044 Down refuses to drop the folder columns while any repositories row is a local_folder: a rollback must not silently delete a recorded folder policy (delete the row explicitly instead)';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE repositories
    DROP CONSTRAINT IF EXISTS repositories_local_folder_pair;

ALTER TABLE repositories
    DROP COLUMN IF EXISTS execution_policy;

ALTER TABLE repositories
    DROP COLUMN IF EXISTS local_vcs;

ALTER TABLE repositories
    DROP COLUMN IF EXISTS kind;

ALTER TABLE workers
    DROP COLUMN IF EXISTS local_profile;

ALTER TABLE agent_profiles
    DROP CONSTRAINT IF EXISTS agent_profiles_os_user_needs_unsandboxed_enforcement;

ALTER TABLE agent_profiles
    DROP CONSTRAINT agent_profiles_permission_mode_check;

ALTER TABLE agent_profiles
    ADD CONSTRAINT agent_profiles_permission_mode_check
    CHECK (permission_mode IN ('ask', 'preapproved_within_sandbox', 'deny', 'autonomous_within_sandbox'));
