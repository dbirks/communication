# ADR-0091 — A chat gets its own git clone, so ordinary git works

- **Date:** 2026-12-07
- **Status:** Accepted (owner: "I just want the agents to be able to run that command line", 2026-12-07)
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0010 D5 (clone mode), ADR-0017 D1/D4 (run ref persists; commit axis), ADR-0045 (agent-held
  GitHub token), ADR-0053 (pinned base)

## Context

A chat's checkout is a linked worktree of the project's shared bare mirror
(`internal/workspace/git/workspace.go:472-556`). The worktree's index, HEAD and refs live inside the mirror, which
the sandbox grants read-only unless the profile's `commit_granted` is set (`plan.go:295-306`). Nothing sets that
column (migration 00004:458, no API or UI writer). In production on 2026-12-07 a Claude Code chat could edit files
but `git add` failed with `index.lock: Permission denied`. With `commit_granted`, `checkout -b`, `stash`, `tag`,
`rebase`, `fetch` and `push -u` would still fail, because each writes a mirror path outside the four grants
(research: `~/.cache/pi-orch/communication/research/gitflow.md` §1).

## Decision

1. **Every conversation (chat) unit prepares in clone mode**, whatever the profile's `workspace_mode`. Runs keep the
   profile's mode (worktree by default).
2. The clone is `git clone --shared <mirror> <checkout>`: the clone's own `.git` holds its index, refs, config and
   new objects; existing history is read through `objects/info/alternates` from the mirror, which stays read-only to
   the agent. No hardlinks: a hardlinked object file shares its inode with the mirror and a write through the clone
   path would change the mirror's copy.
3. After cloning, `origin` is set to the repository's GitHub URL (`spec.GitURL`) so `fetch`, `push` and `gh pr create`
   behave as in a terminal. Push credentials stay as ADR-0045 delivers them (env-only `GH_TOKEN`, credential helper);
   egress stays the worker's allowlist.
4. The commit axis grants on the mirror are not added for a clone-mode checkout: everything git writes is inside the
   checkout grant. The read-only mirror grant stays (alternates).
5. **Cleanup parks the run ref in the mirror** before removing the clone
   (`git --git-dir=<mirror> fetch <checkout> +refs/heads/<runRef>:refs/heads/<runRef>`), so the next turn resumes the
   chat's branch (ADR-0017 D1). The fetch runs as the worker, outside the sandbox. Other local branches the agent made
   are not parked; work meant to survive is pushed or committed on the chat branch.
6. Exclusions (APM trees, secret files) are written to the clone's own `.git/info/exclude`.
7. **The worker never runs git with the clone's own git dir after the agent has run.** The agent controls
   `<checkout>/.git/config`, so `core.fsmonitor`, `filter.<x>.clean`, hooks or `diff.external` there would execute
   in the worker, outside the sandbox. Worker-side reads of a standalone clone go through the mirror: park the run
   ref first (`git --git-dir=<mirror> fetch <checkout> …` runs `upload-pack` in the clone, which git documents as
   safe on untrusted repositories), after checking that the clone's `objects/info/alternates` names only the
   mirror's object store; then read HEAD as the mirror's parked ref, and compute status/diff with
   `git --git-dir=<mirror> --work-tree=<checkout>` and a worker-owned temporary index (filter and fsmonitor settings
   then come from the mirror's config, which defines none). Exclusions are written to both the mirror's and the
   clone's `info/exclude`. An existing clone found at prepare (a retry after a crash) is parked, removed and
   re-cloned rather than read.
8. The mirror must not prune objects a parked run ref or a live clone needs: mirror maintenance never runs
   `gc --prune=now`; parked refs keep the history reachable.

## Consequences

- Agents in chats can use git and gh as in a terminal; `commit_granted` keeps its meaning only for runs.
- A chat can now commit without a per-profile grant. That is the owner's intent: the chat branch is the agent's
  own, and nothing reaches GitHub without a token the owner granted.
- An agent can rewrite its own clone's `.git` (including alternates); the damage stays inside its checkout.

## Verification

- Unit: clone-mode prepare sets origin to the GitHub URL and has an alternates file; checkout -b, stash, tag and
  commit succeed in the clone; park-then-reprepare resumes the run branch with the earlier commit; exclusions are in
  the clone's info/exclude; Plan adds no mirror write grants for a clone.
- Production: a Claude Code chat runs `git checkout -b`, commits, `git push -u origin <branch>` and `gh pr create
  --draft` against `dbirks/communication`.
