# Local profile (`communication local`) — observed behaviour

ADR-0096's Verification section lists the rows that must be **observed, not
assumed** before the local profile can be called implemented. This file is where
the timings, the machine and the failure modes live, so the ADR itself stays a
decision and not a run log. Nothing here is prefilled: every line is the tail of
a command that ran on the host below.

## Provenance

| Item | Value |
| --- | --- |
| Date | 2026-12-14 |
| Host | Arch Linux, kernel `7.3.6-arch1-1`, x86_64, 8 cores, 16 GiB RAM |
| Go toolchain | `go version go1.27.5 linux/amd64` |
| Binary | `go build ./cmd/communication` (the release path; not the lab image) |
| HOME | fresh, empty directory; no user dotfiles to inherit |
| Installed for the run | none as a repo dependency. `pi-acp@0.0.34` in a scratch npm prefix (`npm i --prefix …/b5-tools pi-acp@0.0.34`), its `node_modules/.bin` on `PATH`; `pi` 1.7.0 is the host's own managed install (`$HOME/.pi/agent/bin/pi`), referenced by `PATH` only |
| Not installed | Docker, system PostgreSQL, `nono` on `PATH` — all absent, as the ADR requires |
| Model endpoint | `https://llm-collective.e-gineering.com/v1`, model `david-birks/qwen3-8-flash-next`, delivered as the lab delivers it: `COMMUNICATION_PI_API_KEY_FILE` (a 0600 file) → `OPENAI_API_KEY` in the child. The key value appears in no file under the repo, no log and no argv |

## Cold start and warm restart

`--data-dir` outside the temp tree (see "Data dir under the temp tree" below);
PGCache under the fresh `$HOME/.cache/communication/pg`.

| Case | Observed | Notes |
| --- | --- | --- |
| Cold: fresh data dir + fresh HOME, bundle download + `initdb` + migrate + seed + serve + worker | **28 s** to the printed `Sign in:` line | bundle cache after: 124 MB; data dir after: 67 MB. Matches ADR-0096's "~40 MB download, ~124 MB unpacked cache" |
| Warm: same data dir, same folders, PGCache reused | **1–10 s** to the printed `Sign in:` line | three observations on this host: 10 s, 7 s, 1 s. Migrations did not re-run from zero: warm and cold both log `{"msg":"schema current","schema_version":47}` |
| Ctrl-C (SIGINT) → process gone | under **4 s**, exit code 0 path | pid scan after: no `postgres -D …/<data-dir>`, no `pi-acp`, no `pi --mode rpc` child of the run |

`schema_version 47` is what this tree's migration stream reaches. ADR-0096's
Verification row names `42`; the stream has moved since the ADR was written, and
the row must be re-ticked against the stream that exists when someone next
verifies — recorded here rather than quietly edited into the ADR.

## Data dir under the temp tree — refused, and why that is not a bug

First run of this verification used `--data-dir` under `/tmp` and the command
exited 2 while coming up:

```
COMMUNICATION_ARTIFACT_BACKEND=local: artifacts: invalid input: "/tmp/…/data/artifacts" is under /tmp, which a sandboxed agent can write (ADR-0019 P9)
a component exited before the API became ready (exit code 2)
```

`internal/artifacts.RejectTempRoot` is the refusal, and it is right: probe
C-TMP1/C-TMP3 measured that a sandboxed agent writes `/tmp`, so an artifact root
there is a root the agent could have planted. The local profile derives its
artifacts root from `--data-dir`, so **a `--data-dir` inside the temp tree is
unusable**, including on the default platform path of a machine whose
`XDG_DATA_HOME` lives under `/tmp`. The folders are unaffected — they are bound
in place, and running against a folder under the system temp tree is exactly
what ADR-0096's own Verification row asks for. The failure is worth one product
follow-up: this arrives as a component-exit line after the cluster boots, not as
the pre-boot argument refusal `checkFolders` already does for other unusable
arguments.

## The `os_user` folder arm delivered no credentials (fixed during this verification)

The first real turn under ADR-0096 verification item 2 failed before the harness
could run:

```
{"level":"ERROR","msg":"session unavailable","turn_loop":"all","error":"worker: launcher \"pi\" is not signed in on this worker: the agent refused session/new because it requires a sign-in, JSON-RPC code -32000 — check this launcher's credential directory on the worker that owns the turn"}
```

Cause: `internal/worker/unit.go`'s unsandboxed `os_user` arm delivers the
launcher's OAuth token and per-turn API key through the child's environment
(`Verify` → `plainPlanWithEnv`, ADR-0040/ADR-0059). `internal/worker/localfolder.go`'s
in-place arm is the same launch with a different cwd, but its `folderLaunchEnv`
only passed `credentialEnv` — which excludes `ApiKeyEnv` by design
(`AuthEnvFor` deletes it) — so the folder plan carried **no `OPENAI_API_KEY` at
all**. Fixed in `folderLaunchEnv`; pinned by
`TestPrepareLocalFolderDeliversTheLauncherApiKey`, which asserts the value is in
the plan environment and in no argv, no file under the bound folder, and no file
under the operator's home.

Provider config is **not** written for this arm and must not be: ADR-0096 § 2.1
keeps `~/.pi/agent/models.json` the person's own file. Under a genuinely fresh
HOME that means pi has no provider until the person configures one, which is the
mode's stated price. This verification staged that file in the fresh HOME by
hand (same shape the registry renders, key by `$OPENAI_API_KEY` interpolation)
so the turn proves the launch path rather than pi's onboarding.

## Unsandboxed enforcement, as it really was

`docs/compatibility/SANDBOX.md` gets **no new row** for these runs, deliberately:
an `os_user` launch writes no `sandbox.*` row, so there is nothing to quote. What
the transcript and UI said instead, observed on 2026-12-14:

| Surface | Observed |
| --- | --- |
| Journal plan | `Unsandboxed: acp.UnsandboxedOsUser` (`"os_user"`), no `RunProfile`, no `Verified` |
| Chat notice | `conversation.notice kind=execution_policy` — "Runs as your OS user — no sandbox. Edits go straight into /tmp/…/b5-run/dir2." |
| Folder state note | `conversation.notice kind=workspace` — "local folder /tmp/…/b5-run/dir2: not a git repository, so nothing here is tracked: no checkpoint, no rollback" and, at end of turn, "; unchanged during the turn" |
| Disk | `notes.md` gained the requested line, in place, with the file's original bytes intact before it |
| Scratch cleanup WARN | one shutdown raced a `node-compile-cache` directory: `unlinkat …/work/scratch/tmp/node-compile-cache/v26.13.1-x64-…: directory not empty`. No process survived; the tree can survive one Ctrl-C |

## Launcher compatibility row

| Launcher | Adapter | Version | Observed | Evidence |
| --- | --- | --- | --- | --- |
| pi | `pi-acp` | 0.0.34 (registry pin; installed into a scratch npm prefix, not global) | `doctor --agents` → `acp_ok`, `initialize answered`, `protocol_version 1`, `agent_info "pi-acp 0.0.34"`; harness `pi` 1.7.0 found on `PATH`; one real turn with `stop_reason end_turn` | `communication doctor --agents --json` under the fresh HOME, and the conversation event stream |

Home's "Agents on this computer" card was compared row-for-row against the same
`doctor --agents --json` under the same HOME: claude `not_installed`, codex
`found` + adapter missing (0.172.0), pi `acp_ok`. Truthful, so the ADR's item 1
is observed rather than asserted.

## Agent visuals (ADR-0097 § 2/§ 4) under the local profile

Observed 2026-12-14 on the same host and launcher shape as above (fresh HOME,
pi-acp 0.0.34, host pi 1.7.0, model key by 0600 file path, binary built from
HEAD 17dc266 + the localEnv fix named below). Launcher script
`~/.cache/pi-orch/communication/evidence/local-first/19-run-local-script.sh`;
evidence `20…28` in the same directory. The built binary was symlinked into a
scratch bin dir **first** on the run's `PATH` as `communication`, which is what
put the visuals CLI in the agent's hands.

| Row | Observed |
| --- | --- |
| Profiles opt-in surface | Migration seeds exactly two profiles (Claude Code, Codex) and `seedLocalVisuals` flips both — a Pi chat needs a person-created profile: `POST /api/v1/agent-profiles {"name":"Pi (local)","launcher_id":"pi","visuals_enabled":true}` → `201 … "visuals_enabled":true`; editor toggle `switch "Can show diagrams" [checked]`, table tag `status "Can publish diagrams and file trees into the chat (Shows)"` |
| First run refused, honestly | Before the fix below, every `communication visuals publish` in a real turn failed and the agent told the truth ("No turn-scoped token file exists … no token mint" in its own transcript). The worker's `startVisualsTurn` had never minted: `localEnv` set no `COMMUNICATION_VISUALS_URL` for the in-process worker, so `VisualsConfig.enabled()` answered off and the profile flag seeded on meant nothing on this mode — the ADR's "local opts in" promise was half-wired |
| The fix | `cmd/communication/local.go` `localEnv` now sets `COMMUNICATION_VISUALS_URL` to the run's loopback public URL (the same server the browser uses); pinned by an added row in `TestLocalEnvIsTheTable`. After rebuild: `visuals_tokens` count 1 per live turn, and the CLI works |
| Turn 1 — publish (real Pi, folder = git repo seeded from internal/visuals) | Agent ran `communication visuals help`, `communication visuals publish --file graph.json` then `--file tree.json`; reply carried both ids: graph `01a27654-f79a-…` (revision 1, node `schema-lint` + edge `tests-schema-lint` state proposed), tree `01a27654-fc64-…` (entries validate.go/doc.go state added, relative-path refs). Shows section listed both (`20-visuals-list-1280.png`); graph drawn with the dashed proposed edge at 1280 (`21`) and in the phone dialog at 390 (`22`); tree with ADDED chips at 1280 (`23`) and 390 (`24`) |
| Turn 2 — revise | Agent ran `communication visuals get <id> > rev1.json`, edited, `communication visuals revise <id> --base 1 --file graph2.json` → `revised 01a27654-f79a-… revision 2`, exit 0; viewer header `Revision 2 of 2`, switcher options `Revision 2 (head)` + `Revision 1`, selecting Revision 1 answered `Revision 1 of 2` (`25-revision-switch-1280.png`) |
| Turn 3 — staleness | Agent added one comment line to the ref'd `validate.go`; at turn end all three revisions flipped `stale=true` in `visual_revisions`, and the UI showed the `Stale` tag on both Shows rows plus `Revision … · stale` and the footer "This view may be out of date — the agent changed files after publishing it." (`26-stale-1280.png`, `27-stale-390.png`) |
| Ctrl-C | SIGINT → exit path clean: `Sign in` process gone within seconds, port free, no postgres/pi-acp/`pi --mode rpc` child left, no visuals token file left under the agent HOME (the turn's file is removed with the turn; `find <data-dir> -perm 0400 -name '*visuals*'` → empty at shutdown) |

Not observed in this pass, still open for this ADR's item 1: the Production arm
(Claude Code / Codex via MCP), and the renderer's `<img onerror=…>` literal-text
probe (covered by unit tests only so far).
