# ADR-0095 — A project orchestrator: an ACP session that drives the project's other sessions

- **Date:** 2026-12-10 (implementation notes 2026-12-11)
- **Status:** Proposed (owner brief 2026-12-10; decisions D1–D4 on plan page `orchestrator.html` default to the
  recommended options below until the owner changes them). The build landed in commits `8802901`…`ab516f5`
  (2026-12-11); see "Implementation notes" below for what was actually built and what still lacks proof.
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0039 (permission verdicts, `decided_by_kind`), ADR-0035 (egress allowlist through nono's proxy),
  ADR-0067 (conversation repository), ADR-0069 (`autonomous_within_sandbox` for never-asks launchers), ADR-0082 and
  ADR-0092 (agent pods), spec 08 "optional future Communication MCP server/CLI … explicitly opted-in agent profiles".

## Context
The owner wants to dogfood Communication by talking to one coordinator per project. The coordinator is not a
coding agent. It sees the project's sessions and drives them: it lists and reads them, sends them text, starts new
sessions in a chosen repository with a chosen agent profile, and answers their questions. Answering must be
switchable per repository in project settings.

Constraints found in the code (2026-12-10):

- Every session operation already exists as a browser route (`internal/api/conversations.go:621-631`): list and
  create per project, get, post message (queued while a turn runs), cancel, decide permission.
- Those routes authenticate only a browser session (cookie + CSRF, `internal/api/principal.go:41`). No agent can
  call them today. Giving an agent a credential for them moves a trust boundary: agent output becomes able to
  act in the product.
- The coordinator must run over ACP with any profile; the owner's choice is pi on a local model. Claude Code and
  Codex advertise `mcpCapabilities.http` (docs/compatibility/ACP.md:36,57). Pi runs through `pi-acp` over
  `pi --mode rpc` and has no observed MCP path (ACP.md:84-90). Every launcher has a shell.
- Spec 08 keeps app tools out of ordinary coding sessions by default and names an opted-in MCP server/CLI as the
  extension point.

## Options considered
| Option | Advantages | Disadvantages | Evidence |
|---|---|---|---|
| A. Orchestrator = ACP conversation of kind `orchestrator`; session tools via a CLI for every launcher plus MCP where advertised; project-scoped token | Any profile works (pi via shell); strongest models usable; reuses pods, environments, transcripts | New agent-held credential; two delivery paths | ACP.md capability rows |
| B. Extend the built-in assistant with session tools | Already project-aware, has `chat.transcript`, `permission.allow` | Runs on the assistant endpoint, not an ACP agent the owner picks | internal/assistant/trust.go |
| C. MCP only | One delivery path | Excludes pi | ACP.md:84-90 |

## Decision
Option A.

1. **Orchestrator session.** A project may name one agent profile as its orchestrator
   (`projects.orchestrator_profile_id`, null = no orchestrator). The orchestrator is a conversation marked by a new
   `conversations.kind` column (`chat` default, `orchestrator`), with no repository, at most one open per project per owner. It runs like any chat (own pod,
   same sandbox and egress rules) plus the grants in 4.
2. **Session tool service.** One service in `serve` behind `/api/v1/orchestrator/…`, calling the same application
   services as the browser routes (no raw table access, same authorization):
   `sessions.list`, `sessions.read` (cursor), `sessions.send`, `sessions.start` (repository + agent profile +
   prompt), `sessions.wait` (turn end or pending prompt, bounded timeout), `sessions.prompts`, `sessions.answer`.
3. **Authority (D3 A).** The orchestrator acts with the authority of the person who owns the orchestrator
   conversation, narrowed to: its project, the session tool service, and no other route. It can never do what that
   person could not. Every mutation is recorded with actor kind `orchestrator`, the orchestrator conversation id
   and the person it acts for; permission rows gain `decided_by_kind = 'orchestrator'`.
4. **Credential.** At each orchestrator turn launch the worker receives a token minted by `serve`: random 256-bit,
   stored hashed, bound to (project, orchestrator conversation, owner), TTL ≤ the turn lease, revoked when the
   conversation closes or the owner loses project access. It reaches the pod as a file under the agent home
   (mode 0400), never as an environment variable, never journalled, never in a transcript. Only the
   `/api/v1/orchestrator/` routes accept it (`Authorization: Bearer`); browser routes reject it.
5. **Delivery (D1 A).** The worker image carries `communication sessions …` (a subcommand of the single binary)
   which reads the token file and the API URL. For launchers that advertise `mcpCapabilities.http`, `session/new`
   also carries an MCP server entry for the same service. The orchestrator pod's egress allowlist adds `serve`'s
   in-cluster address; nothing else changes.
6. **Answer levels (D2 A).** Each project repository has `orchestrator_answers ∈ {off, routine, all}`, default
   `off`. `sessions.answer` is refused unless the target session's repository allows it:
   - `routine`: only prompts classified as inside the session's sandbox (file edits, builds, tests, reads). Pushes,
     PR creation, secret access, and network beyond the allowlist are never routine. A prompt the classifier cannot
     place is not routine.
   - `all`: any prompt in that repository.
   - `off`: none; prompts stay with people.
   A refusal returns the level and the reason so the orchestrator can tell the owner.
7. **Scope (D4 A).** The orchestrator may read, message and (per 6) answer every session in its project that its
   owner may, including ones people started. It may not start or message an orchestrator conversation (no
   recursion), and sessions it starts never receive the session tools.

## Implementation notes (2026-12-11)

The decision above is unchanged, with these amendments and additions where what was built differs from the
plan. This section replaces anything it contradicts above.

1. **Token lifetime is the live session, not one turn (§ 4 amended).** An MCP server's `Authorization` header is
   fixed at `session/new`, so a per-turn token cannot survive the session. The worker therefore mints one token
   when the orchestrator's session starts (TTL 12h, `DefaultOrchestratorTokenTTL`), writes it to
   `$HOME/.communication/orchestrator-token` (directory 0700, file 0400) and revokes it when the session closes
   (idle reap, failed launch, drain). `migration 00039` does not touch tokens; `orchestrator_tokens.expires_at`
   bounds the live session, not a turn lease. The resolver also refuses tokens of archived conversations and of
   conversations that are no longer `kind = 'orchestrator'`.
2. **Workspace (§ 1 amended).** The orchestrator's sandbox gets read-only clones of the project's repositories:
   a workspace is what makes a sandbox, and reading the code it coordinates is useful. A project with no
   repositories cannot host an orchestrator yet (the worker refuses the turn without a sandboxed workspace) — a
   known limitation.
3. **Worker configuration (§ 5 elaborated).** `COMMUNICATION_ORCHESTRATOR_URL` names serve's address as agent
   sandboxes reach it; its bare host is added to the sandbox egress allowlist; the environment carries only the
   URL (the CLI and MCP default to the token file under HOME). `COMMUNICATION_ORCHESTRATOR_MCP=off` disables the
   MCP server for that worker. The worker refuses orchestrator turns it is not configured for.
4. **Routes (§ 2 elaborated).** Browser side: `POST /api/v1/projects/{projectId}/orchestrator` opens or creates
   the caller's orchestrator (200 existing, 201 created, 409 `orchestrator_off` without a profile); project
   `PATCH` sets `orchestrator_profile_id`; repository `PATCH` sets `orchestrator_answers`. Bearer side under
   `/api/v1/orchestrator/`: `project`, `sessions` list/start/get/transcript/messages/wait and
   `sessions/{id}/prompts/{requestId}` (answer), plus `POST /api/v1/orchestrator/mcp` — an MCP Streamable HTTP
   server in JSON-response mode (no SSE, no batches; GET answers 405) whose eight tools dispatch through the
   bearer routes themselves, so authorization is exactly the routes'.
5. **Attribution (§ 3 elaborated).** Turns the orchestrator sends carry `submitted_via = 'orchestrator'` with
   `submitted_by_conversation_id` (`migration 00039`, a CHECK in both directions that the two fields are set or unset
   together); `conversation.message.user` carries both fields only for such turns. Answered prompts carry
   `decided_by_kind = 'orchestrator'` with `decided_by_conversation_id` and the person in `decided_by`.
   Control is unchanged: the person must control the target chat.
6. **Busy sessions.** Sending to a session with an active turn is 409; the CLI and the MCP tell the agent to
   `wait` first.
7. **Mail and recursion.** Orchestrator turns never dispatch agent mail (`MailAllowed` is forced false for
   `kind = 'orchestrator'` at claim time, ADR-0072 unchanged). Orchestrator conversations are never valid targets
   of `send` or `answer`, and chats an orchestrator starts get no session tools.
8. **Claude Code prompting.** Claude Code's adapter asks permission for each MCP tool call
   (`mcp__communication__*`) unless the session pre-authorizes it. We do not pre-authorize in v1, so a Claude
   orchestrator's tool calls surface as permission prompts the owner answers in the orchestrator chat itself.
   Pi uses the CLI through its bash tool and has no prompting mode, so it never raises these.
9. **No project secrets.** An orchestrator's unit skips secret materialization (`UnitRequest.NoProjectSecrets`):
   it coordinates other chats and never needs the project's secrets, so it never holds them. Observed reason:
   the first production orchestrator turn failed materializing the project's `GH_TOKEN` binding.
10. **A turn loop of its own.** The worker's chat turn loop runs one turn at a time, and an orchestrator turn
    waits (`sessions wait`) on chat turns it started: on one loop the chat turn queues behind the orchestrator
    and the two deadlock (observed in production 2026-12-11). With `COMMUNICATION_ORCHESTRATOR_URL` set, the
    worker runs a second turn loop whose claims are limited to `kind = 'orchestrator'` conversations and the main
    loop claims only `kind = 'chat'`; the ADR-0016 claim statement gains that optional kind filter (empty = every
    kind) and is otherwise unchanged.
11. **Pi and MCP.** pi-acp 0.0.34–0.0.36 advertises `mcpCapabilities.http = false` and stores ACP `mcpServers`
   without wiring them to pi (its README says so), so a pi orchestrator gets only the CLI. pi itself loads MCP
   servers from `~/.pi/agent/mcp.json` (headers may read a file), which is a later option if the CLI proves
   insufficient. Source: research notes of 2026-12-11 against the npm tarballs.
12. **Fresh-review hardening (2026-12-11).** An independent review found `routine` did not fail closed; fixed:
    - `ClassifyPrompt` splits on a single `&` (a `\r` is refused since the twelfth review); refuses any `VAR=` assignment, any redirect other than
      `2>&1`/`>/dev/null`, `find` actions (`-exec`, `-delete`, `-fprint`…), substitution, and sensitive paths
      (agent config `.claude/` `.codex/` `.pi/`, `.git/`, dotfile credentials, `~`/`$HOME`, `/etc` …); the
      checks also run on the command with quotes and backslashes removed (`g''it push`). Heads that execute
      code named on the command line left the list (`go run`, `sed`, `pnpm exec`, `uv run`, `mise exec`).
    - A second adversarial pass moved from word blocklists to structure: no argument may name a path outside
      the working tree (absolute, `~`, or a `..` component; `/dev/null` excepted), no unquoted glob
      (`cat .*`), no `-exec`-style option (`go test -exec`, `-toolexec`), and per-tool option bans
      (`make -f/-C/--eval`, `rg --pre`, `git --output/--ext-diff/--no-index`, `pytest -p`, `sort -o`);
      `pnpm --dir <dir> …` is checked as `pnpm …` with `pnpm exec` limited to tsc/oxlint/oxfmt/vitest/eslint.
    - A second fresh review still found option values that run code (`npm test --node-options=…`, `cargo
      --config`, `make VAR=…`, `pytest -pX`), `$VAR` expansion and attached option paths (`cp -t..`). The
      classifier is now an allowlist of argument shapes (`cmdSpec`): each routine command lists the options it
      accepts (value-less or value-taking) and whether it takes operands; any other option, any `$`, any
      `make` variable, or any operand or option value outside the working tree is not routine.
    - Journalled text is masked for orchestrator tokens (`cot_` + 43 characters) whatever the unit's secrets,
      and the session's token is revoked on the error paths after minting (binding failure, lost race).
    - Audit: moving a project's orchestrator profile appends `project.orchestrator.changed` (previous and new
      profile id, actor), and moving a repository's answer level appends `repository.orchestrator_answers.changed`
      (repository id and name, previous and new level, actor), each in the write's transaction and only when the
      value changes — the same shape as ADR-0086's `project.default_agent.changed`.
    - Installing dependencies is never routine (`pnpm install`, `npm ci`, `go mod download`/`tidy`: they fetch
      new code and run its install scripts); cargo is routine only with `--offline` or `--frozen`; an empty,
      separator-only or `...`-truncated title is not routine. Residual, accepted: `go test` fetches modules a
      `go.mod` already names, through the sandbox's egress allowlist — the allowlist, not the classifier, bounds
      what the network can reach.
    - Third fresh review: the orchestrator may choose only `allow_once` or `reject_once` at every level — an
      "always" option persists a rule in the agent's own configuration (claude-agent-acp writes
      `.claude/settings.local.json`) and ends prompting for later commands. Only an orchestrator's creator may
      write to it (post, take control, answer, cancel): it acts with the creator's token, so anyone else
      driving it would act with the creator's authority. Agent instruction and hook files (`CLAUDE.md`,
      `AGENTS.md`, `.mcp.json`, `.husky/`, `.cargo/`, `.env*`, `.pgpass`) joined the sensitive paths, and a
      file prompt that names no file is not routine.
    - Fourth fresh review: a word made only of empty quotes (`''`) is refused — it is a real shell argument
      that vanishes when quotes are stripped, letting a value option swallow the next word unchecked; `.git*`,
      `.pnpmfile.cjs`, `lefthook*`, `.pre-commit-config*` and shell rc files joined the sensitive paths.
      Residual, accepted: a recursive read (`grep -r`) may print in-tree dotfile contents into the transcript;
      it reads only what the sandboxed workspace holds, and materialized secrets are redacted.
    - Fifth fresh review: any backslash and any unquoted `#` make an execute title not routine (`\'` made a
      glob look quoted; `#` hides the rest of the line). An execute prompt whose adapter title differs from the
      command in the tool call's `rawInput` is titled with that command (string, or the last element of a
      `sh -c` argv), so the classifier and a person judge what will run, not the adapter's description.
    - Sixth fresh review: quote-stripping and whitespace splitting did not reproduce bash's words (`'""'`
      vanished, NBSP split, `2>&1` removal joined neighbours). The classifier now lexes the line itself
      (`lexShell`): single and double quotes joined into words, only space and tab separating, the benign
      redirections as dropped tokens; it refuses other whitespace and control characters, unterminated quotes,
      words empty after unquoting, unquoted globs, braces, tilde expansion and `#`, any other redirection, and
      a trailing operator. A test compares its argv with real bash's. rawInput argv is taken as a command only
      for `bash`/`sh` at their system paths with `-c`/`-lc`; other argv is shell-quoted element by element.
    - Seventh fresh review: a value read from the next word never starts with `-` (make's `-j` takes its value
      only when one follows, so `make -j -E '…'` ran inline code); options whose tool treats the value as
      optional are attached-only (`make -j4`, `git log --pretty=…`); `git checkout -b`/`switch -c` take no
      start point; `CLAUDE.local.md`, `AGENTS.override.md` and `.agents/` are sensitive.
    - Eighth fresh review: unquoted `(` and `)` are refused (`cat () (pnpm install); cat x` defined and ran
      a function); a file prompt's ACP `locations` are named in its title (codex-acp titles every edit "Edit
      files"), and a read/edit/move prompt must name a path-like word; vitest operands must be file filters or
      `run` (not `init`); `--` ends options for commands that take operands.
    - Ninth fresh review: an execute prompt whose `rawInput.cwd` is not the session's working directory is
      titled `cd <cwd> && <command>` (codex-acp lets the model choose the cwd; `cd` is never routine), and a
      request that also asks for network access or additional permissions (`rawInput.url`,
      `additionalPermissions`) keeps the adapter's title with that request named. Note: codex-acp 2.6.0 strips
      any `…/bash|sh|zsh -lc` prefix itself, so `trustedShells` applies only to adapters that send argv
      (corrected in the twentieth round: the stripped string is not what runs, see below).
    - Tenth fresh review: `--` is accepted only by commands that read every later word as a path (git
      diff/log/show/add/restore, grep, rg, cat, ls, wc, cp, mv), and those words still pass every operand rule
      (`find -- . -exec`, `make -- GO=…` had skipped them); permission-prompt titles are masked for secrets and
      `cot_` tokens before they are stored; moving the orchestrator to another profile revokes its tokens like
      turning it off; a long `wait` re-checks its token on every poll.
    - Eleventh fresh review: `pnpm --dir`/`-C` followed by an option is refused (pnpm reads it as an option,
      so any pnpm setting could be set). Residual, accepted with `go test`'s: `pnpm test`/`run` install what
      `package.json` names before running (pnpm's default), through the egress allowlist; dependency install
      scripts stay blocked by pnpm's build allowlist.
    - Twelfth fresh review: a carriage return is refused (bash keeps it inside a word, so `make all x<CR>echo
      SHELL=…` ran inline code); file prompts are held to the working tree — the worker names paths under the
      session's directory relative to it, and any absolute, home or `..` path in a read/edit/move/search title
      is not routine, nor is a never-routine word such as `secret`; `pnpm-workspace.yaml`, `mise*.toml` and
      `.tool-versions` are sensitive (they change tool settings, including pnpm's build allowlist); `cp`/`mv` of
      `dir/.` is refused (it moves dotfiles whose names never appear).
    - Twelfth review, second half (tokens, API, worker, UI): a reused live orchestrator session whose token
      died (turned off and on, moved, past its TTL) is relaunched with a fresh token, since the MCP header is
      fixed at `session/new`; moving the orchestrator to another profile switches the project's open
      orchestrators to it (the ADR-0068 switch) as well as revoking their tokens; the sink holds back a trailing
      partial `cot_…` until the next flush, so an idle flush cannot split a token past redaction; minting
      refuses a project whose orchestrator is off; the UI hides the pin from viewers and offers nobody but the
      creator the controls of an orchestrator. Kept on purpose: `start` may use any profile the owner could
      pick (the answer level governs answering, not starting); one orchestrator turn loop per worker (other
      workers claim the rest); settings gating follows every other project panel (`my_role`).
    - Thirteenth fresh review: `cp`/`mv` refuse any operand with a `.` element anywhere (`a pkg/. .`,
      `pkg/./`); `node_modules/` paths are sensitive (a `link:` dependency is a symlink out of the tree), and
      the worker names a file prompt's location by where its symlinks really land when that is outside the
      session's directory (when the worker cannot see the path, the classifier's own rules still apply);
      mise's `.mise/` and `mise/` directories and `rust-toolchain(.toml)` are sensitive. Residuals: symlinks
      committed in the repository are repository-owned content; pnpm's build allowlist can also be set in
      `package.json`'s `pnpm` field, so the egress allowlist, not pnpm, bounds what dependencies fetch.
    - Thirteenth review, second half: the sink holds back a possible token tail only on flushes made while
      text still streams (the idle timer, the size cap); a tool call, notice, stream switch or finish takes
      the whole buffer, so no text moves past a tool call. Minting checks the orchestrator is on and inserts
      in one statement under a share lock on the project row, so an off/on cannot leave an unrevoked token.
    - Fourteenth fresh review: a line that both writes a file (tee, cp, mv, uniq, touch, mkdir, gofmt -w) and
      runs a tool (go, pnpm, npm, yarn, node, cargo, make, pytest, python, mise, git) is not routine — the write
      could be what the tool loads (`tee package.json && pnpm test` ran inline code); `tsc` is routine only
      with `--noEmit` (its tsconfig can name an `outDir` outside the tree); a location is appended unless the
      title already names it as a whole word. The sink redacts before holding back and scans only after the
      last complete token (holding a whole token's final `c` had let 42 characters through unredacted), shows
      a held tail after a longer quiet spell, and flushes before a permission prompt; the pin opens the
      viewer's own orchestrator; an answer share-locks the repository row it reads the level from.
    - Fifteenth fresh review: `pnpm exec tsc` is off the routine list (even with `--noEmit` the tsconfig's
      `tsBuildInfoFile`/`generateTrace` write anywhere, outside the tree included); `apm.yml`,
      `apm.lock.yaml`, `apm_modules/` and `.apm/` are sensitive (APM staging installs agent config from them);
      a file prompt's path glued to a prefix (`path:/opt/x`, `[/etc/x]`) is still held to the tree.
    - Fifteenth review, second half: the sink's holdback is replaced by a per-stream token filter applied as
      text arrives. It remembers a token in progress across chunks and flushes, emits `cot_[REDACTED]` the
      moment the underscore arrives and drops up to 43 token characters after it, so no pause, size cap, tool
      call, retry line or finish can split a token past redaction (a 1.5 s pause or a retry line had let one
      through). A message chunk flushes a buffered thought first, and a notice or retry line flushes both,
      so transcript order holds. The resolver requires the token's owner to still be a maintainer or
      contributor of the project.
    - Sixteenth fresh review: `mv` and recursive `cp` are off the routine list (they move a symlink as a
      link, and a committed relative link from deeper in the tree then points outside it — `mv
      packages/foo/LICENSE x && … | tee -a x` wrote two levels up); plain `cp` follows links and stays;
      `pnpm run`/`npm run` take the script name only (further words reach the script); `.huskyrc`,
      `husky.config.*`, `.lintstagedrc`, `lint-staged.config.*`, `.venv/` and `*.pth` are sensitive.
    - Sixteenth review, second half: an orchestrator's agent and scope cannot be switched by its creator (the
      project settings choose them; the composer's agent chip says so), and a token is minted and resolved
      only while the conversation runs on the project's orchestrator profile; a cut-short token in a tool
      preview has its visible part masked; the stream filter masks only a word starting `cot_` (not
      `apricot_count`) and writes the mask with the first hidden character (an echoed `cot_[REDACTED]` is
      left alone); the agent's prompt error is masked before it becomes the turn's failure message.
    - Seventeenth fresh review: every ADR-0093 environment declaration is sensitive (`devbox.json`/`.lock`,
      `.devbox/`, `devenv.*`, `flake.nix`/`.lock`, `shell.nix`, `default.nix`, `.envrc`, any
      `mise.*.toml`), since preparation fetches and builds from them and feeds the agent's launch environment;
      `gofmt --w` counts as a write; `grep -R` (follows symlinks) is off the list. The worker writes the token
      file through an `os.Root` at the agent's HOME, replacing a planted `.communication` symlink instead of
      following it out of the sandbox. The stream filter also masks a mid-word `cot_` (coloured output) once 16
      token characters follow, releasing shorter words when the text segment ends. Minting requires a writing
      membership, and an orchestrator answer re-checks under a share lock that the orchestrator is still on.
      Kept: a profile move journals `project.orchestrator.changed`, not a per-conversation switch row; a
      repository's own environment declaration (GOFLAGS, an in-tree PATH entry) is repository-owned.
    - Eighteenth fresh review: what environment declarations and APM packages pull in is sensitive — any
      `.nix` file, `devenv.local.*`, `devbox.d/`, and APM primitive files (`SKILL.md`, `*.agent.md`,
      `*.prompt.md`, `*.instructions.md`, `*.chatmode.md`), since the lock digest does not cover local
      packages; an execute prompt whose rawInput carries any member beyond the plain command's keeps the
      adapter's title. The worker mints only for the profile the claim launches (the turn's stamped profile)
      when it is still the project's orchestrator profile; a drain never ends a token in progress (a held
      mid-word fragment is masked, and the rest stays masked), and a mid-word match needs an uppercase letter
      or digit among its first 16 characters (snake_case words stay readable); serve refuses (400) text,
      prompts and titles the orchestrator sends that carry a `cot_` token or 16+ characters of one; a stderr
      tail starting inside a token masks that leading run.
    - Nineteenth fresh review: an argument starting with `@` is refused for every command (`pytest @args.txt`
      read any option from the file), and `%G` in an argument is refused (git's signature formats run gpg).
    - Nineteenth review, second half: the reconciler, disconnecting a session lost with its worker, revokes
      the orchestrator tokens minted up to that binding's connect time (the dead session never ran its own
      revoke; a newer session's token, minted later, is kept); a launcher retry line no longer resets the
      stream filter mid-token; the worker drains its orchestrator and chat loops side by side.
    - Twentieth fresh review: codex-acp 2.6.0 strips whichever shell the model chose (`bash `, an optional
      `-lc`, any path), so its string command is not what runs (`bash make` runs an agent-written `./make`);
      a codex execute prompt with a string command now carries "(unverified: codex-acp may have removed the shell
      that runs this)" and is never routine, until the adapter passes the full command. `workdir` is checked like
      `cwd`, and a `cmd` member keeps the adapter's title.
    - Twentieth review, second half: an orchestrator token names the binding it was minted for (migration
      00040, `orchestrator_tokens.binding_id`). Recording an orchestrator session's binding revokes every other
      live token of the conversation (a session lost with a worker that restarted under the same id before a
      reconciler pass, or whose drain timed out) and links the new token; the reconciler revokes the token
      linked to the binding it disconnects (replacing the time comparison, which mixed the worker's and the
      database's clocks). Permission option labels are masked like titles. Kept: token mint and revoke write
      no audit event of their own; the session connect/disconnect events and the token rows record them.
    - Twenty-first fresh review: codex-acp 2.6.0 lists only a file change's source path, never its move target,
      so a codex edit/move/delete prompt carries "(unverified: codex-acp does not name every path a change moves to)"
      and is never routine (ClassifyPrompt refuses any title with an "(unverified: …)" note); `mise.lock` (any `mise*.lock`) and `.cursorrules` are sensitive. Kept: a search title's
      symlinked operand is not resolved (no gain over the committed-symlink residual).
    - Twenty-first review, second half: the reconciler also disconnects a binding whose worker restarted
      under the same id (`connected_at < workers.started_at`, both the database's clock), revoking its linked
      token; it revokes a token still unlinked to any binding after an hour (the worker died between mint and
      launch); closing a binding revokes its linked token in the same statement. Kept: a demoted owner's token
      is refused while demoted and works again if promoted back inside its TTL (the resolver comment now says
      so); a stream that repeats `cot_` several times before a token can show the token's last 8 characters.
    - Twenty-second review: the restart rule no longer disconnects bindings (that broke ADR-0016's resume of
      ordinary chats and attempts after a quick restart); the reconciler only revokes the orchestrator token
      linked to a binding whose worker restarted under the same id, and an orchestrator relaunch mints anew.
      Kept: the one-hour unbound sweep reads `created_at` from the minting worker's clock (a clock an hour slow
      would only force a relaunch each turn); two launches racing for one conversation cannot happen while a
      conversation runs one turn at a time.
    - Twenty-second review, classifier half: `.miserc*.toml` (mise reads it before any mise.toml and it can
      rename which files load as config) and `go.work`/`go.work.sum` (a `use` line points go test at code
      elsewhere) are sensitive; a title's session directory is stripped only where it starts a path.
    - Twenty-third review, worker half: no must-fix or should-fix. Kept: an answer or message already waiting on
      the project lock while a maintainer moves the orchestrator to another profile goes through on the token it
      was authorized with (a window of milliseconds; the next request is refused).
    - Twenty-third review, classifier half: no must-fix or should-fix. Nits fixed: a dangling symlink (to a file
      not created yet) is followed by hand so a write through it to elsewhere is named by where it lands;
      `.yarn/` and `.devenv/` are sensitive. A follow-up check of that fix found a relative dangling target read
      from the link's lexical directory (a regression under a symlinked directory); it is now read from the
      real directory, link hops are counted apart from missing parents, and an unreadable path is never inside. A second check found `..` in a
      dangling target cleaned as text before the link ahead of it was followed; a `..` element in the path or in
      any link target now means outside (the classifier refuses `..` in titles anyway). A third check: a relative
      location is resolved from the session directory (it had been skipped), a link into `/proc/self` or
      `/dev/fd` is outside, an unresolvable session directory fails closed, and every sensitive-path boundary
      takes the same characters (backtick, comma, brace). A fourth check: an existing
      regular file with more than one hard link is outside (a write changes its other names), anything under
      /proc or /dev in any spelling or reached through a link is outside (it names the worker's own fds), and
      the home/system-path and file-word splits take braces and commas too (`Edit {/opt/x}` had been routine).
      Hard-linked in-tree files (pnpm's store lives under the already sensitive node_modules/) are refused. A fifth check: a link that stays in the tree but lands on another file
      (notes.txt -> .git/hooks/pre-commit) is named by its real path, which is never routine; every path-like
      word of a file prompt's title is resolved the same way (Grep and a move's destination carry no
      locations); the file-word split breaks on anything but letters, digits and `/._-~$*?`. A sixth
      check: a name with spaces or punctuation (`grep x my dir/data`, Claude's unquoted Grep path) split into
      words that never reached the link, so every run of up to 8 title words is resolved as the exact title text;
      a file prompt with more than 64 words is marked unverified instead of checked in part (this also bounds
      the work); `*` and `?` are path characters, so `**/*.go` globs stay routine. A seventh check: a linked name that starts or
      ends with punctuation (`@lnk`, `'lnk'`, a zero-width space) or runs past 8 words still escaped, since a
      search title has no structure to find the path in; a file prompt (read, edit, delete, move, search) with no
      ACP locations is now marked unverified and never routine. Claude's Grep, Glob and LS send none (Claude does
      not normally ask before them); every Read, Write and Edit prompt carries its locations. An eighth check: Claude Code
      keeps its shell's working directory between Bash calls and resolves relative paths against it, so after
      `cd .claude` a prompt naming `settings.local.json` hid where it wrote; every agent now launches with
      `CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1` (re-applied last wherever delivered secrets are merged, so a
      secret of that name cannot turn it off), a relative file location is unverified, and Claude's `command_description` rawInput key keeps a plain
      command routine. A ninth check: the classifier unwrapped a title in one pair of backticks,
      but bash runs `` `cat run.txt` `` as command substitution, executing the file's contents; the unwrap is gone
      (a backticked command is refused as substitution) and an execute prompt is titled with rawInput's command
      whenever it differs from the title at all. The tenth check found no must-fix or should-fix;
      its nit is fixed: launches pin `SHELL=/bin/bash` (Claude Code picks zsh when SHELL does not name bash and
      a repository environment puts zsh on PATH, and the classifier judges by bash's rules).
      Production proof on c2d5441: the orchestrator could not report go test's result because a tool output
      preview kept only its first 512 bytes (`go: downloading …` lines). Output previews now keep a quarter of the
      budget from the start and the rest from the end, cut on UTF-8 boundaries; input previews are unchanged. A
      fresh check found the ACP edge had already cut output to its first 2 KiB (so the tail was not the end) and
      that a secret split by that cut escapes whole-value redaction: the edge now keeps both ends within 16 KiB
      (joined linearly), the worker redacts that string before its 512-byte cut, and a split secret's fragments sit
      about 4 KiB from either end, beyond the preview. A second check found that a tail on an in-progress update,
      next to the following update's head, could rebuild a secret split across two updates (each is redacted on
      its own and the UI joins them): only a completed or failed update keeps its end; in-progress updates stay
      head-only, as before. A third check found an adapter that sends updates after a terminal one could still
      rebuild such a secret: only a tool call's first completed or failed update keeps its tail, and later
      updates for that call journal no output (truncated true). Residual nit: an adapter that sends its final
      content with no status and then a status-only completed update shows no tail (head-only, as before). A
      fourth check found the pipeline attempt sink redacted only after the cut (its wrapper redacts journaled
      payloads): the attempt transcript now carries the same redactor, so the uncut text is redacted first. A
      fifth check found no must-fix or should-fix but an accepted residual (a single-line secret over ~12 KiB
      split by the edge cut showed ~380 bytes); closing it showed that matching fragments cannot work, because
      redaction shrinks the text and pulls unmatched fragments into the preview. Design now (replaces the
      joined-string edge cut above): the edge passes output of 16 KiB or less whole; a longer output travels as
      head (first 4 KiB) and tail (last 12 KiB) in `domain.ConversationEvent` Output/OutputTail/OutputCut, and
      the field docs make every consumer drop the partial line beside each cut before redaction. The worker sink
      does: it drops those lines, redacts each part, and joins them with "…"; an in-progress update that does not
      end with a newline also drops its partial last line (a streamed update can stop mid-secret) and never
      journals the tail; a long output with no line break shows "(long output with no line breaks; not shown)"
      on its final update. Only lines that touch a cut or a stream end are dropped, and every remaining line of a
      secret is whole, which the redactor matches. Pre-existing limits, unchanged: a secret line under 8 bytes is
      never matched, and a secret the agent itself prints only in part is not matched. Checked by two pi review
      rounds and a fresh review (60,000 simulated cases against the original 2048-then-512 pipeline: no new
      exposure); the head-only preview cut now backs off to a rune boundary. Production proof on f3d1ad8 passed: the Pi
      orchestrator started Claude Code in the communication repo, answered `go test ./...` allow-once, reported
      its ok lines and left `git push --dry-run` for the user. Kept: files a repository's config points to (scripts mise.toml
      sources, devbox include plugins, CLAUDE.md `@` imports) are the "files an earlier prompt wrote" residual.
    - Routine is not safe: every routine entry point (`go test`, `pnpm run`, `make`) runs repository code the
      agent may have edited, and file kinds accept any path the sandbox exposes. The sandbox, not the
      classifier, is the isolation boundary; `routine` only keeps an orchestrator from approving pushes,
      network, credentials, agent configuration and writes outside the tree.
    - `read`/`edit`/`move`/`search` prompts are routine only when their title names no sensitive path; `think`
      (Claude's subagent tool) is no longer routine.
    - A closing session revokes only the token it minted (by id); another worker's newer session keeps its
      token. Clearing the project's orchestrator profile revokes the project's tokens in the same transaction,
      and the resolver refuses any token of a project without an orchestrator profile.
    - Kept on purpose: a worker without `COMMUNICATION_ORCHESTRATOR_URL` still claims orchestrator turns and
      fails them with a sentence naming the variable — a loud refusal beats a turn queued forever in a
      single-worker install (Helm sets the URL by default). The `permission.decided` envelope's actor stays the
      human the orchestrator acts for (adding an actor kind is an event-schema change); the payload's
      `decided_by_kind`/`decided_by_conversation_id` carry the attribution.
13. **Final review fleet (2026-12-12, on a8b72fc).** Nine pi reviewers, one area each, plus a fresh review.
    - Must-fix: the answer gate classifies the title stored in `permission_requests`, which the worker cut to 200
      bytes, so a cut could hide a command's dangerous end or drop the `(unverified: …)` note (a cut `Edit …`
      title was routine). Every cut title now ends with an unverified note (the title's own trailing note when it
      fits in half the budget, else "the title was cut"), and `ClassifyPrompt` refuses a title ending in "…".
    - Settings: a case-different id of the same profile no longer reads as a move (no event, no token
      revocation). Lock order: every journal writer (settings, repository add/patch, membership) appends, taking
      the project's journal lock, before it updates the project row; the orchestrator answer path share-locked the
      repository and project rows first and deadlocked against them (verified 40P01), so it now takes the journal
      lock before its share locks.
    - A permission title that lost a secret to redaction is marked unverified (redaction rewrites the text the
      gate classifies), both paths redact before the 200-byte cut, an agent-written trailing note is kept only with
      the generic note after it, and `ClassifyPrompt` also refuses any title containing a redaction marker
      (`[redacted…`, `<redacted>`, any case: a later redaction pass can eat a note); the token resolver compares expiry on the database clock.
    - Tokens: mint times come from the database clock (a fast worker clock extended an unbound token's life); the
      reconciler also revokes a live token whose binding is not `connected`; comments claim only the
      revocations that happen (close, profile clear, sweep; the resolver refuses the rest); migration `00041`
      makes `orchestrator_tokens.binding_id` `ON DELETE SET NULL` so a binding can be pruned, with a `BEFORE DELETE`
      trigger on `acp_session_bindings` that revokes the binding's live tokens in the same transaction.
    - CLI: redirects are never followed (Go forwards `Authorization` to the same host on another port); `send`
      prints "busy" only for a 409 whose type's last segment is exactly turn-in-progress, else the problem's detail
      with "(HTTP 409)"; `--json` rejects a non-JSON or capped body and treats 204 like plain mode; `start` requires
      `--repo`; usage errors exit 2 and `-h` anywhere is help with no request. Output: server text is stripped of
      control characters and error text capped; whole `cot_` tokens and the file token are redacted; all output is
      buffered and refused (exit 1) if, after decoding escapes and deleting whitespace, control and Unicode
      format/separator characters, it contains the file token. Partial-token redaction was tried and dropped: it
      orphaned suffixes and refused ordinary prose. Serve keeps only token hashes and the worker journal redacts
      `cot_` tokens, so this guard is defence in depth for the one secret the process holds. The guard targets accidental
      printing (an echo, a log line, any escaping or invisible split); it does not try to defeat deliberate
      obfuscation such as visible filler characters between short fragments, since the agent that runs the CLI can
      read its own token file anyway. Kept on purpose: the CLI
      honours `HTTP(S)_PROXY`, because nono's proxy is the sandbox's only egress path to serve; with an `http://`
      serve URL that local proxy sees the bearer header, as it is part of the worker's own sandbox.
    - Session API: `wait` answers 503 (not 401) for a resolver error other than an invalid token; `?timeout` is
      clamped before it is multiplied (an overflow ended a wait at once), non-positive stays 422; `read` reports
      `truncated` at the 20-page cap and when its probe fails; every refusal to reach a session or prompt (an id
      outside the orchestrator's scope, a malformed id, a refused answer) writes an audit row against the token's own
      project, never the requested id's project, under the route's action; an unknown repository name is input,
      never a denial row: a list filter answers 404, a start request 422 (the store's validation error, as on the
      browser route). Project-scoped refusals (open, project, list, start) are audited against the project.
    - UI: the "sent by the orchestrator" mark comes from the `conversation.message.user` frame (only the value
      `orchestrator` is taken from it), so it survives the turn's end, in the transcript and the attempt dock;
      orchestrator chats are left out of the command palette, starter pills, repository lanes, happening-now, new
      chat pane and the Threads count; the pin ignores an archived orchestrator. The Needs-you badge still counts a
      pending prompt in the orchestrator's own session: that is a decision for its owner.
    - Output previews: a status-only terminal update no longer consumes the one tail; an incremental stream's next
      piece drops its first line when the previous update dropped a partial line, and an update with no output
      keeps that state; a tail cut that lands on a line boundary keeps the whole line. Known limits: the FIRST incremental
      piece that happens to begin with the whole previous text reads as cumulative. A final update drops its
      unterminated last line when the call was already in progress or cut (nothing would return it whole), and
      such an update latches the call even when all of its text was dropped; only a plain uncut, unstreamed final
      output keeps a last line without "\n" (an `ok`), so a tool killed in the middle of printing a secret can
      still show that partial line, as the original head-only pipeline did. The edge's head is a fixed prefix
      (max/4 less one byte) so the cumulative updates of one call keep the same head, and a cut head that is a
      prefix of the previous whole text still reads as cumulative.
    - Decided, no code change: codex-acp wraps commands in `bash -lc`, and the title shows the inner command. A
      login shell reads profile files from `$HOME`, but writing them needs a non-routine prompt or repository code
      a routine command already runs (the accepted "routine is not safe" residual above), so it adds no
      capability; marking every `bash -lc` unverified would make no Codex prompt routine.
    - Second fleet on 7ca80be (ten pi workers, then pi reviews of each fix): take-control now locks the turn row
      before the journal (it could deadlock against a worker write; TestTransferControlTurnLockOrder); the
      repository Activity feed hides orchestrator sessions; a launch whose token was revoked before it connected
      fails instead of linking a dead token; migration 00042 makes the 00041 trigger function SECURITY DEFINER with a fixed
      search_path, refuses any table but `acp_session_bindings`, and is not executable by PUBLIC; a page-cap probe
      that finds access gone refuses like a page read; project-scoped bearer refusals write audit rows; any title
      mentioning "redacted" is never routine.
    - Kept: a cut title's kept note can be agent text shaped like a note (display only; the gate still refuses);
      a dropped partial line may give an empty preview marked truncated (accurate).

## Consequences
- The owner can coordinate a project from one chat with any agent, including a local pi model.
- The product gains its first agent-held API credential. Its blast radius is one project's sessions, bounded by
  the owner's own permissions and by per-repository answer levels.
- Prompt answering by an agent is new: the transcript must show, on each answered prompt, that the orchestrator
  answered and for whom.
- Pi workers never raise prompts (ADR-0069 `autonomous_within_sandbox`), so answer levels govern Claude Code and
  Codex workers.

## Security/privacy
- Threat: a worker session's output (repository content, web pages) steers the orchestrator into harmful actions.
  Mitigations: answer levels default `off`; `routine` never covers pushes, PRs, secrets or new network; the
  orchestrator cannot change settings, secrets, members or answer levels (no such tool); every action is attributed
  and visible in both transcripts.
- Threat: token theft from the pod. Mitigations: file not env; short TTL; bound to one project; only the
  orchestrator routes accept it; revocation on close.
- Threat: escalation through recursion. Mitigation: no tools for started sessions; orchestrator conversations are
  not valid targets.
- Fail closed: unknown repository, unknown level, unclassifiable prompt, expired token → refuse.

## Verification
- Unit: token minting/hash/TTL/revocation; route guard (bearer accepted only under `/api/v1/orchestrator/`);
  answer-level decisions per prompt class; recursion guard.
- Authz integration (Postgres): other project refused; ungated repository refused; owner without access refused;
  attribution columns written.
- kind cluster: pi (local model) orchestrator drives a Claude Code worker via the CLI — start, wait, read, answer a
  routine prompt in a `routine` repository, refused in an `off` one.
- Production: the Communication project's orchestrator does the same; screenshots at 1280 and 390.
- No PASS is claimed for MCP delivery or pi tool use until observed.
- **Implementation status (2026-12-11):** the code above is built and covered by unit, Postgres and route tests
  in the repository, but the kind-cluster and production rows above are still pending. Nothing here is verified
  behaviour yet.

## Migration/rollback
Additive: `00038` (nullable `projects.orchestrator_profile_id`,
`repositories.orchestrator_answers` default `off`, `conversations.kind` default `chat` with one open orchestrator
per project and owner, `permission_requests.decided_by_conversation_id` plus the widened `decided_by_kind` and
decision CHECKs, and the `orchestrator_tokens` table storing only SHA-256) and `00039`
(`conversation_turns.submitted_by_conversation_id` with the two-way honesty CHECK, `submitted_via` gaining
`orchestrator`), then `00040` (token `binding_id`) and `00041` (that foreign key `ON DELETE SET NULL` plus the revoking trigger;
Down drops the trigger and restores the plain key), then `00042` (the trigger function SECURITY DEFINER, guarded to its
table, not executable by PUBLIC; Down restores 00041's invoker function). Rollback: clear the profile id (no orchestrator starts), revoke all orchestrator tokens; the
columns can stay.
