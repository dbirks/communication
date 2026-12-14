-- 00046 — ADR-0096 § 2.4 (L2-B2 review, finding 11): the index the turn-claim
-- and attempt-claim guards actually probe.
--
-- Why a new file instead of a line in 00044: 00044 is committed AND deployed, so
-- editing it would change what a live database believes it already applied — the
-- rule ADR-0013 states and this repository keeps (a migration that ran is
-- history, not a draft). The guard is new in the same release, so the index
-- arrives one file later and the deployed schema ends where the contract wants
-- it.
--
-- What is indexed and why that shape:
--
--   * Both guards ask the same question — "does THIS organization own any
--     `os_user` profile?" — and both ask it once per candidate row: the chat
--     claim (internal/store/postgres/turns.go's `trnClaimSQL`) reads the turn's
--     own profile row and the claiming worker's `local_profile`, and the pipeline
--     claim (attempts.go's `runClaimPredicate`) probes `agent_profiles` by
--     `organization_id` with `permission_mode = 'os_user'` before it even reads
--     the pinned plan snapshot. `agent_profiles_organization_id_idx` (00003) answers
--     the first half of that probe and then filters; on the team deployment the
--     filter always finds nothing, which is why nobody noticed.
--   * PARTIAL, not a (organization_id, permission_mode) pair. A team deployment
--     has ZERO `os_user` rows — guard 1 (agent_profiles_write.go) cannot record
--     one and migration 00044's CHECK refuses the pair that would — so a full
--     index would be an empty index maintained by every profile write for a query
--     that only the local profile ever issues. A partial index costs nothing on
--     the deployment where the mode does not exist and gives the deployment where
--     it does a one-row probe.
--   * The key is `organization_id` because the predicate is always the
--     organization's own (`ap.organization_id = r.organization_id` / the caller's
--     org in the profile read); `permission_mode` is the partial arm, not a key,
--     exactly as 00038's live-token index and 00045's live-scope index put the
--     discriminator in WHERE and keep the join column as the key.
--
-- Forward-only per ADR-0013: an index is an access path, so no existing row
-- changes meaning and no data moves. The Down section exists for test resets
-- only (and is a real reversal — the guards keep working without the index, they
-- just probe the org index and filter again, which is the state 00044 left).

-- +goose Up
CREATE INDEX agent_profiles_org_os_user_idx ON agent_profiles (organization_id)
    WHERE permission_mode = 'os_user';

-- +goose Down
-- Test-reset only; production is forward-only (ADR-0013). Dropping the access
-- path leaves the guards exactly as honest as they were before this file: the
-- os_user arm is a claim predicate, not an index.
DROP INDEX IF EXISTS agent_profiles_org_os_user_idx;
