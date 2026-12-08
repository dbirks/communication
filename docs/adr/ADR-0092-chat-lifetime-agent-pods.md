# ADR-0092 — One agent pod per chat, living for the chat

- **Date:** 2026-12-08
- **Status:** Accepted (owner goal "Dogfood", 2026-12-08: "a different container in Kubernetes for each one of the
  agents")
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0082 (run modes; per-attempt pods over `pods/exec`), ADR-0091 (a chat's own clone), ADR-0035
  (egress), ADR-0019 D6 (no unverified fallback), ADR-0093 (environments). Research:
  `~/.cache/pi-orch/communication/research/{pod-code,pod-relax,pod-isolation,pods}.md`.

## Context

ADR-0082 built a `kubernetes` launcher: the worker creates one locked-down pod per agent attempt from the worker
image, pinned to its node, and drives ACP over `pods/exec` stdio with nono inside the pod. It has never carried a
real agent turn, it creates a pod per attempt (too slow and stateless for a chat), and it mounts the worker's whole
workspace volume, so a pod sees every other chat's files and the shared mirror's write paths stay the boundary.

## Decision

1. **Chats get one pod per conversation.** The first turn of a chat creates the pod
   (`communication.dev/conversation=<id>`); later turns exec into the same pod and reuse its live ACP session. Runs
   keep ADR-0082's per-attempt pods.
2. **Lifetime.** The pod is deleted after an idle timeout with no turn (default 30 min,
   `COMMUNICATION_AGENT_POD_IDLE`), when the chat is archived, or when its worker shuts down. A worker that starts
   deletes chat pods it does not own a live binding for (label selector), so nothing leaks.
3. **Per-chat volume.** The pod mounts only its own conversation directory of the workspaces volume
   (`subPath: conversation/<id>`, at the same absolute path the plan uses), and the project's mirror **read-only**
   (alternates, ADR-0091). It never sees another chat's directory. Same node as the worker (`nodeName`; volumes are
   RWO local-path).
4. **Resume.** A pod that dies mid-chat (eviction, node restart, idle timeout) ends its turn as `interrupted`; the next
   turn creates a new pod, re-clones and resumes the chat branch parked in the mirror (ADR-0091 D5). Uncommitted work
   in the old clone is kept if the conversation directory survived, otherwise lost and said so in the chat.
5. **What nono keeps inside the pod:** the egress allowlist (flannel enforces no NetworkPolicy, so nono's proxy stays
   the network boundary), the read-only toolchain grants (ADR-0093), and read-write on the chat directory. The
   per-path mirror commit grants and the "other chats" separation are dropped there: the pod boundary provides them.
6. **Pod security:** `automountServiceAccountToken: false`, uid/gid 10001, `runAsNonRoot`, `drop: [ALL]`,
   `allowPrivilegeEscalation: false`, `RuntimeDefault` seccomp, no hostPath except ADR-0093's node toolchain cache.
   Credentials per chat in a Secret owned by the pod (ADR-0082 D5). Asserted by a unit test on the rendered spec.
7. **Fail closed.** If the pod cannot be created or its sandbox verdict fails, the turn fails with the reason. There is
   no fallback to a local child.

## Consequences
- Turn 1 of a chat pays pod creation (seconds) once; later turns are as fast as today.
- Chat isolation becomes a pod boundary plus nono for egress. A runc container still shares the kernel; gVisor is
  the next step before this is offered to other teams.

## Verification
- kind (CI): a real pi chat turn runs in its own pod; a second turn reuses it; deleting the pod and sending a turn
  resumes the branch; idle timeout deletes it; the rendered spec has no token and drops all capabilities.
- Production: `kubectl get pods -l communication.dev/conversation` shows one pod per active chat.

## Implementation notes (2026-12-08)

- **Pod lifetime is the live session's.** A chat pod lives as long as the ACP session the turn loop keeps for
  the chat (idle timeout `COMMUNICATION_AGENT_POD_IDLE`, worker shutdown). Claude Code and Codex keep their
  process between turns, so their chats keep one pod. pi-acp exits cleanly after every turn (observed in the
  lab and in kind run 48066137759), so a pi chat gets a fresh pod per turn on the same chat volume; the turn
  resumes from the clone and the parked branch exactly as after an eviction (Decision 4). The unit a session was launched
  into (HOME, policy file, tree, materialized secrets) lives as long as that session: a turn that ends with its
  harness still live captures the tree and leaves the unit in place, and closing the session (idle, shutdown,
  process exit, agent switch, failed turn) releases it. Until 2026-12-08 the unit was released at every turn end,
  under the live harness, which ended production chat 01a25616's pod with the turn. Secrets stay materialized for
  the session's life, which is no wider than before: the live harness already holds them in its environment. Reusing a pod across
  harness processes would need each launch's environment delivered to a running pod (today the pod's Secret is
  copied once by the init container); that is not built.
- **Startup sweep.** A starting worker deletes every pod labelled
  `app.kubernetes.io/managed-by=communication-worker` in its agent namespace before it claims a turn. v1 runs one
  worker per agent namespace; a second worker there would need pods labelled by owner first.
- **Storage on Talos.** The agent namespace's PVs are `hostPath` PVs pointing at the worker's local-path
  directories. A `local` PV is mounted by the kubelet inside its own container on Talos, where the path is an
  empty stand-in (production chat 01a255c5 saw empty workspaces and no nono profile).
- **Whole-claim mounts on Talos (deviation from Decision 3).** Talos's kubelet resolves `subPath` in its own
  container, so a per-chat subPath of a hostPath PV is an empty directory there (reproduced with a debug pod;
  the worker's own `/nix` subPath sits in that container's overlay, not the PVC's directory). With
  `COMMUNICATION_AGENT_WHOLE_CLAIMS=1` a chat or environment pod mounts each per-root claim it needs whole, and
  nono's Landlock grants in the pod — kept on purpose — confine the agent to its own chat's paths, the same
  boundary the local launcher has. The pod still adds its own namespaces, no service-account token, dropped
  capabilities and its own credentials. The per-chat subPath shape returns once the node mounts
  `/var/lib/local-path-provisioner` into the kubelet (a Talos `kubelet.extraMounts` change, which affects every
  workload on the node and is the operator's call).
