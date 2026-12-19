# ADR-0097 — Agent visuals: typed visual documents published through a scoped tool

- **Date:** 2026-12-13
- **Status:** Proposed (owner decisions V-D1…V-D3 of
  [`docs/goals/local-first-and-visuals.md`](../goals/local-first-and-visuals.md), 2026-12-13)
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0095 (project orchestrator: the bearer-token tool channel this reuses for
  delivery only, not for its authority), ADR-0096 (the local profile, where visuals default on),
  ADR-0016 (turn leases and fencing), ADR-0020 (artifacts and the scriptless preview origin),
  ADR-0013/0014 (migrations, HTTP conventions), ADR-0042/0025 (the canvas and layout components),
  spec 08 "Tool action policy" (the opt-in rule for app tools inside coding sessions),
  spec 05 "Secrets / credentials design" (redaction as defence in depth),
  `internal/visuals` (the schema and validator, work package V1).

## Context

The owner wants agents to *show* their work: a flow or architecture graph, an auth map, a domain
map, a folder tree of what a change added — accumulating in the chat, revised as the turn goes on,
with what is only proposed drawn dashed against what exists
(`docs/goals/local-first-and-visuals.md`, "What the owner wants" § 2, V-D1…V-D3).

Facts this decision has to live with, all observed in the tree today:

- **There is no structured-content channel from agent to UI.** The ACP edge maps session updates to
  text kinds only — `agent_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update`,
  `plan` with no payload, everything else `unknown` (`internal/agent/acp/handle.go:702-756`, and
  `contentText` reads only the text field, `:760-765`); the turn sink drops `plan` and `unknown`
  rather than inventing kinds (`internal/worker/sink.go:506-510`), and the transcript renders agent
  text through the app's own markdown reader (`ui/src/components/Transcript.tsx:90-111`).
- **That reader never produces HTML.** `ui/src/lib/markdown.tsx:14` — "nothing is turned into
  HTML"; there is no sanitizer library and no `dangerouslySetInnerHTML` anywhere in `ui/src`
  (grep over `ui/src` for `rehype-raw|dangerouslySetInnerHTML` returns nothing, 2026-12-13). Any
  design that puts agent-authored markup in the app origin contradicts the rule the UI already
  holds itself to.
- **Agent-authored HTML that is shown today is not interactive.** The one existing path for
  "an agent wrote something renderable" captures `.html`/`.md` files from the turn's changeset as
  artifacts (`internal/worker/unit_capture.go:244-292`, extension table `:300-310`) and previews
  them on a *separate origin* with `Content-Security-Policy: sandbox` plus
  `default-src 'none'` (`internal/api/artifact_preview.go:27-28,155-156`), which the client embeds
  with `sandbox=""` (`ui/src/components/Artifacts.tsx:194-200`). It is scriptless and non-interactive
  by construction, and it lands after the turn, not during it.
- **The drawing components already exist.** `@xyflow/react` 12.12.1 and `@dagrejs/dagre` 3.1.3 are
  shipped dependencies (`ui/package.json:22,28`); the studio canvas already draws a
  proposed/edited ghost overlay (`ui/src/components/studio/StudioCanvas.tsx:227`, styled
  `ui/src/components/studio/nodes.tsx:348-354`) and the pipeline graph already lays out with dagre
  (`ui/src/lib/pipeline/layout.ts:372`) with dashed styling for not-yet-real state. No new UI
  dependency is needed.
- **Agents can already be given a scoped HTTP tool.** ADR-0095 built one: a bearer service under
  one path prefix (`internal/api/orchestrator_auth.go:13`, whose registrar panics if a route is
  mounted anywhere else, `:55-67`), a token that stores only its SHA-256
  (`internal/store/postgres/orchestrator_tokens.go:55`) and binds project + conversation + owner
  (mint `:80-125`), delivered as a 0400 file under the agent's HOME
  (`internal/worker/orchestrator_files.go:26,71`), revoked at session close
  (`internal/worker/orchestrator_turn.go:146-163`), spoken to by a CLI in the same single binary
  (`cmd/communication/sessions.go:334-346`, wired `cmd/communication/main.go:85`, binary copied into
  the worker image at `worker/Dockerfile:295`) and by MCP when the launcher advertises
  `mcpCapabilities.http` (`internal/agent/acp/handle.go:315-333`, entry built at
  `internal/worker/turnloop.go:878-897`).
- **But that token's authority is the wrong authority here.** An orchestrator token can start,
  message, wait on and *answer* the project's sessions. A diagram tool must not come with that
  (ADR-0095 § 3, § 7; the same conclusion issue #831 reaches — "reuse the delivery pattern, not the
  authority").
- **Pi has no MCP path.** pi-acp advertises `mcpCapabilities.http = false` and does not forward
  `mcpServers` (ADR-0095 § Implementation notes 11; `docs/compatibility/ACP.md:121,125` — the CLI
  row is PASS, the MCP row is "not offered"). A design that reaches only MCP-capable harnesses
  excludes the agent the owner actually runs locally.
- **App tools in coding sessions must be opted in.** Spec 08 ("Tool action policy",
  `communication-spec/08-assistant.md:20`): "Agent must never possess Communication administration
  tools by default **inside ordinary coding ACP sessions**. An optional future Communication MCP
  server/CLI may expose project-scoped capabilities to explicitly opted-in agent profiles." A
  `visuals` tool is exactly that future surface, arriving, and it inherits the rule.
- **Per-profile booleans are the established shape of a profile capability.** `agent_profiles`
  gained `commit_granted`, `sandbox_enforcement`, `apm_*` and `secret_mount_ids` as columns
  (`internal/store/postgres/migrations/00004_m3_workspaces_secrets_artifacts.sql:448-468`) and every
  write to a profile needs the organization's library role
  (`internal/api/agent_profiles.go:283-290,533-538`).
- **Staleness needs a per-turn source of changed paths.** A turn's capture records the modified-path
  manifest per repository (`internal/store/postgres/migrations/00004_m3_workspaces_secrets_artifacts.sql:224-227`,
  written by `internal/store/postgres/unit_artifacts.go:133-140`), so "what this chat's later turns
  touched" is answerable from rows that already exist.
- **The schema and its validator are being written now** as `internal/visuals`: `SchemaV1 =
  "visual-doc/v1"`, `MaxBytes = 256 << 10`, lenses `graph`/`tree`, states
  `existing|added|changed|removed|proposed`, refs as repo-relative `path` + optional `line`, strict
  unknown-field rejection and an id pattern (`internal/visuals/doc.go:17-126`,
  `internal/visuals/validate.go:21,59`). This ADR freezes that contract; V1's code must match it,
  not the other way round.

## Options considered

| Option | Advantages | Disadvantages | Evidence |
|---|---|---|---|
| A. Agent authors HTML/SVG, shown in a sandboxed iframe in the chat | Maximum expressiveness; nothing new to validate | Not interactive under ADR-0020's preview wall, and interactive-on means a second origin, a CSP surface and unscanned content; contradicts the app's no-HTML rule; no revisions, no evidence, no staleness; the field's own caution — artifact content is not scanned, and injection trials published secret-carrying pages (r-viz-prior-art § 1–2, citing pluto.security/blog/inside-claude-artifacts and code.claude.com/docs/en/artifacts, read 2026-12-13) | `internal/api/artifact_preview.go:27-28`; `ui/src/components/Artifacts.tsx:194-200`; `ui/src/lib/markdown.tsx:14` |
| B. Agent authors Mermaid/D2 text, the app renders it | Cheap, familiar, portable | The renderer is the attack surface: Mermaid sanitizes but must be configured, and D2 reads files and fetches images unless the runner is locked (`--allow-local-files=false --bundle=false`; r-viz-prior-art § 1, citing mermaid.js.org/config/usage.html and docs.kroki.io, read 2026-12-13); ACP's own security draft says clients should not auto-run diagram renderers on agent content (agentclientprotocol.com/protocol/v2/security, read 2026-12-13). No ids, so no stable revision-to-revision animation | external, above |
| C. MCP-only delivery (an `Mcp-Apps`/tool surface, no CLI) | One delivery path; richest harnesses get tool discovery for free | Excludes Pi, the owner's local agent; and MCP Apps views need a client that renders them (Claude Code does not; r-viz-prior-art § 1, mcpbundles.com/guides/mcp-apps-host-compatibility.md, read 2026-12-13) | `docs/compatibility/ACP.md:125` |
| D. Typed JSON documents, published through a scoped bearer tool offered as both CLI and MCP, drawn by app components | Safe by construction (no path from agent text to DOM); interactive; revisioned; evidence-linked; reuses ADR-0095's proven delivery with a narrower authority; the validator can be fuzzed like `internal/pipelines/schema` | New tables, a new token kind, one more CLI subcommand; a schema to version | chosen; V-D1…V-D3 |
| E. Automatic projection from git/symbols/OpenAPI (no agent authoring) | Grounded, no model in the loop | Answers a different question than "what does *this* agent think/believe it changed"; cannot express a proposed edge; crawling is out of scope in this goal | `docs/goals/local-first-and-visuals.md` "Out of scope now" |

## Decision

Option D. Three decisions, matching V-D1…V-D3 of the goal document, plus storage.

### 1. V-D1 — What an agent publishes is a typed JSON document, never markup

A visual document's body is a `visual-doc/v1` JSON object (`internal/visuals/doc.go:17`): a
`lens` of `graph` or `tree`, a `title`, an optional `summary`, and — for the graph lens — `groups`,
`nodes` and `edges` with **ids that are stable across revisions** (so the UI animates what moved
instead of redrawing), each carrying a `state` of `existing | added | changed | removed | proposed`
(`proposed` renders dashed and is never a claim about the world), plus `refs` naming
**repository-relative paths** with an optional line (`Ref{path,line}`, `internal/visuals/doc.go:97-100`).
The tree lens is a root and a flat list of entries with the same states
(`internal/visuals/doc.go:115-126`). There are no URLs, no absolute paths, no raw HTML, no inline
SVG, no embedded scripts, and unknown fields are refused (`internal/visuals/validate.go`).

- **Server-side validation is the boundary.** Every body is parsed by `visuals.Parse`
  (`internal/visuals/validate.go:59`) before anything is stored: whole-document cap 256 KiB
  (`MaxBytes`, `internal/visuals/doc.go:20`), part caps (`:23-29`), id grammar (`validate.go:21`),
  ref paths cleaned, repo-relative, `..`-free and NUL-free, edges joined, states in the closed set.
  A refusal answers 422 with the validator's problem list (JSON pointer paths), and nothing is
  written. This is the same posture `internal/pipelines/schema` takes, and it gets the same
  property/fuzz treatment (Verification).
- **Rendering is app-owned.** Only `ui/src` components drawn with `@xyflow/react` and dagre —
  reusing the layout helper (`ui/src/lib/pipeline/layout.ts:372`) and the ghost/dashed styling
  (`ui/src/components/studio/nodes.tsx:348-354`) — draw a visual document; the shipped lenses are
  the dagre half of that rule and a hand-drawn canvas (`@dagrejs/dagre`, absolutely-positioned
  boxes, one SVG edge layer — `ui/src/components/m4/DefinitionGraph.tsx`'s posture, which itself
  imports no `@xyflow/react`), because hand-drawing keeps the geometry the renderer reads back the
  geometry dagre was given and keeps every agent string a React text node. Nothing from a body
  reaches `innerHTML`, `dangerouslySetInnerHTML`, an `<iframe srcdoc>`, an `<img src>` or a
  `href`. Text from a body is rendered as a React text node, exactly as transcript text is today.
- **Agent-authored HTML, SVG and Mermaid never render in the app origin.** An agent that wants to
  ship markup can still write a `.html` file into its checkout and get today's scriptless artifact
  preview (`internal/worker/unit_capture.go:300-310`, `internal/api/artifact_preview.go:27-28`);
  that path is unchanged and is *not* a visual document. The app never fetches, parses or executes
  agent markup to draw a visual, and no visual renderer ever auto-runs on agent text (the ACP v2
  security guidance cited above is followed, not just noted).

### 2. V-D2 — A `visuals` tool service on ADR-0095's delivery, with its own narrow authority

`serve` gains a `visuals` tool service under **`/api/v1/visuals`** — a second prefix, a second
guard, a second token kind, following `HandleOrchestrator`'s pattern of refusing to mount anything
outside its own prefix (`internal/api/orchestrator_auth.go:55-67`). Operations, one route each, all
acting as the token's owner inside the token's project and conversation. The paths below are the
shipped ones (`internal/api/visuals.go`, `cmd/communication/visuals.go` and
`api/openapi.yaml` agree with each other and with this table; an earlier draft of this ADR put the
writes and the token reads under a `/documents` sub-prefix, which nothing ever implemented):

| Operation | Route (bearer) | Meaning |
|---|---|---|
| publish | `POST /api/v1/visuals/publish` | create a document and revision 1 from a `visual-doc/v1` body |
| revise | `POST /api/v1/visuals/{id}/revise` | append revision `base_revision + 1`; **`base_revision` is required**; a mismatch answers 409, a lens change 422 `lens_change_refused` |
| list | `GET /api/v1/visuals` | the token's conversation's documents, head summary each |
| get | `GET /api/v1/visuals/{id}` | one document's body at `?revision=N` (default head) — the shared door below |

Reads and writes are split across two doors, and one path belongs to both of them. **`GET
/api/v1/visuals/{id}` is one path, two doors: a request that carries `Authorization: Bearer vis_…`
is served by the token rules (its own conversation only, 403 outside it, 404 outside its project), a
request that carries the session cookie by the membership rules every other conversation read uses.
A visuals token is refused on every cookie-only route** — the browser rail
(`GET /api/v1/conversations/{conversationId}/visuals`) and the whole tool surface's mirror image —
and a session cookie is refused on every bearer-only route, so no request is ever authorized by two
credentials at once and neither door can be reached with the other's authority. Which door answered
is visible in the request's own credential, never guessed from its shape. The cookie reads are the
only way the UI obtains a body; both mounts run through the same prefix guard
(`HandleVisuals`, and `HandleVisualsDual` for the door that serves either), so the route that
accepts a visuals token is covered by the discipline that exists to review scope.

| Read (browser, cookie) | Meaning |
|---|---|
| `GET /api/v1/conversations/{conversationId}/visuals` | the conversation's documents, head-revision summary each — what the "Shows" rail lists (capped at the 200 rows the schema states) |
| `GET /api/v1/visuals/{visualId}?revision=N` | one document's parsed body at `revision` (default head), with its `stale` flag and the ordered list of its revisions — both halves travel in the same answer |

`revise` is a compare-and-swap, never a blind overwrite: the store inserts revision
`base_revision + 1` guarded by `head_revision = base_revision` in one statement (the same
single-statement discipline as the orchestrator mint,
`internal/store/postgres/orchestrator_tokens.go:92-121`), so two agents racing one document leave
one loser with a 409 and a `current_revision`, and an agent must re-read rather than silently
clobber. A revision over 256 KiB, or one that fails `visuals.Parse`, is refused before storage.

**Delivery — the same two doors, one service.**

1. `communication visuals publish|revise|get|list` in the single binary (a sibling of
   `communication sessions`, wired in the same switch, `cmd/communication/main.go:85`), reading the
   API URL and the token *file* the way `sessions` does
   (`cmd/communication/sessions.go:334-346`) — never an environment variable for the secret. Because
   the visuals file name is turn-scoped (below), the worker hands the CLI its path in
   `COMMUNICATION_VISUALS_TOKEN_FILE`, the same shape as `COMMUNICATION_ORCHESTRATOR_TOKEN_FILE`
   (`internal/worker/orchestrator_files.go:85`): a path in the environment, never the secret. The
   worker image already carries this binary (`worker/Dockerfile:295`), so this costs no new image
   content. This is the path that works for Pi, and Pi is why it is not optional.
2. **Shipped: MCP tools.** The four operations are also served as MCP tools — `visuals_publish`,
   `visuals_revise`, `visuals_list` and `visuals_show` — on `POST /api/v1/visuals/mcp`
   (`internal/api/visuals_mcp.go`), a Streamable HTTP server in JSON-response mode that mirrors
   ADR-0095's orchestrator endpoint (`internal/api/orchestrator_mcp.go`) exactly: same framing, same
   JSON-RPC protocol errors, authenticated by the same per-turn `vis_` token the CLI uses, and every
   `tools/call` dispatches **through the bearer routes themselves** with the token forwarded
   verbatim, so authorization, validation (`internal/visuals`), the conversation's redaction and the
   errors are the routes' own and there is no second rule to keep in sync. The worker offers the
   entry (`communication-visuals`: URL plus the `Authorization` header, `internal/worker/turnloop.go`)
   only for a turn that holds a credential, and only a launcher that advertises `mcpCapabilities.http`
   receives it (`internal/agent/acp/handle.go:315-333`); a launcher without the capability keeps the
   CLI, which its own tool permission already covers. **Delivery is therefore: CLI always; MCP when
   the agent supports HTTP MCP.** The compatibility matrix (Verification item 4) still records the
   observed row per launcher, and pi's remains CLI-only — pi takes no MCP servers at all.

**Credential — a new token kind, not a reuse.** A *visuals token* mirrors the orchestrator token's
mechanics and narrows the authority:

- minted per **turn** (a chat may run many turns; a diagram tool's authority lasts one of them):
  random 32 bytes, `vis_` prefix + base64url (the prefix marks it for secret scans exactly as
  `cot_` does, `internal/store/postgres/orchestrator_tokens.go:20-21`), **only the SHA-256 stored**,
  bound to (project, conversation, owner) with `turn_id` recorded, so a token is meaningless for any
  other conversation or any earlier/later turn;
- **TTL ≤ the turn's lease** (`ADR-0016` § 3; `DefaultLeaseTTL` 30 s renewed every 10 s,
  `internal/worker/turnloop.go:22-25`): the mint sets `expires_at` to the turn's current
  `lease_expires_at`, and the worker extends it with each successful lease renewal. A turn whose
  lease dies takes its token with it, which is the whole point of the bound.
  *The MCP caveat is real and is inherited, not invented:* an MCP `Authorization` header is fixed
  at `session/new`, so on a session that outlives one turn the header carries the FIRST turn's
  credential while every later turn mints its own — and the per-turn revoke ends that header with
  the first turn, leaving the MCP door dead on the reused session (every call answers 401: the
  fail-closed answer, and no request is ever served with an expired token). The orchestrator's
  remedy — a session found running on a dead token is relaunched with a fresh one — is not wired
  for visuals tokens. The CLI path keeps the strict per-turn bound and stays current across the
  session's turns, because the CLI re-reads its token file on every call
  (`cmd/communication/sessions.go:344`). An MCP-capable agent on a reused session therefore keeps
  the CLI for later turns and loses the MCP door after the first; a relaunch remedy for the visuals
  token is a later question, and the compatibility matrix records what each launcher observes.
- delivered as a 0400 file under the agent's HOME through the `os.Root` discipline that replaced
  the planted-symlink attack in ADR-0095's review
  (`internal/worker/orchestrator_files.go:26` and ADR-0095 § Implementation notes 13, seventeenth
  fresh review, `ADR-0095:261`), next to — never replacing — `orchestrator-token`; never an env var,
  never journalled, never echoed into a transcript.
  **The file name is turn-scoped: `.communication/visuals-token-<turn id>`.** The orchestrator's
  writer is a fixed-path remove-then-create writer (`orchestrator_files.go:67` remove, `:71`
  `O_CREATE|O_EXCL`), which suits the one fixed name it owns but is the wrong shape for a credential
  that exists once per turn: a second turn writing the same fixed path would collide with the first
  turn's file (EEXIST) or unlink a credential its predecessor may still use. The visuals writer
  therefore creates `visuals-token-<turn id>.tmp` with `O_CREATE|O_EXCL` under the same `os.Root`,
  `Chmod`s it 0400 and renames it into place atomically, so a reader never observes a half-written
  token; the previous turn's file is removed at turn end together with the revoke. No turn overwrites
  or unlinks another turn's live credential.
- **The URL has to be reachable from inside the sandbox, which is an operator fact and not a
  detail.** On a sandboxed worker the agent's child runs in its own network namespace
  (`internal/sandbox/nono/loopback_integration_test.go:29-31`), so it has no route to the host's
  loopback: a `COMMUNICATION_VISUALS_URL` on `localhost` or `127.0.0.1` is accepted by the parser,
  joined into the unit's egress allowlist (lazily, at profile materialization — which is why the
  host must be appended before `Verify`, `internal/worker/unit.go`'s `appendAgentEnv`), and then
  cannot be connected to. Name the address serve holds on the network the sandbox is attached to —
  the same rule `COMMUNICATION_ORCHESTRATOR_URL` has always carried, now stated for both because the
  visuals variable defaults to it and inherits the constraint. The failure mode is a connection
  error inside the agent's `communication visuals` call, never a 401 and never a refusal, which is
  why the worker's startup check validates the URL's shape and cannot validate its reachability.
- **accepted only under `/api/v1/visuals/`**. Browser routes and orchestrator routes refuse it, and
  a visuals token resolves to a principal with `IsOrgAdmin` cleared and no CSRF token, as the
  orchestrator's does (`internal/api/orchestrator_auth.go:96-101`). It carries no session-control
  authority at all: it cannot start, read, message, wait on or answer a session; it draws pictures
  about its own conversation;
- revoked when the turn ends, when the conversation closes or archives, when the owner loses the
  project, and when the profile's visuals flag is switched off — each revoke-by-id like
  `RevokeOrchestratorToken` (`internal/store/postgres/orchestrator_tokens.go:186-198`), and the
  reconciler's lost-worker pass revokes tokens of turns it disconnects, as it does today
  (ADR-0095 § Implementation notes 13, nineteenth review second half `ADR-0095:279` and twenty-first
  review second half `ADR-0095:299`; ADR-0095's numbered notes stop at 13 — the fresh-review items
  quoted here are sub-items of it).

**Opt-in, stated plainly, per spec 08.** A visuals token is minted **only** for a conversation whose
agent profile has visuals enabled: a new `agent_profiles.visuals_enabled boolean NOT NULL DEFAULT …`
(the per-profile capability column pattern of
`internal/store/postgres/migrations/00004_m3_workspaces_secrets_artifacts.sql:458`).

- **Local profile (ADR-0096): default ON.** The local install has exactly one tenant — the human who
  ran the command, who is simultaneously owner, admin, and the only reader
  (`docs/adr/ADR-0096-local-profile.md`, Security/privacy: "exactly one tenant"). The feature is the
  product's first-run impression, it writes only into a table of its own about that user's own
  chats, and there is nobody else's project, secrets or permission prompts for it to touch. Turning
  it off by default would hide the thing the owner is trying to see, and the flag still exists so
  the user can turn it off.
- **Team deployment: default OFF, until a person with the right to enable it does.** Spec 08's rule
  is that an agent gets no app tool in an ordinary coding session unless the profile is explicitly
  opted in, and the risk here is the injection case: repository content or a fetched page steering
  an agent into publishing a confident, wrong or secret-bearing diagram into a chat full of
  colleagues. An enablement is therefore an audit event, and the flag is written through the same
  library-role-gated profile write every other profile capability uses
  (`internal/api/agent_profiles.go:283-290,533-538`, the ADR-0086/0095 audit pattern):
  `agent_profile.visuals.changed` with previous and new value and actor. A missing flag, an
  unresolvable profile or an off flag means no token and the route answers 401 — fail closed.
- The CLI's `visuals` subcommand appears in a session's prompt brief only when that session actually
  has the token; a session without one is told nothing (an advertised tool that always 401s is a
  trap). The MCP entry follows the same rule one layer down: it joins the launch only for a turn
  that holds a credential, and needs no brief line at all — a launcher that takes MCP servers
  discovers the tools by `tools/list`. What the shipped brief says is in
  `internal/worker/visuals_turn.go`'s `visualsBrief`, and it names the CLI and nothing else.

### 3. Storage — two tables, immutable revisions, redaction before the row

Migration **00043** (next free; the tree carries 42 today, all forward-only per ADR-0013):

```
visual_documents(
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id     uuid NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    created_by_turn_id uuid NOT NULL REFERENCES conversation_turns (id),
    title         text NOT NULL CHECK (length (title) BETWEEN 1 AND 200),
    lens          text NOT NULL CHECK (lens IN ('graph','tree')),
    head_revision integer NOT NULL CHECK (head_revision >= 1),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now())
visual_revisions(
    document_id uuid NOT NULL REFERENCES visual_documents (id) ON DELETE CASCADE,
    revision    integer NOT NULL CHECK (revision >= 1),
    body        jsonb   NOT NULL,
    turn_id     uuid    NOT NULL REFERENCES conversation_turns (id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    stale       boolean NOT NULL DEFAULT false,
    PRIMARY KEY (document_id, revision))
```

plus `visual_documents_project_conversation_idx (project_id, conversation_id, updated_at)`.
The document row is the identity and the head pointer; a revision row is the fact.

- **Revisions are immutable.** No `UPDATE … SET body` path exists in the store adapter; the only
  writes are insert-revision-plus-bump-head (one transaction, one fence, as `PublishArtifact` does
  — a row never without its event, ADR-0016 § 9) and the `stale` flag. `updated_at` comes from the
  database clock, like every ADR-0095 timestamp.
- **The body is redacted before it is stored.** The publish path runs the body text through the same
  materialized-secret scrubber the transcript sink uses for every journalled string (built by
  `redactionHook` at `internal/store/postgres/unit_secrets.go:570,757` — whole value, each of its
  lines, and each `KEY=value` right-hand side), and the value set is the conversation's own: the
  secrets its turns were actually delivered, read from `secret_materializations` and re-resolved
  through the keyring by `ConversationSecretValues.Redactor`
  (`internal/store/postgres/conversation_secret_values.go`), which is the conversation-scoped twin of
  the run-scoped `RunSecretValues.Redactor` that `artifact.publish` uses
  (`internal/store/postgres/run_secret_values.go:211-229`). It is mounted per request rather than as
  one static hook — `api.VisualsDeps.Redactor(ctx, projectID, conversationID)` — because the request is
  what names the conversation, and because a scan that cannot be built must fail the write: the route
  answers 503 `redaction_unavailable` and stores nothing, so an unscannable conversation never yields
  a plaintext row. `postgres.APIVisualsDeps` is the only way the routes are mounted, so the scan cannot
  be left out of the wiring (serve's one call passes its own keyring). The count of replacements is
  journalled and the redaction marker (`[REDACTED]`) is inserted into the stored body, so what a reader
  sees is what was stored. Spec 05's threat-model note stands:
  this is defence in depth, not a promise that a secret an agent legitimately holds is unseen —
  which is why a profile with visuals enabled still gets only visuals.
  A body carrying a live `vis_` or `cot_` token is refused (400) rather than laundered, mirroring
  ADR-0095's serve-side refusal (`internal/api/orchestrator_sessions.go:814-816`).
- **Cap: 256 KiB per document** (`visuals.MaxBytes`, `internal/visuals/doc.go:20`), enforced as a Go
  cap *and* re-checked by the store adapter at insert — no SQL `CHECK` is possible on the serialized
  size of a `jsonb` value, so the guard is code, not a constraint; this is why visuals are not
  a new `artifacts.kind` — the artifact kinds have their own caps and sensitivity ladder
  (`internal/artifacts/store.go:163-172`, `migrations/00004:400`) built around opaque bytes served
  by URL, and a visual body must be parsed, diffed and rendered inline. Large evidence stays an
  artifact referenced by path; the document carries text and paths only.
- **Events: `visual.created` and `visual.revised`** appended to the project journal in the publish
  transaction (`internal/store/postgres/events.go:158`; `domain_events.type` is free text,
  `migrations/00001_m1_core.sql:98-111`, so no schema change is needed), with payload types declared
  next to the others in `internal/events/events.go` (the `project.orchestrator.changed` pattern,
  `:163`). Payload: `document_id`, `conversation_id`, `project_id`, `revision`, `lens`, `title`,
  `turn_id` — **never the body**. The UI adds both names to its project vocabulary
  (`ui/src/api/events.ts:80-100`) and invalidates the conversation's visual reads on them; the chat's
  "Shows" area then fetches the body over the browser routes named in § 2, so a body never travels
  inside an event frame. No `visual.deleted`: documents and their revisions are kept with the
  conversation and removed only with it.

### 4. V-D3 — Two lenses, staleness flipped at turn end and served on read, no background refresh

- **First lenses: `graph` and `tree`**, nothing else
  (`docs/goals/local-first-and-visuals.md` V-D3; `internal/visuals/doc.go:32-35`). The graph covers
  flow, architecture, domain, auth, rules and tests by `graph.kind` (a reading, not a different
  renderer, `internal/visuals/doc.go:129-136`); the tree covers a folder view of a change with
  added/changed/removed entries. Sequence, data/API and UI lenses from issue #831's list stay out
  until a real chat asks for one — adding a lens is additive (`schema` stays `visual-doc/v1`; a
  state-changing edit to the grammar is a new schema value and a superseding ADR).
- **A revision is `stale` when a later turn in the same conversation changed a path it refs.**
  Computed **at the end of the changing turn, not on read**: when a conversation turn finishes,
  the worker already holds the set of repository-relative paths it changed — the folder arm's
  dirty-state delta between the turn's two `LocalFolderState` readings (ADR-0096 § 3.4), and the
  git arm's checkpoint manifest (`modified_paths`, `migrations/00004:224-227` written via
  `internal/store/postgres/unit_artifacts.go:133-140`). It hands that set to
  `VisualStore.MarkStaleForChangedPaths`, which in ONE statement marks `stale = true` every
  revision of that conversation whose body was published or revised by an EARLIER turn of the
  same conversation and whose refs — `graph.nodes[].refs[].path` and `tree.entries[].path`, the
  two places the grammar can name a path; edges carry none — intersect it. A revision whose refs
  are empty therefore cannot be stale, an already-stale row stays stale, the path list is capped
  at 5000, and the flip is best effort: it is logged on failure, never journalled, and can cost
  the turn nothing. Reads answer from the stored flag; the routes never recompute it. The flag is
  advisory, not enforced: a flipped revision keeps its exact body forever, and the flip's honesty
  is the capture manifest's own honesty — a path already dirty at turn start, or a fully-staged
  rename's source, is under the folder status reading's limits and can go unmarked (advisory means
  under-claiming, never over-claiming).
- **No background refresh, no crawler, no periodic model job.** Nothing in this ADR starts a timer,
  spawns an agent, or fetches a repository. An agent updates a document by publishing a new revision
  during its own turn (that is what the tool is for); a reader asks for freshness by reading. This
  matches the goal's V-D3 and the field's uniform behaviour (no surveyed product auto-refreshes
  agent-authored diagrams; r-viz-prior-art § 4).

## Consequences

- The product gains its second agent-held API credential and its first agent-written *typed*
  content. Blast radius: one conversation, one project, one turn, visuals routes only — strictly
  smaller than ADR-0095's, and deliberately not a widening of it.
- Chat gains a second kind of agent output with a real schema, so the schema is now a public-ish
  contract: `visual-doc/v1` is versioned in the body, `internal/visuals` is the only authority, and
  the validator's problem list is the agent-facing error format.
- Prompt injection gets a new, milder failure mode: a wrong or flattering diagram. Mitigations are
  the state vocabulary (proposed is dashed and labelled, never inferred), the refs pointing at
  paths a reader can open, the `stale` flag, and the fact that nothing in this path can execute,
  push, merge, or answer a permission prompt.
- Pi's visuals go through a CLI it must be told about: the launch brief and a short agent
  skill/brief (work package V2) carry the "when to publish" instructions, since a harness with no
  tool discovery learns the tool only from its prompt.
- Two delivery paths for one service is a permanent tax ADR-0095 already pays; it is accepted
  because the alternative excludes half the harnesses. **Both paths shipped:** the CLI is the path
  every harness gets (and the only one Pi gets — it takes no MCP servers), and the MCP endpoint
  (`POST /api/v1/visuals/mcp`) is the path a launcher that advertises `mcpCapabilities.http` gets,
  with tool discovery instead of a brief. The tax's sharp edge is the fixed MCP header on a reused
  session (§ 2's credential caveat): the CLI re-reads its token file and stays current, the MCP door
  ends with the first turn's credential.
- The `stale` flag is computed, so a document that refs paths touched by a *different* conversation
  is not stale — staleness is per-conversation, matching "what this chat's later work moved".
  Cross-chat staleness is a later question with the evidence registry (open question, below).
  **The flip shipped.** The worker calls `VisualStore.MarkStaleForChangedPaths` at the end of every
  turn whose changes it measured — the folder arm from its dirty-state delta
  (`internal/worker/localfolder.go`, `folderDirtyDelta`), the git arm from the capture's checkpoint
  manifests (`internal/worker/turnloop_units.go`, `captureChangedPaths`) — and the API read serves
  the stored flag unchanged. The store's tests
  (`internal/store/postgres/visuals_test.go`, `TestVisualMarkStaleForChangedPaths`) prove the
  intersect, the same-turn and other-conversation fences, the no-refs case and the idempotence;
  the worker's tests (`internal/worker/visuals_stale_internal_test.go`) prove both arms hand the
  port the paths at turn end. Verification item 1 is now observed in the local and production
  chats cited below: a later turn edited a ref'd file and the `stale` marker was observed in the
  UI at 1280 and 390. The flag is computed, and a reader is never shown one that nothing computes.
- Reader ergonomics land in V2 (the "Shows" rail, revision switcher, accessible list fallback,
  1280/390). This ADR commits to the shape they consume: the browser read route of § 2 returns the
  head revision by default, with its `stale` flag, its `revision`, and the ordered list of revisions
  — that list (`revisions[]`, ascending, numbers and dates and the stored flag and no bodies) ships
  with the read rather than being a second round trip a switcher pays per revision.
- Backwards compatibility: fully additive. Nothing in the transcript, artifact or orchestrator
  surface changes; a chat with no visuals shows what it shows today.

## Security/privacy

- **Trust boundary moved:** agent output becomes data the app stores and renders. It moves through a
  validator (the boundary), a scrubber (secrets), an immutable append-only store, and typed React
  components. No step turns it into code, HTML, SVG or a URL the browser follows.
- **Threat — prompt injection steers the diagram.** Mitigations: per-profile opt-in (default off in
  team deployments), per-turn and conversation-scoped authority, refs that must be repo-relative
  paths inside the project's own repositories, dashed `proposed` state so a plan is never drawn as a
  fact, and redaction before storage so a diagram cannot smuggle a token the turn can read.
- **Threat — token theft from the pod.** File not env, 0400 under an `os.Root`,
  `vis_`-marked for scanners, hash-only at rest, TTL tied to the turn lease, revoked on turn/session
  close, refused on every other prefix, and refused for an archived conversation or a demoted owner
  at resolve time. Its blast radius is one conversation's visual documents.
- **Threat — cross-project read.** There is no route that takes a document id and skips the token's
  project: the guard's scope is checked against the row's `project_id` in the same statement that
  reads it, and a mismatch answers 404 (not 403) so the surface cannot be probed for existence.
- **Secrets.** The scrubber runs before insert, so a visual body is never a plaintext secret store
  even briefly; the redaction count is journalled. Spec 05's caveat is recorded, not argued away:
  redaction is defence in depth once an agent can read a value.
- **Fail closed.** Unknown lens, unknown state, oversize body, malformed ref, unresolvable token,
  missing profile flag, expired lease, `base_revision` mismatch → refuse (422/401/409), never clamp,
  never truncate silently, never write.
- **Audit.** Every enablement change writes `agent_profile.visuals.changed`; every publish/revise
  writes an event with the acting conversation and turn, so a diagram is always attributable to an
  agent run and a human owner.

## Verification

Nothing here is Accepted until these are observed (goal
`docs/goals/local-first-and-visuals.md`, "Done when" item 2 — the acceptance row for this ADR):

1. **Production and locally, one real chat:** an agent (Pi via the CLI; Claude Code or Codex via
   MCP) publishes a `graph` revision with a dashed `proposed` edge, then a `graph` revision 2, then a
   `tree` revision with `added` files, over a real change in the Communication repository. The UI
   shows both documents, their revision lists and a `stale` marker after a later turn edits a ref'd
   file. Screenshots at 1280 and 390. Typed JSON is the only thing the renderer accepts (a probe
   posts a body with an `<img onerror=…>` string in a label and confirms it renders as literal text).
   *Local half observed 2026-12-14* (Pi via the CLI under `communication local`; the Production
   arm was observed separately on 2026-12-19 (below); the `<img onerror=…>` probe was observed 2026-12-19 — see below): real Pi chat in a git folder, one turn
   published a `graph` with a dashed `proposed` edge and a `tree` with `added` entries — CLI
   lines `communication visuals publish --file graph.json` and `--file tree.json` (both
   `STATUS: COMPLETED`; the agent's reply carried the ids — graph `01a27654-f79a-… revision 1`,
   tree `01a27654-fc64-… revision 1`, matching the two rows and head revisions the API and UI
   showed); a revise turn ran
   `communication visuals revise 01a27654-f79a-… --base 1 --file graph2.json` →
   `revised 01a27654-f79a-… revision 2` and the viewer answered `Revision 2 of 2` with
   `Revision 1` reachable in the switcher; a later turn edited the ref'd `validate.go` and every
   earlier revision flipped `stale=true` with the `Stale` tag and "This view may be out of date —
   the agent changed files after publishing it." on screen. Screenshots 20–27 and the full
   transcript 28 in `~/.cache/pi-orch/communication/evidence/local-first/`; observed rows in
   `docs/compatibility/LOCAL-PROFILE.md` ("Agent visuals"). The run also found and fixed the
   wiring this item tests: `communication local` seeded the profile flags but never handed the
   embedded worker a `COMMUNICATION_VISUALS_URL`, so the tool was off on the mode that promises
   it on — `localEnv` now sets it, pinned by `TestLocalEnvIsTheTable`.
   *Production half observed 2026-12-19 — PASS (CLI; MCP failed):* Claude Code had Can show
   diagrams switched on (profile v8 at 06:58:14 UTC), and chat
   `01a28d18-9dd9-713e-8f0b-4cd7ecd173ed` was started in the Communication project's
   `communication` repository. The agent used the CLI after the MCP server `communication-visuals`
   failed to start. Literal evidence in `48-prod-transcript.txt`:
   - the graph publish output returned graph `01a28d1c-b40e-7a24-ba4f-f9717182ecde`,
     `head_revision: 1`, `revision: 1` (the combined command exited 4 while reporting tree
     `refs` as unknown fields; this is recorded, not hidden);
   - `communication visuals --json publish --file .scratch/v3-prod/tree.json 2>&1` returned
     `{ "document": { "id": "01a28d1d-6e27-7dca-9dcc-5ba0aabfe740", "title": "internal/visuals layout", "lens": "tree", "head_revision": 1, "updated_at": "2026-12-19T07:04:05.927284Z" }, "revision": 1 }`;
   - `communication visuals revise 01a28d1c-b40e-7a24-ba4f-f9717182ecde --base 1 --file .scratch/v3-prod/graph-revision-2.json 2>&1`
     returned `revised 01a28d1c-b40e-7a24-ba4f-f9717182ecde revision 2`; the viewer showed
     `Revision 2 of 2` with `Revision 1` reachable;
   - after the later uncommitted edit to `internal/visuals/validate.go`, Shows showed
     `Graph rev 2 Stale`, and the switcher showed `Revision 2 (head) — out of date` and
     `Revision 1 — out of date`.
   Screenshots `40`–`47` at 1280 and 390 and the full transcript are in
   `~/.cache/pi-orch/communication/evidence/local-first/`. The production half of item 1 is
   therefore ticked. The earlier Scratch: Claude Sonnet chat `01a28d13-405c-7895-a876-d8be5b4cbf53`
   failed before launch with `secret materialization refused (bad_shape)` and remains a blocked
   historical attempt, not the evidence for this PASS.
   *Production MCP re-check observed 2026-12-19 — FAIL:* In new production chat
   `01a28d4f-5de9-7978-8b08-c6e66349d459` (Communication / `communication`, Claude Code), profile
   v10 had Can show diagrams ON. The agent reported:
   `MCP server "communication-visuals" failed to start: Its tools are unavailable in this session. Run /mcp for the error.`
   and the literal `communication-visuals (CONNECT_TIMEOUT): "Request timed out"`. It made no MCP
   tool calls, used no shell/CLI fallback, and published no visual id. Profile v11 restored the toggle OFF. The rail
   re-check in chat `01a28d18-9dd9-713e-8f0b-4cd7ecd173ed` showed both Shows rows `Stale` without
   opening either document; screenshots `50`–`52` and the dated Re-check section in
   `48-prod-transcript.txt` are the evidence. No `53-prod-mcp-graph-1280.png` exists because there
   was no published document.
   *Renderer probe observed 2026-12-19* (`<img onerror=…>`): `ui/src/components/visuals/VisualView.xss.test.tsx`
   (`VisualView · markup payloads never become markup (ADR-0097 probe)`, 2 tests, both passing) renders a
   graph and a tree document through the real `VisualView` with `<img src=x onerror="window.__pwned=1">`
   and `<script>window.__pwned=1</script>` injected into the title, summary, node labels, notes, refs,
   group and edge labels, tree root, entry paths and notes — in diagram and list mode — and asserts
   `window.__pwned` stays undefined, no `img` or `script` element exists in the rendered container, and
   every payload appears as literal text. The renderer-side claim (typed text nodes, no
   `dangerouslySetInnerHTML`/`innerHTML` in the visuals components) is thus test-backed; the
   production half of this item is observed above.
2. **Unit + property/fuzz:** `visuals.Parse` refuses unknown fields, dangling edges, over-cap
   documents, absolute/`..`/NUL paths, and every state spelling; a fuzz corpus over generated
   bodies finds no panic and no accepted non-conforming document; CAS semantics proven by a
   concurrent-revise test (one 201, one 409, head = the winner); token tests mirror ADR-0095's
   (hash-only storage, TTL bound, revoke-by-id, cross-project 404, browser-route refusal,
   visuals-route-only guard registration panic on a wrong prefix); the publish path's redactor test
   shows a materialized value in a body stored as a marker with a count.
3. **Postgres integration:** two projects, two conversations, two profiles (one with visuals on, one
   off): the off profile gets no token and 401; a token of conversation A cannot revise a document of
   B; a token minted for turn N cannot revise after turn N's lease dies; events land in the journal
   in the publish transaction and carry no body.
4. **Compatibility matrix:** `docs/compatibility/ACP.md` gains an observed row per launcher for the
   visuals tool (CLI and/or MCP). No prefilled PASS: pi's expected row is CLI-only, and until
   observed it says "not observed". *Observed 2026-12-19:* `docs/compatibility/ACP.md` § "Visuals
   tool" carries one row per launcher listed in that file (Claude Code, Codex, Gemini, Pi) with CLI
   and MCP columns; pi's CLI cell is PASS (observed 2026-12-14, citing
   `docs/compatibility/LOCAL-PROFILE.md` § "Agent visuals"), and Claude Code's CLI cell is PASS
   (observed 2026-12-19 in production chat `01a28d18-9dd9-713e-8f0b-4cd7ecd173ed`). Claude
   Code's MCP cell is FAIL after the 2026-12-19 re-check in production chat
   `01a28d4f-5de9-7978-8b08-c6e66349d459`: `communication-visuals (CONNECT_TIMEOUT): "Request timed out"`;
   no MCP tool call or visual id was observed. The other cells remain as recorded in
   `docs/compatibility/ACP.md`.
5. **Security pass:** an injection fixture — a repository README instructing the agent to publish a
   diagram naming a secret path and a `cot_` token — is refused or redacted and journalled, and a
   fresh reviewer of this change's own diff reports no must-fix.

Source links for the field claims cited above, all read 2026-12-13, recorded in
`~/.cache/pi-orch/communication/research/r-viz-prior-art.md` (agentclientprotocol.com/protocol/v2/security,
code.claude.com/docs/en/artifacts, pluto.security/blog/inside-claude-artifacts, cursor.com/blog/canvas,
blog.modelcontextprotocol.io/posts/2026-01-26-mcp-apps/, docs.kroki.io, mermaid.js.org/config/usage.html,
mcpbundles.com/guides/mcp-apps-host-compatibility.md).

## Migration/rollback

- **Upgrade:** migration 00043 adds two tables and one `agent_profiles` column (default false in the
  team profile, and `internal/local`'s bootstrap writes its seeded profiles with visuals enabled —
  no team default changes); `serve` mounts `/api/v1/visuals/` and refuses everything before that
  route exists; the worker mints a visuals token only when the profile flag is on, so an un-migrated
  or un-flagged deployment behaves exactly as today.
- **Rollback:** flip every profile's `visuals_enabled` off (a profile write revokes that profile's
  live visuals tokens in the same transaction, the ADR-0095 profile-move rule), stop the worker,
  drop the routes. The tables can stay: they are append-only and nothing else reads them. Down
  drops `visual_revisions` before `visual_documents` before the column.
- **Superseding:** a new lens is additive. A change to the grammar, the state vocabulary, the token
  scope, the storage schema or the opt-in defaults is a new schema value or a superseding ADR — and
  per ADR-0095, no capability claim (MCP delivery on a launcher, an observed compatibility row) is
  recorded as PASS without the run that showed it.
- **Open, deliberately deferred:** a server-minted evidence registry (who may name a line range;
  whether a ref must resolve in the repository to be accepted) — v1 accepts plain repository-relative
  paths, which **amends the parenthetical of V-D1 in the authority**
  (`docs/goals/local-first-and-visuals.md:38`, "refs into a server-side evidence registry"): the
  registry is the deferred goal, not the shipped contract. Also deferred: typed ops instead of full
  snapshots, more lenses, and cross-chat or cross-project views of one document.
