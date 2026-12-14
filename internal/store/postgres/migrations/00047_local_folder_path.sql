-- 00047 — ADR-0096 § 3 (L-D3), L2-B4a: the constraint a bound folder needs and
-- 00044 could not give it.
--
-- 00044 recorded the folder on the entity ADR-0067 already binds conversations
-- to — `repositories` with kind='local_folder', `git_url` holding the path as
-- `file:///abs/path`, and the pair (local_vcs, execution_policy) the CHECK
-- enforces. What it left unenforced is the one rule the folder's own contract
-- states: a second add of the SAME real path in the same project is 409, and
-- `communication local` re-binding a folder on restart REUSES that row.
-- `repositories` had exactly one unique constraint, (project_id, name)
-- (00001:93), so nothing stopped two names over one path — and two rows for one
-- folder would mean two bindings, two chips on a chat, and two different answers
-- to "is this folder already bound?", which is the exact question the CLI's
-- idempotent restart asks.
--
-- Why an index here and not a line in 00044: 00044 is committed AND deployed,
-- and a migration that ran is history, not a draft (ADR-0013) — 00046 is the
-- precedent for arriving one file later with the reason written down.
--
-- What is indexed, and why that shape:
--
--   * The key is `git_url`, not a new column: 00044 states plainly that the path
--     lives there (`file:///abs/path`, an accepted form before this ADR), so the
--     folder's identity is already a column and a second one would be a second
--     source of truth for one path.
--   * `lower(...) COLLATE "C"`, so the dedup does not depend on the database's
--     default collation. A path's case is data on Linux and not on
--     macOS/Windows, and the profile this feature exists for runs all three.
--     Case-folding is the safe direction of the mistake: a 409 names the path,
--     and a maintainer can rename the row's display name — never the folder.
--   * PARTIAL on `kind = 'local_folder'`. A team deployment's git remotes may
--     legitimately repeat one URL under two names (`git_url` carries no
--     constraint today and existing rows rely on that), so a full index would
--     fail to build on real data and would silently widen this ADR into M1's
--     semantics. A git row is untouched by this file — and cannot collide with
--     it, because a partial index holds no git rows at all.
--   * `project_id` leads, because the rule is per project: two projects on one
--     machine may each bind the same folder, exactly as two projects may each
--     name the same git remote.
--
-- The guard below is what makes the file honest about the one case it cannot
-- shrug off: duplicate FOLDER rows over one path. They cannot arrive through any
-- writer in this repository (the route and the CLI bind are both new in L2-B4a,
-- and both go through the store's insert), so on every database this migration
-- meets in anger the loop finds nothing. But a lab that had been driven against
-- an earlier prototype build of the bind path could hold them, and there
-- `CREATE UNIQUE INDEX` would answer `could not create unique index
-- "repositories_local_folder_path_key"` — a migration that fails with a database
-- complaint rather than a sentence. So the loop names the project, the path and
-- the row count and refuses the upgrade, which is the difference between a
-- blocked upgrade and a mystery. Deleting one of the two rows is the fix, and
-- this file never deletes anything itself: a folder row carries a recorded policy
-- opt-in (L-D2 § 2), which is exactly why 00044's Down refuses to drop the
-- columns at all.
--
-- Forward-only per ADR-0013: no existing row changes meaning, and a database
-- whose folders are already distinct per path — every database this route has
-- ever written — gains an access path and nothing else.

-- +goose Up
-- The whole Up is bounded by a lock timeout, the guard scan and the index build
-- alike. Without one the ACCESS EXCLUSIVE lock `CREATE UNIQUE INDEX` takes (this
-- file cannot use CONCURRENTLY: the statement is inside the migration transaction)
-- queues behind whatever the shared deployment is doing to `repositories`, and the
-- migration — and therefore `communication local`'s boot, and the serve replica
-- behind it — waits indefinitely for a table someone else is holding. Five seconds
-- of patience is the same rule the APM advisory lock takes (internal/store/postgres
-- /apm_lock.go), and a timeout is an honest failure: goose reports it, the operator
-- retries when the table is free, and the database is left at 46 with nothing half-
-- built. SET LOCAL, so the setting leaves with this transaction rather than
-- becoming a session-wide surprise for the pool that shares the connection.
SET LOCAL lock_timeout = '5s';

-- +goose StatementBegin
DO $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT p.slug AS project_slug,
               lower(r.git_url) AS folded_url,
               count(*) AS rows_over_one_path,
               string_agg(r.id::text, ', ' ORDER BY r.id) AS row_ids
        FROM repositories r
        JOIN projects p ON p.id = r.project_id
        WHERE r.kind = 'local_folder'
        GROUP BY p.id, p.slug, lower(r.git_url)
        HAVING count(*) > 1
        LOOP
            -- The ids, not just the folded path: the operator's next statement is a
            -- DELETE, and `WHERE id = '<one of these>'` is what the sentence has to
            -- make possible. A message that names lower(git_url) tells them which
            -- path collides and leaves them to find the rows themselves (finding 5).
            RAISE EXCEPTION
                '00047 refuses the folder-path index: project % binds % in % folder rows (repository ids: %); delete the stale binding (it carries a recorded policy opt-in, so this migration never deletes one) and upgrade again',
                quote_literal(rec.project_slug), quote_literal(rec.folded_url), rec.rows_over_one_path, rec.row_ids;
        END LOOP;
END
$$;
-- +goose StatementEnd

CREATE UNIQUE INDEX repositories_local_folder_path_key
    ON repositories (project_id, lower(git_url) COLLATE "C")
    WHERE kind = 'local_folder';

-- +goose Down
-- Test-reset only, and a real reversal: dropping the constraint returns
-- `repositories` to 00044's state, where the folder pair CHECK stands and
-- one-path-per-project is enforced by the store's insert and the API's 409 alone.
-- A database that has since acquired duplicate folder rows cannot be reset with
-- this file either — DROP INDEX validates nothing, which is the same trap 00044's
-- Down names for its columns, and for the same reason it is the operator's action
-- to take explicitly, not this file's.
DROP INDEX IF EXISTS repositories_local_folder_path_key;
