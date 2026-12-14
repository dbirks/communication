# ADR-0096 — Local profile: `communication local [folder ...]`

- **Date:** 2026-12-13
- **Status:** Accepted (owner goal "try Communication locally", 2026-12-13; decisions L-D1…L-D4 of
  [`docs/goals/local-first-and-visuals.md`](../goals/local-first-and-visuals.md))
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0013 (PostgreSQL 18, pgx, goose — unchanged, this profile uses the same store),
  ADR-0012/0083 (OIDC identity — unchanged outside this profile), ADR-0014 (HTTP + CSRF conventions),
  ADR-0016 (turn leases), ADR-0019 + ADR-0009 (nono `required` is verify-then-run), ADR-0069
  (`autonomous_within_sandbox` needs `required`), ADR-0082 (`single`/`split` run modes), ADR-0091
  (a chat gets its own clone — this ADR is a **local-only exception** to it), ADR-0094 (a fixed loopback
  port range **inside chat pods** — unrelated to the local bind, and not relaxed here),
  `communication-spec/02-system-architecture.md`, `communication-spec/05-workspaces-security-secrets.md`.
  Local-auth design: `~/.cache/pi-orch/communication/research/r-l1-auth.md` § 2–4 (read 2026-12-13).

## Context

Today, running Communication means installing and administering its dependencies. `communication serve`
and `communication worker` both require `COMMUNICATION_DATABASE_URL`
(`cmd/communication/dev.go:16-36` says so in its own usage text); deployment is repo-root compose
(`compose.yml`, `compose.single.yml`, `e2e/compose.e2e.yml`) plus the Helm chart in
`deploy/helm/communication` — `api/` holds contract assets, the API image and the dev IdP config and
`worker/` holds the worker image, nix root and sandbox policy, and `api/README.md:12` still marks its
compose fragment *(not here yet)*; identity comes from OIDC (`internal/api/auth/providers.go`, ADR-0083);
an agent turn is launched under the **nono** sandbox in an enforcement mode whose values are `required`,
`permissive-dev` and `disabled` (`internal/domain/sandbox.go:19-27`). The result is that the only way to
see the product is to build a small platform first.

The owner wants the opposite entry point: **`communication local [folder ...]`** — one command from one
binary, no Docker, no Postgres to install or administer, no sandbox required, no account. It finds the
coding-agent CLIs already installed, points the UI at the folders you named, and lets you chat with an
agent in them. This is how people are expected to first meet the product.

What is *not* changing: the team deployment (`serve`, `worker`, compose, Helm, nono, OIDC) stays the full
product and must keep working unchanged. This ADR adds a deployment profile, not a second product: the
same HTTP API, the same store interface, the same ACP adapters, the same migrations.

Two constraints from the code shape the decision:

- **The store cannot be swapped cheaply.** `internal/store/postgres` holds 475 exported methods on 74
  types across 65 non-test files, 42 migrations / 4,189 SQL lines / 64 tables, and a regex sweep finds
  Postgres-only constructs 2,201 times in 60 of those 65 files (`FOR UPDATE … SKIP LOCKED`, advisory
  locks, `pg_notify`, `xid8` gap-safety, native `uuidv7()`). The single connection seam is
  `postgres.Open(ctx, databaseURL)` (`internal/store/postgres/db.go:48`). Research
  `~/.cache/pi-orch/communication/research/r-store-local.md` § 1–2, measured 2026-12-13.
- **A local pi turn is impossible today.** Pi's launcher declares `AskModeID: ""` — no observed prompting
  mode (`internal/agent/acp/launchers.go:150-165`) — and `autonomous_within_sandbox` is refused below
  enforcement `required` (ADR-0069; `internal/worker/turnloop.go:1106-1116`,
  `internal/api/agent_profiles.go:100-104`). So an unsandboxed local run of the launcher the owner actually
  uses has no honest permission mode in the current vocabulary.

## Options considered

| Option | Advantages | Disadvantages | Evidence |
|---|---|---|---|
| A. SQLite (`modernc.org/sqlite`) as the local store | +4.9 MB binary, no download, no subprocess, one file to back up, offline | A permanent second source of truth: every migration written twice, 475 store methods re-authored in a second dialect, server-side trigger/CHECK invariants move into application code, ADR-0013/0014/0016 properties re-proven. Measured: `FOR UPDATE SKIP LOCKED`, `DISTINCT ON`, `LATERAL`, `ILIKE` and data-modifying CTEs all fail to parse on 3.54.1; no `uuid7()`; 18.4 s vs 106 ms for 1,000 inserts depending on `synchronous` — a local SQLite must run weaker durability than production | r-store-local § 3, measured 2026-12-13 |
| B. Embedded PostgreSQL 18 via `github.com/fergusstrange/embedded-postgres/v2` (MIT), started by the binary | Zero SQL changes: the untouched binary reaches `schema version 42` and `{"status":"ready"}` against it; SKIP LOCKED, LISTEN/NOTIFY, advisory locks and the gap-safety clause work because it *is* real Postgres; one recovery and upgrade story; local→team promotion is `pg_dump` | New dependency; first run downloads the PG bundle (needs network); a managed subprocess we own (orphans, port choice, crash recovery); ~124 MB unpacked cache, ~30 MB idle postmaster RSS — "no Postgres to administer", not "tiny" | r-store-local § 4, measured on Arch x86_64 2026-12-13 |
| C. pgmem / PGlite (Postgres in-process, WASM) | In-process, no subprocess, fast to first query | pgmem's VFS is in-memory — "Nothing is written to the host disk" — so no durable state; PGlite is single-user with one connection per instance and multi-process data-dir locking still an open PR. Neither is a product store | https://shibukawa.github.io/pgmem/architecture/ and https://github.com/electric-sql/pglite/pull/892, read 2026-12-13 |
| D. Ask people to run Postgres/Docker for the trial | Nothing to build | Fails the product requirement: the trial must be one command with nothing to install | owner goal, 2026-12-13 |

## Decision

**Option B**, as a new mode `communication local`, with the four decisions L-D1…L-D4 from the goal document.
`serve`, `worker`, compose, Helm, nono and OIDC are untouched.

### 1. L-D1 — Embedded PostgreSQL 18, managed by the binary

1. New dependency **`github.com/fergusstrange/embedded-postgres/v2` v2.0.1** (MIT, Go ≥1.26, no
   third-party Go dependencies). Flagged per `AGENTS.md`. Bundled server binaries come from
   `theseus-rs/postgresql-binaries` under the PostgreSQL License with checksums pinned in a reviewed
   manifest; default server version 18.6.1 (see
   https://github.com/fergusstrange/embedded-postgres, read 2026-12-13). **18.6.1 specifically**: 18.6.0
   needs the host's `libxml2.so.2` and was observed refusing to start on a machine with libxml2 2.15,
   while 18.6.1 ships its own (r-store-local § 4, measured 2026-12-13).
2. The server is started by the `communication` binary on a **loopback-only** address with an OS-assigned
   port, and stopped on exit. It is a child process of the mode that started it: the lifecycle context
   that shuts down serve and worker also stops PostgreSQL, and Ctrl-C must leave no child behind.
3. Data lives in the platform's user-state directory — `$XDG_DATA_HOME/communication` on Linux (default
   `~/.local/share/communication`) and `~/Library/Application Support/Communication` on macOS; the resolved
   root **is** the data dir, there is no `local` subdirectory (`internal/local/datadir.go:34-51`) — with
   `--data-dir` as the override. The mode refuses `--data-dir /`, `--data-dir $HOME`, and any non-empty
   directory that does not carry its own marker file; adopting a foreign non-empty folder takes `--force`.
   `Storage{CacheDir, WorkDir, DataDir}` map onto that layout; the data dir is persistent and is never
   auto-removed.
4. A generated role and password are written **inside the data dir with mode 0600**, and the derived
   connection URL is handed to the existing `postgres.Open` seam. Credentials never appear in argv, in the
   environment of any child, or in logs.
5. **Migrations run before readiness**: goose (embedded, forward-only, ADR-0013) is brought up to the
   binary's expected schema version, and the local mode's readiness probe reports the same
   `schema_version`/`expected_schema_version` pair `serve` does.
6. A **single-instance lock file** in the data dir makes a second `communication local` refuse to start
   against the same data dir. There is **no orphan sweep**: recovery of a cluster left behind by a killed
   predecessor is two observed behaviours, not a routine. `internal/local/pg` removes a `postmaster.pid`
   that no live postmaster serving this data dir owns (a live one is a conflict, refused), and the embedded
   library runs the server under a supervisor that takes the postmaster down when its owner dies — a
   `kill -9` of `communication local` was observed to leave no postmaster holding the cluster. What that
   test did leave behind, and nothing here cleans up, is the 0600 `pgpass` file under `pg/run/`: an
   instance file inside a 0700 directory the user owns.
7. Measured on the research host (Arch x86_64, shared disk, indicative): cold first start including
   download, unpack and `initdb` **15.2 s**; warm restart **0.21 s**; unpacked server cache **~124 MB**
   (bin 18 MB + lib 85 MB) plus supervisor 7.6 MB; cluster 39 MB after `initdb`, 47 MB after migrations;
   **idle postmaster RSS ~30 MB** (idle, at rest, is the only memory figure this ADR quotes). r-store-local § 4, 2026-12-13.
8. **The first run needs network** to download the PostgreSQL bundle for the platform unless the release
   asset ships it or a local bundle is pointed at — `--pg-bundle` is **planned flag naming only** here (the
   goal document names just `--data-dir`/`--port`/`--no-open`; the code seam is the cache directory,
   `internal/local/pg/pg.go:73-77`, plus the library's `LocalProvider`). That is a hard failure mode
   (an offline `npx`-style install cannot bootstrap), stated plainly here rather than papered over; a
   mirror/asset story is later work.
9. In-process composition reuses the `communication dev` pattern (`cmd/communication/dev.go`: one API
   replica plus one worker sharing a signal context and serialized log writers) with the database URL
   derived in 4 instead of read from the environment, plus the local auth and folder binding in § 3–4.
   `--port` chooses the UI/API port, `--no-open` suppresses the browser launch.
10. Reusing that composition must not inherit the two blockers r-store-local § 4 measured (`communication
    dev` failed on configuration, not storage): the default workspace root
    `/var/lib/communication/workspaces` (`cmd/communication/worker.go:205`) with the policy dir derived from
    its parent (`cmd/communication/worker.go:380-382`), and probe **C-TMP1** refusing workspace roots under
    the temp tree (`cmd/communication/worker.go:226`) — which is where a disposable trial folder usually
    is. `local` therefore points the **workspace, sandbox-policy and log directories at subdirectories of
    the data dir** (`Layout.Workspaces`, `Layout.Logs`) and permits in-place folders **anywhere**, including
    under `/tmp`: C-TMP1 exists to keep a sandbox grant from reaching the temp tree, and an unsandboxed
    local in-place folder needs no such grant (§ 2, § 3).
11. `communication local` **refuses to run as root** ("communication local must not run as root") rather
    than dropping privileges with the library's `RunAs`: the embedded-PG docs assume root callers do exactly
    that (r-store-local § 4, read 2026-12-13), and a root-run local agent would have every user's files with
    no boundary at all. CI and containers run it as a non-root user.
### 2. L-D2 — Local execution policy: "runs as your OS user"

1. A new execution policy value, local-only, whose UI label is **"Runs as your OS user"**, shown where the
   folder is chosen and again on the chat itself. It states the truth: the agent process runs as the same
   OS user as Communication, with that user's filesystem reach.
2. **Explicit per-folder opt-in.** A folder cannot be chatted in until its policy is chosen at the moment
   it is added; the choice is recorded with the folder.
3. nono is used **when present and verified**, and never required locally. Where a verified sandbox exists,
   the turn runs in it and the real enforcement is recorded and shown (the existing `sandbox.verified`
   discipline and ADR-0009's verify-then-run rule apply: no claim without a probe).
4. The policy is **rejected by everything that is not this profile**: the team server's API refuses it,
   team profile writes refuse it, shared workers never claim a turn carrying it, and workflow import
   refuses a definition that names it. In the team profile the vocabulary stays exactly as ADR-0069 and
   ADR-0019 define it.
5. The existing `sandbox_enforcement` mode is **never relabelled**. `required`, `permissive-dev` and
   `disabled` keep their names and their fail-closed meanings (`internal/domain/sandbox.go:19-27`,
   `internal/sandbox/doc.go`); this policy is a distinct value, so no unsandboxed run can ever read as a
   sandboxed one.

### 3. L-D3 — Folders are bound in place

1. A local folder is a directory that already exists on the user's machine — a git working copy **or a
   plain folder with no VCS at all** — bound in place as the conversation's workspace. This is a
   **local-only exception to ADR-0091** ("a chat gets its own git clone"): no clone, no mirror, no linked
   worktree, no parked run ref. Team deployment keeps clones unchanged.
2. Rationale: the point of the local profile is "jump into your repos", including folders that are not
   repositories. Cloning a user's checkout elsewhere to protect it would also lose their uncommitted work,
   which is exactly what a trial session is about.
3. The product **never** runs `commit`, `push`, `stash`, `reset` or `clean` against a bound folder, and no
   route or worker path may add such a command later. Reading state is fine and required: at the start of
   every turn the worker records the folder's git `HEAD` (or "not a repository") and its dirty file list,
   so the transcript shows where the agent started.
4. Plain (non-git) folders get no checkpoint or rollback; the UI says so at the point of binding.

### 4. L-D4 — Local auth without an account

1. On start, `communication local` mints a **one-use launch secret**, opens the browser at
   `http://127.0.0.1:<port>/auth/local?secret=…`, and that request exchanges the secret for an **HttpOnly
   session cookie** (the same cookie the OIDC callback mints today). The secret is dead after one exchange,
   is never accepted again, and **expires 10 minutes after mint** whether or not it was used, so a link left
   in a terminal does not wait forever for whoever finds it.
2. `GET /auth/local` is the **only session mint** in this profile. The OIDC routes are **not mounted** in
   `local`: neither `GET /auth/login` nor `GET /auth/callback[/{provider}]` is registered
   (`internal/api/auth/service.go:230-241` registers them today; `internal/api/auth/auth_test.go:885-915`
   shows `GET /auth/login` answering 302 to the IdP), and `/auth/providers` answers `[]`. Without that
   removal, a stray `COMMUNICATION_OIDC_ISSUER`/`COMMUNICATION_OIDC_CLIENT_ID` in the environment would open
   a second sign-in door that this ADR has not accounted for — the lab signs in through exactly such an
   any-subject mock IdP today (`compose.yml:11,61-66`, `api/oidc-dev.json`). OIDC itself,
   `COMMUNICATION_OIDC_PROVIDERS_FILE`, the `generic`/`tsidp`/`entra` adapters and every ADR-0012/0083 default
   stay **unchanged** for `serve`/`worker`; the local path is additive and reachable only from `local`.
3. Local mode is **a Go value, never an environment value**: `auth.Config` gains a `Local *LocalConfig` field
   that `ConfigFromEnv` never parses, so no stray env var can turn a team `serve` into a launch-secret server.
   The seam that does carry one is refused rather than trusted: `runServe` passes no `Auth` at all, and
   `serveOverrides.authConfig` refuses a `Local` config that did not come with the loopback port it is served
   on (`serveOverrides.LoopbackPort > 0`, the same value that arms the Host guard of § 4.5), so `serve` exits
   2 before it listens on anything but `communication local` (r-l1-auth § 2).
4. Local sessions last **30 days** (team mode's 12 h `DefaultSessionTTL` is unchanged), so the ordinary flow
   never re-authenticates. When a fresh link is needed anyway — expired session, `--no-open`, another browser
   — a second `communication local` run does **not** start a second server: it asks the running instance over
   `POST /auth/local/mint`, authorized by a bearer token read from a **0600 file under the data dir's
   `secrets/` directory**, and prints the new one-use URL. Re-minting is therefore available only to a user
   who can read the data dir — the same person who owns the files.
5. The HTTP listener binds **127.0.0.1 only** (never a wildcard, never a routable interface) on the chosen
   port, and a **loopback Host guard** in the API middleware chain answers **421 Misdirected Request** to any
   request whose `Host` is not `127.0.0.1`/`localhost`/`[::1]` **on the bound port**, or whose `RemoteAddr`
   is not loopback. Placing it in the chain (not only in the exchange handler) is what covers the SPA shell,
   `/api/v1/system/health` and every authed route for the whole life of the session: DNS rebinding from
   another machine on the LAN is refused, not merely discouraged. `COMMUNICATION_LISTEN_ADDR` is not read.
6. Writes keep the existing `X-CSRF-Token` echo and `Origin` check unchanged (ADR-0014 /
   `internal/api/principal.go:26-28`, `internal/api/middleware.go:406-438`) against the loopback public origin.
7. Exactly **one stable local principal** exists (a fixed subject id persisted in the data dir, identity
   keyed on a synthetic `local://communication` issuer so `UpsertOIDCUser` and the audit trail keep working),
   and it owns the one **local project** the mode creates. Membership, orgs and roles keep their meaning in
   the data model; locally there is simply one of each and no UI to change it. Its **organization-admin
   grant comes from the seed**, not from configuration: `runLocal` creates the principal through
   `UpsertOIDCUser(..., makeAdmin = true)` before the listener serves, and deliberately *unsets*
   `COMMUNICATION_BOOTSTRAP_ADMIN_SUBJECTS` rather than setting it to the `default:local` that
   `r-l1-compose` § 1's right column names — a bootstrap entry is qualified to the `default` OIDC provider,
   which § 4.2 does not mount here, so it could only be a dead entry or a grant inherited from someone
   else's shell. Observed through `GET /api/v1/me` reporting `is_org_admin` for the local session.
8. **Artifact/HTML previews are disabled locally at first** — the preview origin is a second privileged
   surface (ADR-0020) and a single-user local install has no reason to open it. `runLocal` neutralizes
   `COMMUNICATION_PREVIEW_BASE_URL` instead of inheriting it (r-l1-auth R7).

## Consequences

Positive:
- One command, one binary, nothing to install: the trial is the same product on the same store, so nothing
  about the demo is fake and local→team promotion is `pg_dump` + a real deployment.
- No second SQL dialect, no double-authored migrations, no drift: ADR-0013/0014/0016 hold verbatim.
- Users work in the checkouts (and plain folders) they already have.
- The honest label "Runs as your OS user" replaces a sandbox claim we could not make locally; pi becomes
  usable, which it is not today (§ Context).

Negative / accepted:
- A new MIT dependency whose docs target test lifetimes, not laptop longevity; we inherit an orphan
  PostgreSQL process problem, crash recovery after `kill -9`, and per-platform glibc/musl requirements
  (GNU bundles need glibc ≥ 2.36).
- Disk and memory: ~124 MB server cache plus a growing data dir, ~30 MB **idle** RSS for the postmaster. The
  honest promise is "no Postgres to administer", not "small".
- First run needs network for the PostgreSQL bundle (§ 1.8).
- Root is refused (§ 1.11) and `communication dev`'s storage defaults are overridden (§ 1.10), so `local` is
  a distinct composition, not an alias for `dev`.
- A 30-day local session outlives team mode's 12 h. Accepted: the mint needs the 10-minute one-use secret or
  read access to the data dir's secrets, and the server only answers on loopback.
- A PostgreSQL major upgrade needs `pg_upgrade`/dump-restore, not a goose migration.
- Local execution is not a security boundary: a malicious instruction in a bound folder has the user's own
  privileges. The opt-in and the label are the mitigation; the user's OS account is the boundary.
- In-place binding means an agent's edits are the user's working copy. `git diff` is the undo for git
  folders; plain folders have none.
- Windows is out of scope and unproven (today's `.goreleaser.yaml` is CGO_ENABLED=0, linux-only); macOS is
  unproven here too and must at least compile (darwin/arm64).

## Security/privacy

- **Trust boundary:** the local profile has exactly one tenant — the user running it — so the threat model
  collapses from "other tenants" to "this machine's other processes and whatever the user's browser is
  pointed at". The loopback bind, the 421 Host guard, the Origin/CSRF checks and the one-use secret are what
  keep a neighbouring process or a rebinding attack from driving a privileged API; mounting no OIDC routes and
  never reading `Local` from the environment keep a stray env var from opening a second sign-in door.
- **Secrets:** generated database role/password in the data dir at 0600, never argv, never logs, never the
  environment of the agent process. The launch secret is single-use, lives 10 minutes and is not reusable
  after the cookie exists; the `/auth/local/mint` bearer token is a 0600 file in the data dir's `secrets/`.
  The session cookie is HttpOnly; the CSRF token is never journalled (unchanged from ADR-0014), and `secret`
  is added to the log-redaction list (`internal/api/auth/service.go:943`).
- **Fail closed:** a stale data dir from a foreign PostgreSQL major is refused (the library rejects it);
  a lock held by a live instance is refused; a second launch secret exchange is refused; an expired secret
  is refused; a non-loopback `Host` is answered 421; an unexpected `Origin` on a write is refused; `/`,
  `$HOME` and a foreign non-empty data dir are refused without `--force`; a root invocation is refused; the
  local policy value is refused by the team server rather than degraded.
- **Residual, accepted:** the local agent runs as the OS user, so anything that user can read is readable
  by the agent (dotfiles, `~/.ssh`, other checkouts). Project-scoped secret materialization remains the
  only secrets path; locally there are no project secrets to materialize unless the user adds them.
- **Not a weakening:** the same binary with `sandbox_enforcement: required` still fails closed. Nothing in
  this profile relaxes ADR-0009, ADR-0019, ADR-0035 or ADR-0069 for anyone who is not in `local`. ADR-0094 is
  not touched in either direction: it grants a fixed loopback port range **inside chat pods**, which has
  nothing to do with the loopback bind of a local install.

## Verification

Per the goal document, "Done when" item 1 — on Linux, with a **fresh HOME** and **no Postgres, Docker or
nono installed**, from a **release-built** binary:

<!-- Verification items 1–5 observed on Linux (Arch x86_64, go1.27.5), 2026-12-14, from a
     `go build ./cmd/communication` binary under a fresh HOME with pi-acp@0.0.34 installed into a
     scratch npm prefix (a host tool, not a repo dependency) and the user's existing `pi` 1.7.0 on
     PATH. Literal evidence lines below; screenshots, the terminal transcript and the before/after
     `cat notes.md` are under ~/.cache/pi-orch/communication/evidence/local-first/. The suite that
     re-encodes 1–4 is `e2e/tests/local-profile.spec.ts` behind
     `e2e/playwright.local.config.ts` (CI never collects it: `e2e/playwright.config.ts` carries
     `testIgnore: /local-profile\.spec\.ts/`), gated on COMMUNICATION_E2E_LOCAL=1; observed run:
     "4 passed (1.2m)". Two product facts learned by running it, recorded in
     docs/compatibility/LOCAL-PROFILE.md. -->

1. [x] `communication local <dir1> <dir2>` starts, opens the paired browser UI on loopback, and lists
   discovered agents with truthful states.

   ```
   Folder ready: dir1 (/tmp/claude-1000/s/219060730565/scratchpad/b5-run/dir1)
   Folder ready: dir2 (/tmp/claude-1000/s/219060730565/scratchpad/b5-run/dir2)
   Communication is running at http://127.0.0.1:45231
   Sign in: http://127.0.0.1:45231/auth/local?secret=<redacted, one-use>
   Data: /home/david/.cache/pi-orch/communication/scratch/b5-data
   ```

   Home's "Agents on this computer" card versus `communication doctor --agents --json` under the same
   fresh HOME: claude `not_installed` / codex `found` (0.172.0, "Installed, adapter missing") / pi
   `acp_ok` (`pi-acp 0.0.34`, "Installed, sign-in unknown") — every row agrees. Repositories lists both
   folders bound in place with `execution_policy: os_user` (screenshots 03–05, 08–10).

2. [x] A Pi chat in `<dir1>`, marked "Runs as your OS user", completes a real turn that edits a file in place.

   Run against `<dir2>` (a plain folder with `notes.md`), the folder the ADR item means by "an in-place
   folder"; the chat was created through the API with the browser's session, on the profile
   `POST /api/v1/agent-profiles {"name":"Runs as your OS user","launcher_id":"pi"}` →
   `201 {permission_mode: "os_user"}` (the local deployment resolves the pair; pi never asks).

   ```
   --- notes.md BEFORE ---            --- notes.md AFTER (turn 1) ---
   # Notes                            # Notes
   this is dir2 notes                 this is dir2 notes
                                      edited by pi
   ```

   Transcript (SSE replay, `GET /api/v1/conversations/{id}/events`):

   ```
   event: conversation.notice  {"kind":"execution_policy","text":"Runs as your OS user — no sandbox. Edits go straight into /tmp/…/b5-run/dir2."}
   event: conversation.notice  {"kind":"workspace","text":"local folder /tmp/…/b5-run/dir2: not a git repository, so nothing here is tracked: no checkpoint, no rollback"}
   event: conversation.message.agent {"text":"Done — `edited by pi` has been appended to the end of notes.md."}
   event: conversation.turn.completed {"stop_reason":"end_turn","worker_id":"01a27588-88ad-7caf-9972-434604f3dded"}
   ```

   Follow-up turn in the same live chat: prompt "What is the last line of notes.md right now?" →
   agent answer `edited by pi`, `stop_reason: end_turn`.

3. [x] Restart keeps the conversation history (the data dir survived, migrations did not re-run from zero).

   ```
   READY after ~10s (warm)      # second start, same --data-dir, folders reused: still two "Folder ready" lines
   {"msg":"schema current","schema_version":47}   # warm: not re-initdb'd, not re-migrated from zero
   conversations after restart: 3
    - 01a2758f-d121-70f0-af9d-021b40beb7bc | Edit notes.md | status idle
   turn.completed count after restart: 2      # both turns replayed from the durable log
   os_user notice count: 2
   ```

4. [x] Ctrl-C leaves **no child process and no PostgreSQL process behind** (checked by pid scan after exit).

   Children of the run before `kill -INT`: `1630325 …/communication/pg/v2.0.1-embedded-postgres_linux_amd64
   __supervise`, `1633750 node …/pi-acp` (plus its `postgres -D …/b5-data/pg/data -p 37113` grandchild).

   ```
   PROCESS GONE                    # exit within 4s of SIGINT
   pgrep -f "b5-data/pg|b5-home/.cache/communication/pg" → NONE — no embedded PostgreSQL left
   pgrep -f "b5-tools/node_modules/.bin/pi-acp"           → NONE — no pi-acp left
   pgrep -f "pi --mode rpc"                               → NONE — no pi rpc child
   1630325 gone
   1633750 gone
   {"msg":"worker offline","worker":"local"}
   ```

   One WARN in the same shutdown is not an orphan but is recorded honestly: the in-place turn's scratch
   tree removal raced a `node-compile-cache` directory (`unlinkat …/work/scratch/tmp/node-compile-cache/
   v26.13.1-x64-…: directory not empty`). No process survives; the tree can survive one Ctrl-C.

5. [x] `darwin/arm64` builds.

   ```
   $ GOOS=darwin GOARCH=arm64 go build ./cmd/communication
   $ file communication
   communication: Mach-O 64-bit arm64 executable, flags:<|DYLDLINK|PIE>
   ```

Additional rows that must be observed, not assumed, before this ADR can be called implemented:

> Cold/warm timings, the observed `os_user` enforcement rows and the pi launcher row are in
> `docs/compatibility/LOCAL-PROFILE.md` (measured on Arch x86_64, 2026-12-14: cold 28 s including
> the bundle download and `initdb`, warm 1–10 s, SIGINT gone in under 4 s with no postmaster or
> adapter surviving; `schema_version 47`, not the 42 this section names).

- Cold start on a fresh HOME (download + initdb) and warm restart timings recorded in
  `docs/compatibility/` with the machine and date; no PASS prefilled.
- Negative: second concurrent `communication local` against the same data dir is refused (it mints a fresh
  link through `POST /auth/local/mint` instead of starting a server); a foreign-major data dir is refused;
  a write with a wrong `Origin` is refused; the launch secret is refused on second use and after 10 minutes;
  a non-loopback bind is not offered.
- Negative (auth surface): with `COMMUNICATION_OIDC_ISSUER` and `COMMUNICATION_OIDC_CLIENT_ID` **set in the
  environment**, `local` still answers 404/405 for `GET /auth/login` and `GET /auth/callback`, `[]` for
  `/auth/providers`, and `GET /auth/local?secret=…` remains the only mint (§ 4.2). `local` mode cannot be
  reached from the environment: `ConfigFromEnv()` on a pristine env has `Local == nil`, and `runServeWith`
  given a `Local` config with no `LoopbackPort` exits 2 (§ 4.3).
- Negative (Host/DNS rebinding): `Host: evil.example`, `Host: 127.0.0.1.<nip.io style name>`,
  `Host: localhost:<wrong port>` and a non-loopback `RemoteAddr` each answer 421, on the SPA shell and on
  `/api/v1/*` alike, with `X-Forwarded-Host` ignored (§ 4.5).
- Negative (operator hygiene): `communication local` as **root** exits with "communication local must not run
  as root"; `--data-dir /`, `--data-dir $HOME` and a non-empty directory with no marker file are refused, and
  adoption without `--force` changes nothing on disk (§ 1.3, § 1.11).
- Workspace placement: `local` runs a real turn in an in-place folder under the system temp tree, and the
  workspace/policy/log directories resolve under the data dir rather than `/var/lib/communication`
  (§ 1.10 — the configuration that broke `communication dev` in r-store-local § 4).
- Negative: the local execution policy is refused by the team server's profile write, by a shared worker
  claim, and by workflow import (a real request against a real `serve`, not a unit stub).
- Integration (Postgres): the embedded instance reaches `schema version 42` and
  `{"status":"ready","schema_version":42,"expected_schema_version":42}` from the unmodified store code.
- Where a local turn is unsandboxed, the transcript and UI show the enforcement as it really was
  (`docs/compatibility/SANDBOX.md` gets an observed row or none at all).

## Migration/rollback

- Upgrade: normal binary upgrade; goose brings the local data dir forward. A PostgreSQL major bump requires
  a `pg_upgrade`/dump-restore step in the migration path and will need its own ADR line.
- Rollback of the feature: delete the `local` subcommand; the data dir is self-contained, so removing it
  removes all local state. No team-mode code path is altered, so there is nothing to migrate back.
- Replace the dependency: keep PostgreSQL, so an alternative embedding library is a swap inside one
  `local` package behind `postgres.Open`; the store, API and worker are unaffected either way. A future
  SQLite path stays a **separate, later ADR** (rejected now: § Options considered row A) and would still
  have to face the 2,201 Postgres-only sites.
- Out of scope, recorded so it is not mistaken for a decision: npm/uvx/brew packaging, Windows support,
  code signing/Gatekeeper, cross-installation workflow export, background crawling or periodic model jobs.
