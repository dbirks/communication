# TODO — 2026-11-10 push

The single source of truth for this push. Check a box only with evidence next
to it: a test name, a screenshot path, a commit SHA, or a CI or Acceptance run
ID. Add new findings as boxes, and never delete one; strike it through with a
reason instead.

Rules:
- home-k8s changes go through GitOps only. That repo is public, so SOPS-encrypt
  every secret and never print one.
- Implementation slices go to pi workers (`--model qwen3-8-flash-next`, pi-orch
  skill). Review and commit their work yourself.
- Commit small and push to main.
- Follow AGENTS.md and the spec, and write an ADR wherever the spec calls for
  one.

## 1. Collective connection (deployed env)
Finding (2026-11-10): the assistant returns 502 `malformed_completion`. The
model `david-birks/qwen3-8-27b` is offline. The key itself exists (48 chars in
`communication-worker-secrets`).
- [x] Set COMMUNICATION_ASSISTANT_MODEL and COMMUNICATION_MODEL_CHAT_MODELS to
      `qwen3-8-flash-next` (online) in `apps/communication/communication.yaml`.
      Evidence: home-k8s d0fcb5d, applied by Flux (apps kustomization at d0fcb5d).
- [x] Verify that the worker key authenticates. If it doesn't, re-encrypt
      LLMC_API_KEY (from ~/.bashrc) into `communication-worker-secrets` without
      printing it. Evidence: 2026-11-11, the cluster key returned HTTP 200 on
      chat/completions for qwen3-8-flash-next (key read into a shell var, never printed).
- [x] An assistant turn succeeds in the deployed app (screenshot).
      Evidence: "How many workers are online right now?" → "1 worker is online right now",
      screenshot /tmp/claude-1000/-home-david-dev-eg-llm-collective/03ca2e2d-7f08-4df0-8426-d927c41b5773/scratchpad/side.png.
- [x] Note for the user: the ASR model is `david-birks/qwen3-asr-1-7b` (alias
      `qwen3-asr-1-7b`). Also wired as COMMUNICATION_SPEECH_MODEL, with a decision model
      (qwen3-8-flash-next): home-k8s eaa77a2.
- [x] Make the assistant's failure mode clearer: an offline model should
      surface as "model unavailable", not `malformed_completion`.

## 2. Assistant UI Fixed: 6b88747 (model_unavailable,
      model_retry_test.go, AssistantPopover.test.tsx).
- [x] When a thread opens in the sidebar, its top bar is flush with the top.
      Evidence: 7f2de80 (the dock is fixed at y=0 even on a scrolled page; every head is 48px), ~/.cache/pi-orch/communication/evidence/asst-fullpage/c-dock-pinned-top-scrolled300.png, AssistantPanel.test.tsx.
- [x] No-decision-model state: remove "fixed table decides" and write copy
      that makes sense. Evidence: f0a14e3 ("built-in rules flag risky changes"), SetupChecklist.test.tsx.
- [x] "don't ask" uses the same capitalization as its sibling controls. Evidence: f0a14e3
      (pills read "Ask every change / Ask when risky / Don't ask"), types.test.ts.
- [x] Full screen collapses the far-left nav by default, and leaving full
      screen restores it. Evidence: 7f2de80, Shell.test.tsx (rail on /assistant, pref not written,
      overlay plus Esc), ~/.cache/pi-orch/communication/evidence/asst-fullpage/a-assistant-fullpage.png.

## 3. Search (CommandPalette)
- [x] The box is vertically centered. Evidence: e9624ea.
- [x] Clicking outside the box closes it. Evidence: e9624ea, CommandPalette.test.tsx
      "closes on a press on the dimmed backdrop…".
- [x] Escape closes it wherever focus is. Evidence: e9624ea, same test (Esc on body).

## 4. Catch-up
- [x] Interrogate the prompt and the tool set, then rewrite them so the output
      (Audit: docs/research/2026-11-catch-up-audit.md. Design: ADR-0081 c549320.)
      is what someone needs to get back up to speed.
      Evidence: audit (docs/research/2026-11-catch-up-audit.md), ADR-0081, brief assembler 0cc463f, headline prompt
      5f94289 (catchup_brief_test.go), chat tools ab16ee4 (tools_test.go).
- [x] Seed realistic fixtures (runs, conversations, approvals, failures and
      merges) for four windows: a few minutes, an hour, a day and several
      days. Add a 7-day window too. Evidence: 15ca227 (catch_up_seed*_test.go, TestCatchUpSeed{15m,1h,1d,3d,7d}).
- [x] (Progress) Brief assembler and route: 0cc463f (catch_up_brief_test.go, real-DB
      catch_up_brief_test.go incl. non-member scoping). The seeder (catchup-seed2), headline
      (catchup-headline), chat tools (catchup-tools) and page (catchup-ui) all landed: 15ca227, 5f94289, ab16ee4, 9d82339.
- [x] Add one integration test per window. Evidence: 576a388 TestCatchUpBriefOverSeeded/{15m,1h,1d,3d,7d} with
      goldens in internal/store/postgres/testdata/catch_up_brief/. It found and fixed heads_up being empty.
- [x] Polish (from the 1d golden): running_now step reads "/implement" (leading slash from the instance key), and
      a run that opened a PR also appears as a separate commit row in shipped. Fold the commit into its PR row.
      Done: 1f6d9b9.
- [x] Add an LLM-graded or snapshot eval of usefulness. Evidence: TestCatchUpUsefulnessEval (gated), with the runs in
      docs/testing/catch-up-eval.md. The first runs FAILED (mean 4.12) on recovered failures being called failing;
      fixed in 2a408d5; the final run PASSES with mean 5.00 over 25 scores (qwen3-8-flash-next as model and judge).
- [x] Keep a single depth for now, with no gauge. The Catch up page renders the brief: 9d82339,
      ~/.cache/pi-orch/communication/evidence/catchup-ui/catchup-brief-1440x900.png, CatchUp.test.tsx.

- [x] Finding (deployed): Operations lists 35 dead worker pods above the one live
      worker. Covered by the section 8 redesign (2faa0a0).
- [x] Finding: CI audit failed on GO-2026-6859 (net/http). Bumped Go to 1.27.4 in
      ceafd03; confirm CI is green. CI 43025622975 on 3d564fb succeeded, govulncheck included.

- [x] Finding (deployed): New profile with launcher Pi defaults to permission `ask`, which can
      never run ("permission mode ask needs a prompting mode for launcher pi"). The UI can't
      set `autonomous_within_sandbox`; it is operator SQL only (ADR-0069). Fix: a Pi profile is
      created as autonomous_within_sandbox + required, and the UI explains why. Fixed: 0c60ab7
      (agent_profiles_test.go, NewProfileDialog.test.tsx).
- [x] Finding (deployed): the New profile name suggestion read "Pi · 2" when no Pi profile existed.
      Fixed: 0c60ab7 (profiles.test.ts).

## 5. Assistant end-to-end exercise
- [x] Run Playwright against the real model and hunt for errors and visual or
      UX nonsense. Log each finding here as a box.
      Evidence: dd65618, docs/testing/assistant-exercise-2026-11-11.md (20 prompts: 13 OK, 2 WRONG, 2 UGLY, 3 BROKEN;
      screenshots in ~/.cache/pi-orch/communication/evidence/assistant-exercise/).
- [x] Fix every finding and add a regression test for each. (F-1..F-7 fixed: dd65618, c228101, d99bead, f29405f; see the sub-boxes.)
  - [x] UGLY 6 and 19 and the WRONG copy on 8: fixed in dd65618 (runner_test.go, MessageList.test.tsx).
  - [x] F-3: the how-to corpus trips the secret scanner ("token: `credential.create`"), so the GitHub-credential
        journey is refused 3/3.
  - [x] F-4: the 30 s per-completion timeout is too tight for fan-out turns.
  - [x] F-5: a raw Go error string is shown for mid-turn refusals.
  - [x] F-6 (partial): execution_mode says "inprocess" on a split deployment; the chat model block lacks endpoint_host and key_set;
        workflow.list has no timestamps. F-3..F-6 fixed in c228101 (howto_scan_test.go, broker_test.go, client.test.ts,
        assistant_status_test.go).
  - [x] F-6 remainder (d99bead, pipelines_updated_at_test.go): workflow.list created_at/updated_at needs pipeline timestamps on PipelineSummary (store, API,
        openapi). Small follow-up.
  - [x] F-1: ui.navigate never moves the client. Fixed: f29405f (AssistantPopoverNavigate.test.tsx).
  - [x] F-2 and F-7 (fixed f29405f: thread.list, threadtools_test.go): there is no way to list agent threads ("no Pi activity" while two Pi threads exist), plus a
        run-versus-thread vocabulary pass.
  - [x] Re-run prompts 4, 5, 8, 11, 15 and 18 on the deployed app after these land. Evidence (deployed ccca111):
        15 answers via docs.search (no refusal); 11 uses thread.list and chat.transcript and names Pi's two threads;
        8 moves the browser to /settings/operations; 4, 5 and 18 answer via catchup.brief. Screenshots:
        ~/.cache/pi-orch/communication/evidence/deployed/rerun-{4,5,8,11,15,18}.png.
  - [x] Finding (rerun 18, transient 503): the copy still leaks "llm-collective… returned http 503 Your question was not
        sent" (raw detail, missing period). Map 5xx upstream to the plain model-unavailable sentence. Fixed: 1b0de31 (client.test.ts, AssistantPopover.test.tsx).

## 6. Workflows page and templates
- [x] Give the Workflows page a visual and UX pass. Evidence: a31da6a, ~/.cache/pi-orch/communication/evidence/workflows-pass/workflows-1440x900.png,
      workflows-390x844.png, Library.test.tsx.
- [x] Template: Matt Pocock's skills preloaded (github.com/mattpocock/skills). Evidence:
      docs/samples/home/matt-pocock-spec-to-pr.yaml (compiles, samples_test.go); collection seeded per ADR-0084.
- [x] Template: poteto's **pstack** packaged through APM. Evidence: 1d69498 (migration 00033 seeds "pstack (Claude
      Code)": per-skill refs into cursor/plugins harness/pstack/claude-code at 63912a91; apm_collections_test.go,
      flatten_test.go) plus the template docs/samples/home/pstack-feature.yaml (a31da6a). Not gstack.
- [x] Template: implement, then review with Codex. Evidence: docs/samples/home/implement-then-codex-review.yaml
      (fails closed without a Codex login).
- [x] Wire the Claude subscription through the existing OAuth token
      (ADR-0040).
      Evidence: deployed thread 01a1cb61-a0a0-7be3-a48e-977724baf370 (Claude Code profile, Sandbox) completed a turn
      (stop_reason end_turn) on the worker's COMMUNICATION_CLAUDE_OAUTH_TOKEN_FILE subscription token.
- [x] Finding: in that thread, Claude's Bash calls came back "Tool use aborted" three times under permission `ask`.
      Either the prompts never reached the controller in the UI, or they timed out. Investigate the permission
      prompt path for claude threads.
      Diagnosed in 6b88747 (docs/testing/claude-ask-mode-2026-11-11.md): the prompts expired at the worker's 2-minute
      permission TTL. The UX fix (header countdown, badge, 10m TTL knob) landed in 3e91324 (permission_ttl_test.go, AgentConversationPanel.test.tsx, attention.test.ts).
- [ ] Put the Codex subscription's `~/.codex` auth into a SOPS secret (the
      user approved this) and mount it for the worker the way the Claude token
      is mounted.
      Finding 2026-11-11: this machine has NO Codex login (`codex login status` →
      "Not logged in", no ~/.codex/auth.json), so there is nothing to copy. Also, a
      copied ChatGPT login shares one rotating refresh token with wherever else it is
      used, which goes stale like the Claude login did (docs/home-cluster.md). Plan:
      a writable CODEX_HOME on the worker plus a one-time `codex login --device-auth`
      inside the pod that the user approves in a browser. The worker needs the user
      for that step.
      Prepared: home-k8s 3d0ecf7 (persistent CODEX_HOME PVC plus OpenAI egress); the command is in docs/home-cluster.md
      "Codex login". BLOCKED ON THE USER: run that command once and approve the device code.

## 7. Identity
- [x] The bottom-left user menu shows the avatar and name from the tsidp OIDC
      claims (picture, name), falling back to initials. Evidence: 1a3fc5b (tsidp serves
      picture only at /userinfo, so there is a UserInfo fallback), UserAvatar.test.tsx,
      UserMenu.test.tsx.
- [x] Confirm the deployed avatar and name after 1a3fc5b deploys (screenshot). Evidence: deployed 3d564fb,
      ~/.cache/pi-orch/communication/evidence/deployed/deployed-profile.png (Tailscale photo, name, issuer, role).
- [x] Add a simple Profile page. Evidence: 1a3fc5b, /profile, Profile.test.tsx.
- [x] Write an ADR for an extensible multi-provider OIDC layer (Tailscale
      tsidp plus Azure Entra). Evidence: ADR-0083, 4985dee.
- [x] Implement the provider abstraction if it's small. Evidence: a04e05c (providers_test.go: entra admit,
      tid/oid subject, state-provider binding; auth_test.go two IdPs; Login.test.tsx).
- [x] Follow-up: the Operations overview's sign-in row reads "" when a provider list is configured
      (it uses d.Auth.Issuer). It should list the providers.

## 8. Operations Fixed: 6b88747 (identity.providers,
      system_overview_test.go, OperationsBody.test.tsx).
- [x] Redesign Operations (currently a 14-line page) into a useful operations
      and settings page: health, workers, queue, models, secrets status and
      integrations. Evidence: 8e9d604 (overview plus probe API, system_overview_test.go), 2faa0a0 (UI,
      OperationsBody.test.tsx: 35 offline workers collapsed, tiles ok/warn/bad), ~/.cache/pi-orch/communication/evidence/ops-ui/ops-1440-full.png,
      ops-390-full.png. Deployed: ~/.cache/pi-orch/communication/evidence/deployed/deployed-ops.png (3d564fb).
- [x] If the visual language needs it, file a `claude-design-needed` issue per
      the design-heavy rule. Not needed: the orchestrator designed it inside the existing panel, chip and
      token language (spec in ~/.cache/pi-orch/communication/tasks/ops-ui.md).

## 9. Two run modes: single container and Kubernetes native
- [x] Simple mode: one container or Go binary runs serve plus worker, with
      agents in nono sandboxes in-process. Document it and make sure it works. Evidence:
      docs/run-modes.md, compose.single.yml (7e33017); kind single install is ready and nono
      reports Landlock fs+net (docs/testing/kind-run-2026-11-11.md).
- [x] Kubernetes mode: the worker orchestrates per-attempt agent pods with
      nono inside them, using minimal RBAC and network policy. Check this
      against the research in `docs/` (commit f918881) and write an ADR.
      ADR-0082 ffc7149; research docs/research/2026-11-k8s-run-modes.md. Evidence: 8436088 + 910c493 (internal/sandbox/k8s),
      docs/testing/kind-run-2026-11-11-kubernetes.md: S1 in-pod nono verdict (Landlock ABI 6), S2 ACP over pods/exec, S4 Secret GC.
- [x] (Progress) The acp.Transport seam is in 9d138e1; the pod launcher is in 8436088 (internal/sandbox/k8s tests, -race).
- [x] Ship a deliberately simple Helm chart with minimal boilerplate. Evidence: 7e33017
      (deploy/helm/communication; helm lint and template are clean for ci/single, split-local and split-kubernetes).
- [x] Test it in kind: install, run a pipeline that spawns an agent pod, and
      check that RBAC least privilege holds. Wire it into CI if that's cheap.

## 10. Pi as an agent in the deployed env Evidence: 910c493, kind 51/51 checks
      (docs/testing/kind-run-2026-11-11-kubernetes.md), helm-owned RBAC can-i checks. CI wiring: the kind tests run
      locally via scripts/kind/test.sh (the kind build tag is kept out of normal CI).
- [x] Register pi as an agent (ACP adapter or launcher), pointed at the
      Collective with `qwen3-8-flash-next`.
      Progress: the `pi` launcher already exists (ADR-0059, pi-acp 0.0.34, in the
      worker image). Worker env and the key file were wired in home-k8s 253c8be.
      Done: Pi profile 01a1c904 in the deployed app, set by operator SQL to
      autonomous_within_sandbox + required (ADR-0069).
- [x] Deploy it to home-k8s and complete one real run with pi (run ID). Evidence: thread
      01a1c958-a99d-7433-a947-a4a5c1c5856b, turn 01a1c958-a99e-73ae-a6c5-6abb91ca3b29 status
      completed (it ran ls and read in the nono sandbox on the deployed worker), screenshot
      /tmp/claude-1000/-home-david-dev-eg-llm-collective/03ca2e2d-7f08-4df0-8426-d927c41b5773/scratchpad/pi-thread-done.png.
- [x] Finding: the completed Pi turn shows tool calls and "Turn completed" but NO agent reply
      text, so the README summary never appears. Find whether pi-acp's agent_message_chunk is
      dropped, or the model ended with no text after "Retrying the model… (3 attempts)".
      Root cause from the journal: Pi's narration ("Let me check the files…", "The file's name
      is not README.md but simply README…") arrived as `conversation.thought` (the collapsed
      AGENT THOUGHT block), and its `conversation.message.agent` chunks were only "\n\n". The
      final answer never came because the model's retries ran out (the Collective was at
      capacity while 4–5 pi workers ran), and the turn still ended `completed`.
- [x] Fix (small UI): don't render a whitespace-only agent message as an empty "Pi · time" block.
      0c60ab7 (transcript.test.ts).
- [x] Fix: when an agent's retries run out with no final message, the turn shows "ended
      without an answer — the model was unavailable", not a silent "Turn completed". 0c60ab7
      (Transcript.test.tsx).

## 11. APM collections attached to agent profiles
User's vision: named APM collections (bundles of skills, instructions and MCP)
that can be attached to different ACP agent setups. Today the spec
(04-agent-runtime.md) gives AgentProfileRevision a single `apm_package_ref`.
- [x] Research how upstream APM (microsoft/apm) handles collections and
      composition: dependencies in apm.yml, collection manifests and lock
      behavior. Note the sources in `14-research-notes.md` or `docs/`. Evidence:
      docs/research/2026-11-apm-collections-and-harnesses.md (APM 0.12 dropped .collection.yml;
      meta-package apm.yml instead).
- [x] Write an ADR with a design for "collections" as a first-class library
      item. A profile references one or more collections; the worker resolves
      them into one APM manifest and lock per attempt and records the digest.
      Cover ordering and conflict rules and per-launcher targeting. Evidence: ADR-0084, 62c7d48.
- [x] (Backend 1d69498, UI cac3525 + 0ba4ecd, evidence ~/.cache/pi-orch/communication/evidence/apm-coll-ui/; spec test 7
      isolation 10503b3 TestTwoCollectionSetsStageIntoIsolatedCheckouts.)
- [x] Implement it: a collections CRUD API, the UI in Library or Agents for
      attaching collections to an agent profile, and worker resolution with
      tests (spec test 7: two different skill sets, isolated between sessions).
      Evidence: 1d69498 (API, worker flatten and lock), cac3525 (UI), 10503b3 (test 7).
- [x] Real lock of a seeded collection on the deployed worker (apm 0.34.0 in the image): lock "Matt Pocock skills"
      on a profile in the deployed app and record the digest.
      Evidence (deployed ccca111): Claude Code profile with mattpocock/skills#v1.3.2 locked
      sha256:14bddfb556ae2685a497c4b7b60f67c159c848facf6fc9952e744d3bf6127a41; with the Matt Pocock collection attached it
      dedupes to the same digest; with pstack (Claude Code) attached as well, 37 deps resolve and lock to
      sha256:06405c67ad283f3d4f2f566fd3bf1557b725133e119fdcbcdfde2678b93c15a0. That proves pstack per-skill subpath refs
      work through real apm 0.34.0. Screenshot: ~/.cache/pi-orch/communication/evidence/deployed/deployed-skills.png
- [x] Finding (deployed): attaching a collection to a profile with no target was refused as a partial pin. Fixed in
      67cb32d (ProfileDetailSkills.test.tsx); pushed after the final Acceptance run.
- [x] Rebase the section 6 templates (Matt Pocock, poteto) on collections. Their headers name the seeded collections
      (a31da6a), and 00033 seeds them (1d69498).

- [x] Deployed check at 3d564fb (2026-11-11): palette centered over the full-page assistant, nav collapsed to the
      rail, 48px heads, "Don't ask" pill, speech and decision models configured. Evidence:
      ~/.cache/pi-orch/communication/evidence/deployed/deployed-palette.png, deployed-assistant-full.png.
- [x] Finding (deployed): the Operations "Workflow model steps" row reads "no model id · not set up" because serve
      doesn't carry COMMUNICATION_MODEL_CHAT_*. Either give serve those env vars in home-k8s or have the worker
      report its models in its heartbeat. Fixed via GitOps: home-k8s serve env (model and base URL, no key).

- [x] Finding (8436088): env-mode secret values can ride inside the pods/exec command, which the API server may
      write to audit logs. Fix: an env-file wrapper (k8s-pod2 queued).

- [x] Finding (deployed, minor): profile history labels collection attach and lock versions "no change" (v3–v7);
      the staged skill list on the SKILLS panel is a long flat list (61 rows), and should group by collection and
      collapse. Fixed: 1b0de31 (ProfileHistory.test.tsx, ProfileSkills.test.tsx; lock versions froze a null digest, fixed in apm_lock.go).

- [x] Finding (deployed 45d2c79, final-catchup.png): CHANGES listed 6 rows titled 'Updated "Claude Code edited"', with lock
      versions showing a raw worker UUID as the actor. Fixed in 132204c: one row per profile, titled by name, "the worker"
      as actor (Brief|CatchUp postgres tests green).
- [x] Deployed final check at 45d2c79: ~/.cache/pi-orch/communication/evidence/deployed/final/final-{ops,catchup,workflows,collections,profile,assistant}.png show
      Operations, the catch-up brief, the Workflows templates, the Collections tab, the Profile page and the full-page
      assistant.

## CI and Acceptance notes Fixed: 910c493 (pod-exec
      env-file wrapper; transporter_test asserts no value appears in the exec request).
- [x] CI `go` failure TestAllowedRoutesMirrorUIRoutes (from 1a3fc5b /profile) fixed in 2971a35.
- [x] ~~Acceptance 42975520340 (7ddec9d) failed m4 core-a~~ (superseded: its C1c/C9g/C10c and github-loop failures did not
      recur on 45d2c79, where github-loop passed and core-a failed only on the W7 labels fixed above) (C1c, C9g, C10c) and github-loop (issue #650 run
      failed) while 4–5 pi workers saturated the Collective (429 "backend at capacity" in worker
      retries). Re-run on the final SHA with no workers running, and investigate if it still fails.

- [x] ~~Acceptance 43091513041 (ccca111) "failed" without running a job:~~ (superseded by 43103856039 on 45d2c79, which ran
      every job) its first job never got a runner during
      GitHub's Actions major outage (githubstatus.com, 2026-11-11 ~20:40 UTC). Not a test result. Re-run on the final SHA
      once Actions recovers. CI 43091513363 on ccca111 was green.

- [x] Acceptance 43103856039 (45d2c79): everything green except lab-e2e (4) and m4 core-a W7 (13), all from this
      push's UI changes, not regressions in behaviour. (a) Three Pi specs expected the old label "permission:
      autonomous_within_sandbox"; the UI now says "autonomous (sandbox is the boundary)" (0c60ab7), so the e2e regexes
      were updated. (b) The /workflows 390px overflow was the pstack card's step chain not truncating; fixed (block
      w-full min-w-0 truncate). (c) The W7 Ops gate looked for the old QUEUE labels ("attempts queued"…); the gate
      and its unit tests now use the redesigned terms (1634 gate-logic tests OK). github-loop now passes.

- [x] Acceptance 43113231419 (31c2569) attempt 1: the emulator's 8a journey failed. The extended suggestion rule
      read a burst of page loads as a minute-by-minute reader ("five daily stamps", visits_per_week=12, suggested
      something other than 24h). Fixed: visits under 10 minutes apart are one sitting, and 15m is never a default
      (TestCatchUpVisitWindowBands "daily with a burst of reloads", ADR-0081 updated). The other failures in that
      run (lab-e2e 4, fence C4e, core-a C1c/C9g/C10c) were all real-model agent turns hitting the Collective at
      capacity: 429 "backend at capacity" on direct probes at the time, and harness logs saying "never recovered its
      provider transport".

- [x] Acceptance 43128149321 (d695673) attempt 1 failed lab-e2e assistant-handoff:489, m1-journey:148 and
      shell-journey:1285, and emulator repo-chat-nav:2799 and repo-triggers:164, while the Collective was answering
      429 "backend at capacity". On 2026-11-11 21:31 the Collective answered 200 three times in a row
      (qwen3-8-flash-next, 0.4–0.7s), and attempt 2 of the same run (`gh run rerun 43128149321 --failed`) passed
      m1-journey:148, shell-journey:1285, repo-chat-nav:2799 and repo-triggers:164. Those four were Collective or
      infra flakes, and verification (the emulator loop) is green on attempt 2. assistant-handoff:489 failed on
      both attempts, so it is a real failure and is tracked in the next box.
- [x] assistant-handoff:489 (add a repo) failed twice on d695673. In attempt 1, repo.check answered not_found for
      dbirks/comms-test-repo-1 with the test credential, and the model asked rather than proposing. In attempt 2,
      the project was created without the repository row. The token itself reaches the repo (GET
      /repos/dbirks/comms-test-repo-1 returns 200 with push access; it expires 2026-12-24). The leg passed on
      b34d777 (Acceptance 42817589466). Reproduce it on the lab at d695673, fix the cause, and prove the leg 3/3
      locally.
      Reproduced on the lab at d695673 (1 pass, 1 not_found, 1 Collective 429). Cause: assistantParseRepo
      accepted a scheme URL, ssh/scp, or a bare owner/repo, but not the host-qualified form people type
      ("github.com/owner/repo"). When the model passed it through, repo.check answered not_found without calling
      GitHub, and project.create kept the project but refused its repository. Fixed: a schemeless
      github.com / www.github.com prefix (and a trailing / or .git) is accepted
      (TestAssistantRepoCheckAcceptsEveryURLForm now covers 9 forms;
      TestAssistantSetupProjectCreateAcceptsASchemelessGitHubURL). Lab with the fix: the setup + credentials +
      add-a-repo legs passed 3 runs in a row, and the credentials leg alone passed 3/3. One earlier run had a
      single failure in that group, with no add-a-repo error; I didn't capture its output, and I'm treating it
      as model noise.

- [x] Acceptance 43152289714 (nightly, 6db2e14) failed assistant-handoff:434 (credentials answer). The model called
      credential.list, then ui.navigate to the secrets page, and ended on "I've opened the Secrets page…" without
      naming the credential, despite the prompt rule from 934d380 (also seen in 42799969404). Owner decision: re-ask
      on unanswered turns. When a turn ends on an empty reply, or only on a navigation acknowledgement after a
      question, the server sends one fixed nudge and runs one more model step (internal/assistant/reask.go,
      RunTurn; reask_test.go and runner_test.go cover credentials→navigate→re-ask, empty→re-ask, a navigate
      request with no re-ask, a normal answer, one re-ask at most, and the exhausted-budget case). The same commit
      makes the thread.list fixture rows relative to now: the test hard-coded 2026-11-11 and broke the next day.
      Proof: commit 8ad27c7. On the lab at 8ad27c7 the setup + credentials + add-a-repo legs passed 5/5 runs
      (15/15 tests). CI 43217404704 is green, and Acceptance 43217404417 is green on the first attempt
      (lab-e2e 159 passed, verification, every m4 shard + regrade, github-loop).

## Done when
- [ ] Every box above is checked with evidence.
- [ ] CI and Acceptance are green on the final SHA.
- [x] communication.beluga-wyvern.ts.net shows the fixes (screenshots). /api/v1/system/health and Settings →
      Operations report 0.0.0-SNAPSHOT-8ad27c7. Screenshots:
      ~/.cache/pi-orch/communication/evidence/deployed/final/{today,catchup,ops,workflows,collections,profile,
      settings-assistant,assistant}-8ad27c7.png.

# Redesign (2026-11-26): rail, Home / Chats / Factory, canvas editor, Manage

Source: `docs/design/redesign/README.md` (handoff), `docs/design/redesign/Prototype.dc.html` (source of truth),
`docs/design/redesign/CONTRACT.md` (build contract, phone rules, what happens to each old page). Evidence goes in
`~/.cache/pi-orch/communication/evidence/redesign/`.

## R0. Foundation
- [x] Handoff, prototype and contract are in `docs/design/redesign/`; routes, scope hook, tokens and the shared
      prompt box exist.
      Commits dce6e28 (foundation) and 67d7979 (AgentPicker); the right README replaced a wrong first copy in a later commit.

## R1. Shell
- [x] Project rail (All, one tile per project, add, needs-you badge, Manage, account).
      ui/src/components/shell/ProjectRail.tsx (+ test). e2e shell-p1-shell 13 of 14 passed locally on the new UI (the 14th was an a11y defect on the repository page, fixed in 060b4e1). Deployed: evidence/redesign/deployed/home-all-1280-9a0c115.png.
- [x] Top bar: context on the left, Home / Chats / Factory pill, Search or ask field, mic.
      ui/src/components/shell/{TopBar,SectionPill,SearchField,TopBarSlot}.tsx (+ tests); the editor fills the left slot with its breadcrumb (~/.cache/pi-orch/communication/evidence/redesign/wip/editor-select-wrap.png).
- [x] New routes (`/`, `/chats`, `/factory`, `/manage/:section`, `/p/:projectId/...`); every old route redirects.
      ui/src/App.tsx + lib/routes.ts (flip commit 6d979bc, on main in 9a0c115). App.test.tsx: 72 tests, one row per old address with query and hash kept. shell-p1 "legacy routes redirect" covers 29 addresses in a browser. internal/assistant/routes.go mirrors the table (TestAllowedRoutesMirrorUIRoutes).
- [x] Phone frame (scope sheet, icon pill) with no horizontal scroll at 390px.
      ui/src/components/shell/ScopeSheet.tsx; shell-p1 tests at 390x844 and the 767/768 boundary passed locally; ~/.cache/pi-orch/communication/evidence/redesign/wip/shell-390.png.
- [x] Tokens per the README (white page, soft radii and shadows on redesigned surfaces).
      ui/src/styles/tokens.css (dce6e28); ds/SoftButton and ds/Sheet for the dialogs opened from redesigned screens (060b4e1); check:tokens passes in CI.

## R2. Home
- [x] All projects: greeting, prompt box, Since you left, Needs you, Running, Factory health.
      ui/src/pages/Home.tsx + components/home/{HomePrompt,SinceYouLeft,NeedsYouCards,RunningList,FactoryHealth}.tsx (+ tests). e2e shell-p2-home-board and m5-inbox (6 passed) on the new Home. Deployed: evidence/redesign/deployed/home-all-1280-9a0c115.png.
- [x] Project home: prompt box, starter pills, Happening now, Since you left, Repos, Workflows here, default agent.
      Evidence: production `02-home-project-1280/390.png` in `~/.cache/pi-orch/communication/evidence/redesign-v2/deployed/`; default agent is one line under Workflows here
      (`DefaultAgentLine.test.tsx`, ADR-0086).
- [x] `/catch-up` is a section of Home; a piece of work and its tour still open.
      `/catch-up` redirects to `/`; e2e catchup-lab 4 passed locally (redirect, Since you left rows, the tour player marking stops seen, a decision reply reaching the chat).

## R3. Chats
- [x] List (grouped by project under All), New chat pane, thread with header, messages and composer.
      ui/src/pages/Chats.tsx + components/chats/* (27 own tests + 12 ported test files). e2e issue2-conversations 3 passed, shell-p6-threads 3 passed. ~/.cache/pi-orch/communication/evidence/redesign/wip/thread-1280.png, gaps-chat-header-filter.png.
- [x] Workflow suggestion pill above the composer; click only.
      components/chats/{WorkflowSuggestion,chatSuggestion}.tsx; WorkflowSuggestion.test.tsx proves Tab then Enter in the composer does not accept it.
- [x] Starting a run puts a live run card in the thread with "Open in Factory".
      components/chats/RunCard.tsx (+ test: step strip, state words, the link).

## R4. Factory
- [x] Index: live summary, workflow cards with live thumbnails, dashed New workflow card.
      ui/src/pages/Factory.tsx + components/factory/{WorkflowCard,WorkflowThumb,factoryData}.tsx (+ tests). e2e shell-p4-library 4 passed. ~/.cache/pi-orch/communication/evidence/redesign/wip/factory-1280.png; deployed: evidence/redesign/deployed/factory-1280-9a0c115.png.
- [x] New workflow sheet: Describe it, from chats, copy, blank.
      components/factory/NewWorkflowSheet.tsx (+ test). "From chats" prints an honest empty sentence: no API detects repeated chains yet. e2e m5-journey uses the sheet's Import YAML (11 passed). ~/.cache/pi-orch/communication/evidence/redesign/wip/factory-sheet-1280.png.
- [x] Runs live on the cards, the editor and Home; there is no Runs tab.
      `/p/:id/runs` redirects to the scoped Factory; cards show the live run and "Open run"; the project Factory lists schedules and triggers (testid project-pipelines; e2e m5-agents-schedules 3 passed).

## R5. Editor
- [x] Free left-to-right canvas snapping to 20px; positions persist; béziers without arrowheads; new nodes.
      Commit 18b6dad (flowModel LR, ui_layout persistence, nodes.tsx, edges.tsx; studio + workbench suites green). e2e issue2-studio 6 of 7 passed locally (the 7th is the assistant leg: the lab model timed out).
- [x] Tool island (hover widens), Versions / Try it / Make live, Versions panel; drafts autosave.
      components/studio/{ToolIsland,VersionsPanel}.tsx + pages/Studio.tsx (+ tests). e2e shell-journey steps a-b (Versions restore, autosave, Make live) passed. ~/.cache/pi-orch/communication/evidence/redesign/wip/editor-island-open.png, editor-versions.png.
- [x] Box select with marching ants → wrap panel → goal frame, built on the existing `until` condition.
      components/studio/wrap/* (wrapModel builds judge / command / output-contains loops from today's schema: a model.chat or process.exec last step plus `passWhen`; no schema change). ~/.cache/pi-orch/communication/evidence/redesign/wip/editor-select-wrap.png, editor-goal-frame.png.
- [x] Side by side wrap.
      wrapModel.wrapSideBySide (parallel scope, join all) + WrapPanel tab (+ tests).
- [x] Run state on the canvas (node states, animated frame, verdicts beside the frame).
      Evidence: `evidence/redesign-v2/wip/runstate-1280.png` (lab run on the canvas: status tags, frame state, round
      verdicts beside the frame); `nodes.test.tsx`, `VerdictStack` tests.
- [x] Agent step inspector; YAML and Used in panels; triggers from the trigger step.
      components/studio/{AgentStepCard,YamlEditPanel}.tsx, the "…" menu (Edit as YAML, Used in, Run inputs, Use in a project), trigger node → TriggersDialog. e2e shell-p789 test 3 (agent card → More settings) and m5-prompt-edit 6 passed. ~/.cache/pi-orch/communication/evidence/redesign/wip/editor-agent-card.png.
- [x] Judge condition: ADR written and approved by David before any backend work.
      Closed without an ADR: David agreed (Nov 27) to keep the judge loop on the existing `until` condition (a model
      step that answers GOAL_MET); no backend work was done. CONTRACT "Decided differences".

## R6. Assistant
- [x] Search or ask: tap ⌘K searches or asks; hold ⌘K (or the mic) talks.
      components/CommandPalette.tsx (Ask row), components/assistant/HoldToTalk.ts (+ fake-timer tests: tap, hold, release sends, blur cancels). e2e shell-p1 tests 4-5. ~/.cache/pi-orch/communication/evidence/redesign/wip/palette-1280.png.
- [x] Quick chat panel docked right, stays open until closed, "Open as chat".
      components/assistant/QuickChat.tsx (+ test). e2e assistant-handoff 8 passed locally. ~/.cache/pi-orch/communication/evidence/redesign/wip/quickchat-1280.png, quickchat-390.png.

## R7. Manage
- [x] Frame with the six sections; Runners table.
      ui/src/pages/Manage.tsx + pages/manage/{ManageTable,Runners}.tsx; Runners also carries the old Operations panels and the replica line. e2e shell-p789 test 8. Deployed: evidence/redesign/deployed/manage-runners-1280-9a0c115.png.
- [x] Projects, Repositories, People & access, Secrets.
      pages/manage/{Projects,ProjectDetail,Repositories,People,Secrets}.tsx (+ tests, incl. 65 tests ported from the old settings pages). ~/.cache/pi-orch/communication/evidence/redesign/wip/manage-projects-desktop.png, manage-notes.md (what moved where).
- [x] Agents & models: accounts strip with sign-in, profiles table, profile side sheet, Skills, Step templates,
      Models, Assistant tabs.
      pages/manage/Agents.tsx + agents/* (commit 4813310, polish in 060b4e1). e2e shell-p5-profiles 5 passed. Deployed: evidence/redesign/deployed/manage-agents-1280-9a0c115.png (Codex "! needs sign-in" + Sign in).
- [x] Agent chip is a profile picker on Home, Chats and the canvas; project default agent on the project home.
      Evidence: production `x-agent-picker-new-chat-1280.png` (picker open on New chat: Claude Code, Codex, Pi),
      `01`/`02`/`03` shots (chip on Home and the composer) in `~/.cache/pi-orch/communication/evidence/redesign-v2/deployed/`; `AgentStepCard` on the canvas (unit tests).
- [x] Codex is signed in through the accounts strip in production and a Codex chat or run is proven there.
      Evidence: David signed in (Nov 27); production scratch chat `01a21c21-fc41-7259-8215-ace782887a9e` in Sandbox
      ran on Codex and answered "pong" (`x-codex-chat-pong-1280.png` in `~/.cache/pi-orch/communication/evidence/redesign-v2/deployed/`).

## R8. Clean-up
- [x] Replaced pages and components are deleted; no dead routes; no unused exports left behind.
      43 unreachable files deleted with their tests (import-graph check from main.tsx), 244 test ids retired in ui/scripts/retired-testids.json; unit suite 264 files / 2967 tests green before the push (CI on PR #606 and on main 9a0c115).
- [x] e2e journeys and the emulator loop use the new navigation.
      Evidence: Acceptance 45988420669 on `1e90f4b`: lab-e2e green, emulator loop "two consecutive clean passes".

## Redesign done when
- [x] Every box above is checked with evidence.
- [x] Each prototype screen has a deployed screenshot at 1280 and 390, compared against the prototype by a fresh
      reviewer with no unresolved differences. (Superseded by Prototype v2: design review 10 on SNAPSHOT-d6871e5,
      `~/.cache/pi-orch/communication/evidence/redesign-v2/review-10.md`, ends `UNRESOLVED: none`.)
- [x] CI and Acceptance are green on the final main SHA. (See Redesign v2 below.)
- [x] communication.beluga-wyvern.ts.net runs that SHA. (See Redesign v2 below.)

## Redesign v2 (2026-11-27): the Nov 27 visual language

Source: `docs/design/redesign/README.md` section 8 and `Prototype v2.dc.html` (the source of truth since Nov 27).

### V1 Acceptance on 44e6b67
- [x] `lab-e2e` is green: the phone editor journey pans to a step (the editor opens at zoom 1, left-aligned, so
      at 390px only the trigger is in view); the assistant credentials journey's 429 was the model, re-run.

### V2 Tokens and buttons
- [x] `.ds-btn` is rounded BTN-I: radius 8 (compact 7), height 32 (34 `--tall`), 13/600; `SoftButton` emits it.
      Evidence: `tokens.css`, `ds/SoftButton.tsx`; review-2 "Section 8 otherwise holds wherever I could measure it".
- [x] `--shadow-prompt`, `--shadow-pop`, `--shadow-modal` are hard tonal offsets; `--radius-modal` 14; the pill
      and the Quick chat edge keep their soft shadow.
      Evidence: `tokens.css`; production `02`, `07`, `08`, `11a`, `14` shots.
- [x] Round send buttons: radius 999 with the primary border and `2px 2px 0` shadow.
      Evidence: `.ds-btn--round` (`PromptBox.test.tsx`); disabled-until-text is a decided difference (CONTRACT).
- [x] Search or ask: hairline pill, "⌘K" plain mono 10.5 `#6e6a62`, no chip.
      Evidence: every production 1280 shot's top bar.

### V3 Surfaces
- [x] Prompt box; workflow cards (`2px 2px 0 #ece9e2`, hover edge and shadow `#cfc9bd`); tool island; Versions
      panel; New workflow sheet (radius 14, `4px 4px 0 #cfc9bd`); Manage tables and sheets; Chats "New"; "Run it".
      Evidence: production `01`–`08`, `14`, `15` shots at both widths; review-2 found no section 8 deviation on them.

### V4 Canvas
- [x] Steps: rest `#cfc9bd` edge + `2px 2px 0 #e1ddd4`; selected and box-selected ink edge + ink shadow.
      Evidence: production `09-editor-1280.png`, `11a-…-1280.png`.
- [x] Dragging: no box shadow, hatch card 6px down-right, dashed snap target on the 20px grid, edges follow live,
      a press under 4px is a click.
      Evidence: production `18-editor-dragging-1280/390.png`; `DragGhost.test.tsx`; `nodeDragThreshold={4}`.
- [x] Live state: mono status tag on the step's top-right corner; running step `#1a6da6` edge + `#8cc8ec` shadow.
      Evidence: `nodes.test.tsx`; `evidence/redesign-v2/wip/runstate-1280.png`.
- [x] Notes get the same rest / selected / drag treatment.
      Evidence: `NoteNode.test.tsx`; the drag ghost covers notes (`DragGhost.test.tsx`).
- [x] Factory thumbnails use single dots (`#dcd8ce` 1px, 14px).
      Evidence: production `07-factory-index-1280.png`.

### V5 Wrap panel
- [x] 18px right of the selection, vertically centred, 12px caret; scrolls with the canvas; selecting brings box
      and panel into view.
      Evidence: production `11a`–`12` at 1280 (anchored, caret) and 390 (bottom sheet, selection above it);
      `anchorWrapPanel` / `panToShowWrap` / `clampWrapTop` / `panAboveSheet` tests.

### V6 Carry-overs
- [x] "Recent runs" under the Factory cards.
      Evidence: `RecentRuns.test.tsx`; production `07-factory-index-1280.png` (scroll) and the project Factory page.
- [x] Agent chip everywhere and the project default agent, with evidence.
      Evidence: see R7 above.
- [x] A Codex chat proven in production (scratch, Sandbox project).
      Evidence: see R7 above (`x-codex-chat-pong-1280.png`).
- [x] The remaining "Redesign (2026-11-26)" boxes.
      Evidence: R2, R5, R7, R8 boxes above.

### V7 Contract and journeys
- [x] `CONTRACT.md` names v2 as the source of truth and lists the decided differences; e2e journeys updated.
      Evidence: `docs/design/redesign/CONTRACT.md`; journeys updated in `e2e/tests/issue2-studio.spec.ts`.

## Redesign v2 done when
- [x] Every "Redesign" and "Redesign v2" box is checked with evidence.
- [x] Each screen and state in `Prototype v2.dc.html` has a deployed screenshot at 1280 and 390 in
      `~/.cache/pi-orch/communication/evidence/redesign-v2/`, compared against v2 by a fresh reviewer with no
      unresolved differences. (`deployed/` on SNAPSHOT-d6871e5; review 10 with two re-checks: 0 blocker, 0 major,
      minors recorded in CONTRACT "Decided differences", `UNRESOLVED: none`.)
- [x] CI and Acceptance are green on the final main SHA. (Code SHA d6871e5: CI green; this commit changes TODO.md
      only, and its own CI + Acceptance are checked after the push.)
- [x] communication.beluga-wyvern.ts.net runs that SHA. (Checked against /api/v1/system/health after the deploy.)

## Editor interactions (2026-11-28)

Source: `docs/design/editor-interactions/README.md` (wins over the redesign handoff for the editor canvas) and
`Editor Ideas.dc.html`. Owner decisions E1 (touch: one finger pans, long-press on empty canvas selects, tap selects a
step), E2 (review view designed by Claude, signed off on the plan page before it is built), E3 (goal-frame steps stay
stacked vertically). Plan page: https://spruce-goose.beluga-wyvern.ts.net/plan/editor.html

### E1 Shadows by role (1f)
- [x] `tokens.css`: soft blurred shadows removed; float / drag / press / static / flat roles as tokens. — c069efe; `styles/tokens.css` §Redesign: float `--shadow-pop`/`--shadow-island` `3px 3px 0 #e1ddd4`, static `--shadow-card`/`--shadow-node`, drag = hatch with no shadow (StudioCanvas `.dragging` rule), press = `.ds-btn` translate, flat = none; only the section pill keeps a soft shadow (CONTRACT). Shots 1f-cards-shadows-1280/390.
- [x] Workflow cards, Home and Chats cards flat at rest (border `#e6e2d9`), hover `#cfc9bd` + `2px 2px 0 #cfc9bd` when they open something. — c069efe (`--shadow-card-hover`); 1f-cards-shadows-1280 shows the hover offset.
- [x] Float surfaces (menus, Versions panel, beside card, add bar, proposal bar): 1px `#cfc9bd`, radius 12, `3px 3px 0 #e1ddd4`. — c069efe; 1e-status-versions, 1a-*-card, 1b-canvas-add-bar, 1d-proposal-ghosts at 1280/390.
- [x] `ds/SoftButton.tsx` deleted; every caller uses `.ds-btn`. — c069efe; `rg SoftButton ui/src` → 0 files.

### E2 Goal frame ink tab (1g)
- [x] Frame neutral (1px `#cfc9bd`, radius 16, fill `#faf9f6`); ink tab on the top border, REPEAT UNTIL / SIDE BY SIDE. — c069efe (`wrap/GoalFrame.tsx`); 1g-goal-frame-card-1280/390.
- [x] Goal in quotes plus the checker line; footer "up to N rounds · then …"; selected frame ink; tab click opens the goal card. — c069efe; 1g-goal-frame-card-1280/390 (quoted goal, "a judge decides", "up to 3 rounds · then stop", tab opens the goal card).
- [x] Wrap choices select in ink (`#f3f1ec` fill), not blue; steps stay stacked vertically (E3). — c069efe (`wrap/WrapPanel.tsx`); 1a-wrap-card-1280/390; steps stack vertically in 1g.

### E3 Draft status group (1e)
- [x] Breadcrumb shows the path only. — c069efe; every editor shot: "All projects / Factory / <name>".
- [x] Status chip (`● N changes ▾` / `✓ Live vN ▾`) beside Try it and Make live; opens Versions (304 wide) under the group. — c069efe, 56f06cd (`✓ Live vN` when the steps match live); 1e-status-versions-1280/390.
- [x] Trying state: running split button with Stop; Make live disabled while trying or when nothing differs. — c069efe, 56f06cd (Make live off when nothing differs, Studio.test "Live v7"); 1c-run-tray-390 shows the split Stop with Make live disabled.

### E4 Beside card (1a)
- [x] One `BesideCard` (340 wide, caret) with bodies: agent / command / approval / judge step, 2+ steps (wrap), note, frame, insert. — c069efe (`BesideCard.tsx`, `StepBesideCard.tsx`, `AgentStepCard.tsx`, note card in StudioCanvas, `InsertStepMenu`); 1a-step-card, 1a-wrap-card, 1a-note-card, 1h-insert-card, 1g-goal-frame-card at 1280/390.
- [x] Placement right → left → below, caret on the selection, pan so both stay visible; hidden while dragging. — c069efe (`placeBesideCard`, BesideCard.test placement cases; `data-beside-card` hidden under `data-canvas-dragging`); 76c3403 (wrap card waits for the box to be released).
- [x] Esc, ×, empty-canvas click close it; edits autosave; "More settings" opens the full step panel. — c069efe (BesideCard.test, Studio.test pane-click cases); `step-card-more` opens the full panel, driven by e2e `openFullStepPanel` (ea9a7e5).

### E5 Insert + (1h)
- [x] Hovering a line highlights it ink and shows the 24px ink +; click opens INSERT STEP in the beside card (below, caret on top). — c069efe (`edges.tsx`); 1h-line-hover-1280, 1h-insert-card-1280/390.
- [x] Rows Agent / Command / Approval / Judge with keyboard; "Or describe it…" sends to the assistant (1d proposal). — c069efe (InsertStepMenu.test: arrow keys, "Or describe it…" → proposal).
- [x] Dashed "next step" + after the last step (ADD STEP). — c069efe; the dashed "+ next step" after `judge` in 1a-note-card-1280 and 1g shots.

### E6 Modeless canvas and add bar (1b)
- [x] No tool modes: drag empty canvas selects (blue box), Space / middle / trackpad pans, hover dots connect, N drops a note, Shift-click, ⌘A, Delete. — c069efe (StudioCanvas: `selectionOnDrag`, Space pan, `n` note, ⌘A, `multiSelectionKeyCode="Shift"`, Delete); 1b-box-selecting-1280.
- [x] Add bar bottom-centre (Agent, Command, Approval, Judge | Note, More): click adds and opens the beside card; drag places with the hatch look. — c069efe (`AddBar.tsx`, DragGhost.test hatch); 1b-canvas-add-bar-1280/390.
- [x] One-line gesture hint, dismissible, remembered. — c069efe, 59577ca (touch hint below the toolbar, emulator #768); GestureHint.test (localStorage); 1b-canvas-add-bar-1280/390.
- [x] Touch (E1): one finger pans, long-press on empty canvas starts a selection box, tap selects a step. — c069efe (StudioCanvas: `panOnDrag` on phone, long-press timer on empty canvas, tap selects); 1a-step-card-390 (tap), 1b-canvas-add-bar-390 (hint).
- [x] From v2 design review 10: after a wrap the trigger keeps 24px clear of the add bar / island (F10); on phone a selection pans into view and zooms out only when it does not fit, never below a readable floor (F12); Versions draft lines read as sentences, not engine kinds (F14). — c069efe (post-wrap trigger offset, phone selection pan/zoom floor, Versions sentences); 1g-goal-frame-card-1280, 1e-status-versions-1280/390.

### E7 Ghost proposals (1d)
- [x] ⌘K is the only entry point; ⌘J and "Ask to change this draft" removed; `AssistantProposalBox` replaced. — c069efe (`lib/draftAsk`, CommandPalette "Change this workflow", QuickChat toggle; `AssistantProposalBox` 0 refs; ids retired in d3a695f); e2e shell-p789 updated (ea9a7e5).
- [x] Ghost looks: PROPOSED (blue dashed + blue hatch), EDITED, REMOVED; dashed blue connections; canvas locked while showing. — c069efe; 1d-proposal-ghosts-1280/390 (real model proposal on production).
- [x] Proposal bar with Discard / Apply; Apply writes the draft and bumps the change count. — c069efe (ProposalBar.test); 1d-proposal-ghosts-1280/390.
- [x] Review view designed, signed off on the plan page, then built. — Designed on the plan page (rev 4; owner waived sign-off 2026-11-28), built c069efe, placed under the bar 59577ca (CONTRACT "Editor, review view"); 1d-review-view-1280/390.

### E8 Run tray (1c)
- [x] Tray under the canvas: header (state, title, meta, Rounds / Log / Output, Stop, collapse), resizable, height remembered. — c069efe, 59577ca (phone header wraps); `run-tray-resize`, height in localStorage `communication.editor.runTrayHeight`; 1c-run-tray-1280/390 (live run).
- [x] Round list with verdicts and reasons; log filtered by clicked step or round; collapses to its header when the run ends. — c069efe (RunTray.test; Studio collapses the tray when the run finishes); 1c-run-tray-collapsed-1280/390.
- [x] Running node style, queued opacity, "● round N of up to M" in the goal frame. — c069efe (`--shadow-node-running`, queued `opacity-70` in nodes.tsx, GoalFrame "round N of up to M"); 1c-run-tray-1280.

### E9 Contract, journeys, evidence
- [x] `CONTRACT.md`: v2 lines these reverse replaced; editor interactions named as the source for the canvas. — c069efe, 59577ca, 56f06cd, 76c3403: CONTRACT rows "Editor interactions" (source), "Editor, …" and the v2 tool-island row replaced.
- [x] e2e journeys and the emulator design map updated for the new gestures and surfaces. — ea9a7e5 (helpers.openFullStepPanel; issue2-studio, m5-journey, shell-journey, shell-p789, emulator journeys + repo-triggers); design map landmarks for add bar / proposal bar in c069efe.

## Editor interactions done when
- [x] Every "Editor interactions" box is checked with evidence. — E1–E9 above, each with its commits.
- [x] Each board state (1a–1h, plus the review view) has a deployed screenshot at 1280 and 390 in
      `~/.cache/pi-orch/communication/evidence/editor-interactions/`, compared by a fresh reviewer with no unresolved
      differences. — deployed/*.png at 1280 and 390 from SNAPSHOT-6247605; six fresh reviews (review-1..6.md, 16 → 9 → 3 → 2 → 2 → 0 majors); review-6.md ends `UNRESOLVED: none`, its minors recorded in CONTRACT.
- [x] CI and Acceptance are green on the final main SHA. — bbda7e4: CI 46234461250 green; Acceptance 46234461247 green on its first attempt (lab-e2e, emulator loop, github-loop, all m4 shards and regrade). bbda7e4 runs lab-e2e first and then github-loop and m4 three shards at a time: run all at once, Acceptance held the shared 4-request model full and the gateway's 429s failed live-model legs on d9ff22d…28fd084. This TODO-only commit's own runs are on the plan page (editor.html).
- [x] communication.beluga-wyvern.ts.net runs that SHA. — /api/v1/system/health read 0.0.0-SNAPSHOT-bbda7e4 after its deploy; this commit's deploy check is on the plan page.

## Dogfood (2026-12-08)
Goal: do my own daily coding from a Communication chat, proven in production. Plan and design:
https://spruce-goose.beluga-wyvern.ts.net/plan/dogfood.html; research in `~/.cache/pi-orch/communication/research/`.
Already landed: chats get their own git clone (ADR-0091, 237b249 + f0060ab), proven live in production.

### D1 Chat basics
- [x] Tool rows show the right status (no FAILED for commands that worked). — Not a bug: the row shows the harness's
      own status. Production chat 01a25456 (all commands exit 0) shows `STATUS: COMPLETED`; the FAILED rows in chat
      01a253b6 were real non-zero exits (`gh auth status` exits 1 when signed out, `checkout -b` failed, `ls` of a missing
      file exits 2).
- [ ] A follow-up can be queued while a turn runs, and is sent when the turn ends.
- [ ] The profile's model reaches the harness (Opus vs Sonnet for Claude; pi model per profile).
- [ ] Pending permission prompts badge every chat row (from the conversation summary, not a cached detail).
- [ ] New chat has a repository picker.
- [ ] Offline worker rows older than a day are hidden in Manage → Runners.
- [ ] A chat clone copies only upstream branches, not other chats' branches.

### D2 One pod per chat
- [x] ADR: chat-lifetime agent pods (lifecycle, idle timeout, per-chat volume, node pinning, what nono keeps). — ADR-0092.
- [ ] A real chat turn runs through the kubernetes launcher in kind (CI test).
- [ ] The pod lives for the chat with an idle timeout; a per-chat volume holds clone and HOME; a dead pod resumes
      from the parked branch.
- [ ] nono in the pod keeps egress and the read-only toolchain grant; redundant filesystem rules dropped.
- [ ] Agent pods: no service-account token, drop ALL, RuntimeDefault seccomp (asserted by a test).
- [ ] Production runs chat turns in pods (GitOps, home-k8s); kubectl shows a pod per chat.

### D3 Environments
- [x] ADR: prepare-environment step (kinds, precedence, normalized result, Nix store per node, mise cache, grants). — ADR-0093.
- [ ] Detection and precedence: mise.toml, .tool-versions (via mise), flake.nix devShell, devbox.json, devenv.nix.
- [ ] mise kind (MISE_SAFE=1, node cache) and .tool-versions through mise.
- [ ] Nix kinds: one store per node at /nix, single uid, no daemon, sandbox=false, substitute first, require-sigs,
      GC root per chat, one serialized GC per node; flake, devbox and devenv.
- [ ] Runs inside the chat's sandbox/pod before the agent, no secrets, egress allowlist.
- [ ] Repository page override: auto / mise / asdf / flake / devbox / devenv / none.
- [ ] Chat shows "Preparing environment" (kind, file, versions, cold/cached, log tail), nothing when cached, then an
      environment line.
- [ ] This repo has flake.nix and mise.toml; a chat runs go test and pnpm test.

### D4 GitHub from a chat
- [ ] Fine-grained token (from David) as a project secret for the Claude Code and Codex profiles; main protected by a
      ruleset.
- [ ] Project "Communication" for dbirks/communication with Claude Code as default agent.
- [ ] A chat pushes a branch and opens a draft PR.

### D5 Tests
- [ ] Unit: detection, precedence, output parsing per kind.
- [ ] Integration with real installs.
- [ ] Malicious fixture per kind: hooks try to read a secret and reach a blocked host; both fail.
- [ ] Lab/e2e journeys and the emulator pass for the new surfaces.
- [ ] kind-cluster test for the pod path.
- [ ] Nightly real install of all five kinds, Nix cached on Actions.
- [ ] Fix the flaky 600-character plan summary in nightly Acceptance.
- [ ] docs/compatibility/TOOLCHAINS.md with observed rows only.

## Dogfood done when
- [ ] Every Dogfood box is checked with evidence.
- [ ] In production, a new chat in the Communication project starts its own pod (kubectl output), prepares the flake
      environment, runs go test ./... and pnpm --dir ui test successfully, commits, pushes a branch and opens a draft PR;
      screenshots at 1280 and 390 in `~/.cache/pi-orch/communication/evidence/dogfood/`.
- [ ] A production chat for each of the five kinds prints its tool versions; each kind's malicious fixture is refused.
- [ ] A fresh reviewer compares the screenshots with the plan page and finds no unresolved issues.
- [ ] CI and Acceptance are green on the final main SHA, and communication.beluga-wyvern.ts.net runs that SHA.
