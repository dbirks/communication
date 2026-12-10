# ADR-0095 — A project orchestrator: an ACP session that drives the project's other sessions

- **Date:** 2026-12-10
- **Status:** Proposed (owner brief 2026-12-10; decisions D1–D4 on plan page `orchestrator.html` default to the
  recommended options below until the owner changes them)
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

## Migration/rollback
Additive: nullable `projects.orchestrator_profile_id`, `repositories.orchestrator_answers` default `off`,
`conversations.kind` default `chat`, `decided_by_kind` value, token table. Rollback: clear the profile id (no orchestrator
starts), revoke all orchestrator tokens; the columns can stay.
