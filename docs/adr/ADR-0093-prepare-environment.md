# ADR-0093 — Prepare the repository's declared environment before the agent starts

- **Date:** 2026-12-08
- **Status:** Accepted (owner goal "Dogfood", 2026-12-08)
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0092 (chat pods), ADR-0091 (chat clone), ADR-0035 (egress), ADR-0017 (grants), ADR-0018 (secret
  materialization). Research: `~/.cache/pi-orch/communication/research/{handson,compare,security,multi,asdf,
  nixsandbox,tests,ux}.md`.

## Context
Agents cannot build or test most repositories: the worker image has Node, git and gh but no Go, pnpm or system
libraries. Repositories already declare their toolchains in one of five common files. Every one of the tools that
reads them can run repository code (hooks, plugin scripts, Nix evaluation), so where that runs decides the risk.

## Decision
1. **Kinds and precedence** (first match in the chat's cwd repository wins; other matches are noted, not refused):
   `mise.toml` → mise; `.tool-versions` → mise (no asdf binary; asdf plugins only through mise's pinned `asdf:`
   backend, which safe mode refuses unless the repository override allows it); `devbox.json` → devbox; `devenv.nix` →
   devenv; `flake.nix` with `devShells` → `nix develop`; none → base image. A repository override (auto, one kind, or
   none) is stored on the repository and shown on the repository page.
2. **Where it runs.** Inside the chat's sandbox (nono, and the chat pod under ADR-0092), as uid 10001, **before**
   secrets are materialized and before the agent starts. Grants: read-write on the chat directory, the kind's cache and
   a private temp dir; network: the setup egress allowlist (the kind's download hosts). No secret, token or harness
   credential is present. Repository hooks therefore run with no more power than the agent itself.
3. **Normalized result** (journaled as `environment.prepared`, and `environment.failed` with the reason): kind,
   source file, tool versions, PATH entries, env vars, read-only directories for the agent, writable caches, egress
   hosts the agent needs, duration, and cold or cached. The agent's launch uses PATH and env from it and gets the
   read-only directories as grants.
4. **mise:** a pinned mise binary in the image; `MISE_SAFE=1`, paranoid mode, no trust prompts; `mise install`, then
   `mise env --json`. Data and cache on the node toolchain volume.
5. **Nix (flake, devbox, devenv):** single-user Nix, **one store per node** at `/nix` on a node-local volume shared by
   the worker and every chat pod on that node; one uid (10001); **no nix-daemon**; `sandbox = false`,
   `sandbox-fallback = false`; substituters pinned to cache.nixos.org (and an internal cache later) with
   `require-sigs = true`; substitute first, build only as a fallback. Environment via `nix print-dev-env --json`,
   `devbox shellenv`, `devenv shell -- printenv`. The agent gets `/nix/store` read-only and never runs nix itself.
   One GC root per chat (`/nix/var/nix/gcroots/per-user/10001/<chat>`); garbage collection is one serialized
   node-level job that removes roots of chats archived or idle for 7 days.
6. **UI.** While preparing, the chat shows a "Preparing environment" card (kind, file, versions as they resolve, cold
   or cached, log tail); a cached preparation under a second shows nothing; afterwards one line names the environment
   and versions; a failure names the file and error with Retry and "Continue without".

## Consequences
- Agents can build and test real projects; first use of a project costs 30 s – 3 min, later chats seconds.
- The image grows by Nix, mise, devbox and devenv; the node needs a toolchain volume and periodic GC.

## Verification
Unit (detection, precedence, parsing each tool's output); integration with real installs per kind; a malicious
fixture per kind whose hooks try to read a secret and reach a blocked host and fail; a nightly job installing all five
kinds; production chats printing versions per kind; `docs/compatibility/TOOLCHAINS.md` with observed rows only.

## Implementation notes (2026-12-08)
- **Agent egress from the result.** Point 3's "egress hosts the agent needs" are not read from the preparation's
  output: that output comes from repository-influenced code. `environment.Sanitize` derives them from a fixed,
  worker-owned table keyed by the tool names that resolved (`go` → proxy.golang.org, sum.golang.org; `node`,
  `nodejs*`, `pnpm`, `npm`, `bun` → registry.npmjs.org; python, rust and ruby registries likewise), and the chat
  unit's agent-turn profile adds them to its allowlist. An open network stays open and an egress-denied kind stays
  denied. The most a lying preparation can do is add one of those public registries to its own chat. Production
  chat 01a25616 needed this: `go test` got "host proxy.golang.org:443 is not in the allowlist" and pnpm could not
  reach registry.npmjs.org.
- **Live log tail while preparing (2026-12-09).** Point 6's card "log tail" is live: the worker samples the
  preparation's stderr every 3 s and, when it moved, repeats `conversation.environment.preparing` with an optional
  `log_tail` (last 8 lines, redacted like every journal text). Additive and optional, so no new event type and no
  reader breaks: the fold already updates one item per turn in place. A cold Nix preparation of a minute writes
  about twenty such rows; a cached hit writes none.
