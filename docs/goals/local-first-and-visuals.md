# Goal: try Communication locally, and let agents show their work

Status: plan of record for the next `/goal` · written 2026-12-13 by the orchestrator from eleven pi research
reports (`~/.cache/pi-orch/communication/research/r-*.md`).

**Authority.** This document and the owner's own words are the brief. `Communication-handoff-v2.md`, issues
#831 and #832 and the research reports are **inputs, not authority**: use them where they help, verify every
claim against the code before relying on it, and ignore what this document does not adopt. The numbered spec,
accepted ADRs and `AGENTS.md` still bind; any change to them goes through an ADR.

## What the owner wants

1. **Try it locally in one command.** `communication local [folder ...]` starts everything in one process,
   opens a small web UI on loopback, finds the coding-agent harnesses already installed, lets you add your
   folders and chat with an agent in them. No Docker, no Postgres to install or administer, no sandbox
   required, no account. It is how people first meet the product; the team deployment (serve + worker +
   Postgres + Helm + nono) stays the full product and must keep working unchanged.
2. **Agents show, not just tell.** An agent can publish typed visual documents of the app and of its own work —
   a flow or architecture graph, business rules, auth flow, a domain map, the test layout, an animated folder
   tree of what it added — that accumulate in the chat, update as work goes on and mark what is proposed
   (dashed) versus existing.
3. **Try a factory workflow.** Run a workflow on a sample input and inspect each step, to judge whether it is
   worth setting up for real.

Out of scope now: publishing an npm/uvx/brew package (the owner said no), Windows, code signing, SQLite,
background crawling or periodic model jobs, cross-installation workflow export, external Claude Code session
discovery, delegated review.

## Decisions (made; reversible by ADR)

| Id | Decision | Why |
|---|---|---|
| L-D1 | Local state lives in an **embedded PostgreSQL 18 managed by the binary** (`fergusstrange/embedded-postgres/v2`, MIT — flag the dependency), loopback, generated credentials in the data dir, behind the existing `postgres.Open` seam. No second store. | 475 store methods / 64 tables / 2,201 PG-only sites make a SQLite port a permanent second source of truth. Measured: cold first start 15.2 s (download+initdb), warm restart 0.21 s, ~124 MB cache. The user never installs or sees Postgres. SQLite stays a later, separate ADR. |
| L-D2 | Local execution runs agents **as the OS user** by explicit per-folder opt-in ("Runs as your OS user", shown where the folder is chosen and on the chat). nono is used when present and verified; never required locally. A new local-only execution policy, rejected by the team server, team profile writes, shared workers and workflow import. Record the real enforcement. | Pi has no ask mode (`launchers.go` AskModeID ""), and `autonomous_within_sandbox` refuses below `required` (`turnloop.go`), so today a local Pi turn is impossible. Never relabel the existing sandbox mode. |
| L-D3 | Local folders are bound **in place** (git or plain folder), a local-only exception to ADR-0091. Never commit, push, stash, reset or clean the user's checkout; record HEAD and dirty state at start. Team keeps clones. | "Jump into your repos." |
| L-D4 | Local auth: a one-use launch secret exchanged for an HttpOnly session; loopback bind only; Host/Origin/CSRF checks on writes; a stable local principal who owns a local project. Previews disabled locally at first. No OIDC needed; OIDC defaults unchanged elsewhere. | No account, no unauthenticated privileged API. |
| L-D5 | Agent discovery is free: find the CLI (PATH plus a fixed list of known locations), `--version` with a timeout, ACP `initialize` handshake with a timeout, and a separate sign-in check that never makes a model call. States: not installed / found / ACP ok / ACP failed / signed in / not signed in / unknown. Start with Claude Code, Codex, Pi; add Gemini CLI and OpenCode if their probes are observed. | Today discovery is `LookPath` only and `doctor --acp` makes two paid turns. |
| V-D1 | Visuals are **typed JSON documents** (`visual-doc/v1`: lens, stable node/edge ids, `state ∈ existing/added/changed/removed/proposed`, refs into a server-side evidence registry), validated server-side and drawn by app-owned React components (`@xyflow/react` + dagre already in the tree). Agent-authored HTML, SVG or Mermaid never renders in the app origin. | Safe by construction; interactive; matches the app's no-HTML markdown rule. |
| V-D2 | Agents publish through a `visuals` tool on the ADR-0095 pattern: `communication visuals ...` CLI (works for Pi) and MCP tools for launchers with HTTP MCP, with a per-turn token scoped to the conversation, compare-and-swap on `base_revision`, immutable revisions. Storage: `visual_documents` + `visual_revisions` (new migration, ADR). | Reuses the orchestrator's proven channel. |
| V-D3 | First lenses: **graph** (flow / architecture / domain / auth — nodes, edges, groups, dashed proposed edges) and **tree** (folder structure with added/changed/removed files and a short, reduced-motion-aware reveal animation). More lenses later. Refresh is on demand or by the agent during a turn; no background refresh. | Owner's examples; smallest useful set. |
| F-D1 | `communication pipeline try <workflow.yaml> --inputs <json> [--stub node=file]` runs the real compiler and runtime on the in-memory store with worker kinds stubbed, prints a step trace, and labels the run TRIAL. Move the test-only harness driver into shipped code. A UI step-through comes later. | Smallest honest "try a workflow"; no fake success. |

## Work packages (in order; each ends with evidence)

1. **S0 — Manage scroll fix** (in flight): land it; CI, Acceptance and production; 1280/390 check.
2. **A1 — a new project lands on its Home**, not Manage (`ui/src/pages/manage/Projects.tsx` create callback →
   `routes.scopeHome`); emulator journey extended.
3. **L1 — `communication local`**: ADR-0096 (local profile: L-D1..L-D4); data dir (`--data-dir`, platform
   user dirs, restrictive perms, single-instance lock); embedded PG start/stop/orphan cleanup; migrations before
   readiness; in-process serve+worker composition with loopback, local auth, `--port`, `--no-open`; clean
   shutdown of children. Proof on Linux with a fresh HOME and no Postgres/Docker/nono installed; darwin/arm64
   must compile.
4. **L2 — local execution policy and in-place folders** (L-D2, L-D3): ADR; add folders by CLI path and by a
   path field in the paired local UI (never upload contents); Pi completes a real turn that edits a file in a
   disposable folder; restart, history, follow-up; kill mid-turn recovers without replaying a tool call.
5. **L3 — agent discovery** (L-D5) in `doctor` and a local first-run screen; observed rows in
   `docs/compatibility/ACP.md` only.
6. **V1 — visuals backend**: ADR; schema + validator (+ fuzz), migration, API, events
   (`visual.created/revised`), CLI and MCP tools, per-turn scoping, redaction before storage.
7. **V2 — visuals UI**: a "Shows" area in the chat (beside artifacts) with graph and tree renderers, revision
   switcher, stale marker, accessible list fallback, 1280 and 390; a short agent brief/skill telling agents
   when and how to publish.
8. **V3 — proof**: in production (Communication project) a Claude Code or Pi session publishes and then revises a
   graph and a tree of a real change; the same locally.
9. **F1 — `pipeline try`** with a sample workflow and recorded trace.

## How to work

- Use the pi-orch skill. Orchestrate only: pi workers do research, code and tests; keep 8–10 busy across
  qwen3-8-flash-next and qwen4-35b-a3b (fall back to qwen3 when qwen4 is down); one file or item per brief;
  another pi worker reviews each diff before the orchestrator reviews and commits. Workers web-search when
  current facts matter; the orchestrator hands its own web searches to a worker.
- Back off if Pennyroyal queues or the box runs low on memory; no big-session worker during Acceptance; heavy
  suites run on Actions.
- Rules: no secrets in code or logs; GitOps with SOPS for home-k8s; production writes only in the Communication
  project; ADR-0087..0090, SKILL.md and TODO.md stay uncommitted; `set -o pipefail` and clean `gofmt -l` before
  each commit; stage explicit paths; push `git push origin main`; flag new dependencies.
- Keep a "Local-first and visuals" section in TODO.md current with evidence, and a plan page at
  spruce-goose `/plan/local-first.html`.

## Done when

1. On Linux with a fresh HOME and no Docker, Postgres or nono installed, `communication local <dir1> <dir2>`
   from a release-built binary starts, opens the paired browser UI on loopback, lists discovered agents with
   truthful states, and a Pi chat in `<dir1>` (marked "Runs as your OS user") edits a file in place; restart
   keeps the history; Ctrl-C leaves no child or Postgres process behind. darwin/arm64 builds.
2. In production and locally, an agent in a real chat publishes and revises a graph lens (with a dashed
   proposed edge) and a tree lens (with added files) through the visuals tool; the UI shows both, their
   revisions and staleness, from typed JSON only.
3. `communication pipeline try` runs a sample workflow and prints its step trace, labelled TRIAL.
4. A new project lands on its Home; the Manage scroll fix is live.
5. Screenshots at 1280 and 390 in `~/.cache/pi-orch/communication/evidence/local-first/`; observed
   compatibility rows only; a fresh reviewer finds no unresolved issues; CI and Acceptance are green on the
   final SHA, and production runs it.
