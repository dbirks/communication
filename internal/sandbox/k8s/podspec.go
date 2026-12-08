// Package k8s is the Kubernetes launcher of ADR-0082 §8: one Pod per agent
// attempt, created by the worker that owns the attempt, with ACP riding the
// stdin/stdout of a `pods/exec` session inside it.
//
// The package holds two kinds of code. `podspec.go` and `secrets.go` are pure
// builders — they turn a launch into API objects and are testable without a
// cluster. `transporter.go` is the one implementation of `acp.Transporter` that
// talks to an API server, and `verify.go` is the in-pod sandbox verdict that
// gates every session (ADR-0019 D6: no verdict, no session).
//
// Nothing here imports the worker or the workspace package: the plan arriving at
// `Start` is the same `acp.LaunchPlan` the turn loop journalled, so what the
// pod runs and what the journal recorded stay one object.
package k8s

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Identity labels on every pod (ADR-0082 Decision 2, ADR-0092 Decision 1). The
// attempt label carries the full attempt id; the object *name* carries only its
// first 16 characters, so the audit trail can name the object without losing the
// exact attempt it belongs to. A conversation pod carries the conversation label
// instead: its name is the full id (see ConversationObjectName).
const (
	LabelAttempt      = "communication.dev/attempt"
	LabelConversation = "communication.dev/conversation"
	LabelEnvironment  = "communication.dev/environment"
	LabelManagedBy    = "app.kubernetes.io/managed-by"
	ManagedByValue    = "communication-worker"
)

// Object-naming and layout constants. The names are stable because RBAC, the
// kind script's assertions and the Secret's ownerReference all cite them.
const (
	// NamePrefix and idNameLen give `att-<attemptID-lower-16>`: a lowercase,
	// DNS-1123-safe truncation of the attempt id. 16 hex characters of a v4
	// UUID is 64 bits, so two live attempts on one worker colliding on a name is
	// not a thing that happens; the full id is on the label regardless.
	NamePrefix = "att-"
	idNameLen  = 16

	// ChatNamePrefix gives `chat-<conversationID>` for a conversation pod
	// (ADR-0092 Decision 1). Unlike the attempt name it is NOT truncated: a
	// conversation id is a UUID, so dropping every character outside [a-z0-9]
	// leaves 32 hex characters and `chat-<32hex>` stays a DNS-1123 label.
	ChatNamePrefix = "chat-"

	// EnvironmentNamePrefix gives `env-<environmentID>` for an
	// environment-preparation pod (ADR-0093, Dogfood D3): the same
	// normalisation as the conversation name — a UUID's 32 hex characters, no
	// truncation — with its own prefix, because the preparation pod is named
	// for the conversation it prepares (COMMUNICATION_ENV_PREPARE_ID), never
	// the attempt.
	EnvironmentNamePrefix = "env-"

	// ContainerName is the single container in an attempt pod.
	ContainerName = "agent"
	// InitEnv is the one-shot that copies the Secret's files into the 0700
	// attempt emptyDir as 0600 regular files (the home manifest's keyring
	// pattern: a Secret volume exposes `..data` symlinks, and the wrapper that
	// reads the environment should read 0600 files it can trust).
	InitEnv = "env"

	VolumeAttempt    = "communication-attempt"
	VolumeEnvSrc     = "communication-env-src"
	VolumeWorkspace  = "communication-workspace"
	VolumeToolchains = "communication-toolchains"

	// ToolchainNixPath and ToolchainDir are where the toolchain claim is
	// mounted in the agent container (ADR-0093): the node's Nix store and the
	// mise/devbox tree the prepared environment lives in. Each is mounted with
	// the path's final element as subPath, so the claim's own layout names its
	// own directories.
	ToolchainNixPath = "/nix"
	ToolchainDir     = "/toolchains"

	// AttemptDir is the emptyDir the initContainer owns; EnvDir is the 0700
	// directory it creates inside it and the in-pod wrapper reads from; and
	// EnvSrcDir is the read-only Secret volume it copies from. The emptyDir is
	// mounted one level up so the 0700 is real: an emptyDir's own root is created
	// by the kubelet, so the mode has to come from a directory this pod's
	// initContainer makes — the home manifest's keyring pattern. EnvFileDir is
	// the directory name each value is delivered under, so every launch-environment
	// entry is the file `env/<NAME>`.
	AttemptDir = "/run/attempt"
	EnvDir     = "/run/attempt/env"
	EnvSrcDir  = "/run/secrets"
	EnvFileDir = "env"

	// AttemptUID is the pod's uid/gid (ADR-0082 Decision 2), the same 10001 the
	// worker image and the home manifests run as.
	AttemptUID = 10001
	AttemptGID = 10001
	AttemptFS  = 10001

	// secretFileMode is the mode on the projected Secret files. It is group-read
	// on purpose: the projection is owned `root:root`, the kubelet only moves its
	// group to the pod's fsGroup, and the initContainer that copies it runs as the
	// attempt uid — so a 0400 here would be unreadable by the one container that
	// has to read it. The volume is a tmpfs that exists only in this attempt pod,
	// and what the agent actually reads is the 0600 copy (envFileMode).
	secretFileMode int32 = 0o440

	// envFileMode is the mode of the delivered copy the wrapper reads.
	envFileMode int32 = 0o600

	// DefaultGracePeriodSeconds is the deletion grace the launcher asks for on a
	// SIGTERM-shaped teardown; SIGKILL-shaped teardown asks for 0.
	DefaultGracePeriodSeconds = int64(5)
)

// PodCommand is the attempt pod's entrypoint: it exists only so the pod stays
// alive long enough for `pods/exec` sessions to attach (ADR-0082 Decision 2).
var PodCommand = []string{"communication", "pod-wait"}

// VerifyCommand is the in-pod sandbox probe exec'd before any ACP session
// starts. ADR-0082 Decision 3 names the same fail-closed rule as the worker's
// own startup gate.
var VerifyCommand = []string{"communication", "pod-verify"}

// safePath matches an absolute filesystem path that can be embedded in the
// initContainer's shell script and in a volumeMount without quoting trouble.
// It is deliberately narrower than "a legal POSIX path": a path with a quote,
// a space or a control character in it is refused rather than escaped, because
// this package generates a shell script from these values and the launchers'
// roots are operator configuration, not user input.
var safePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)

// safeKey matches a credential file name (an environment-variable name used as
// a Secret key and as a shell word). Secret keys and shell words share this set.
var safeKey = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// PodInput is everything the attempt pod is built from. It is data only: no
// client, no cluster, so the golden assertions in podspec_test can run
// anywhere.
type PodInput struct {
	// AttemptID identifies the attempt this pod exists for. Exactly one of
	// AttemptID, ConversationID and EnvironmentID must be set: a pod is named
	// for exactly one owner (ADR-0092 Decision 1).
	AttemptID string
	// ConversationID identifies the conversation whose chat pod this is.
	ConversationID string
	// EnvironmentID identifies the conversation an environment-preparation
	// pod prepares for (ADR-0093, Dogfood D3): the worker runs
	// `communication env-prepare` as its own sandboxed launch, so under the
	// kubernetes launcher it is its own short-lived pod, named from the plan's
	// COMMUNICATION_ENV_PREPARE_ID and carrying no attempt or conversation
	// id of its own.
	EnvironmentID string
	// Namespace is COMMUNICATION_AGENT_NAMESPACE.
	Namespace string
	// Image is COMMUNICATION_AGENT_POD_IMAGE — the worker image, which is the
	// only image carrying nono, Node and the pinned adapters.
	Image string
	// NodeName is COMMUNICATION_AGENT_POD_NODE: the node holding the workspace
	// PVC. ADR-0082 Decision 4 pins attempts to that node for v1.
	NodeName string
	// Claim is COMMUNICATION_AGENT_WORKSPACE_PVC, the claim the worker's own
	// workspace roots live on. Empty means no shared volume.
	Claim string
	// ClaimPaths are the worker's absolute roots served from Claim. Each is
	// mounted at the SAME absolute path with subPath set to its final element,
	// so every path the verified plan names resolves identically inside the pod
	// (ADR-0082 Decision 4).
	//
	// This is the ATTEMPT pod's shape and it is left empty for a conversation
	// pod: a chat pod that lived for the chat would otherwise hold every other
	// chat's clone on its filesystem, and ADR-0092 Decision 3 says the pod must
	// not have it at all. Use ClaimMounts for that case.
	ClaimPaths []string
	// ClaimMounts is the conversation pod's view of Claim: one entry per grant
	// the plan carries under a claim root, each mounted at the SAME absolute
	// path but only for the subtree the plan actually granted (ADR-0092
	// Decision 3). Attempt pods never set it. When RootClaims is set, each
	// mount's SubPath is the path relative to its own root ("" when the mount
	// IS a root), not the single-claim layout.
	ClaimMounts []ClaimMount
	// RootClaims, when set, replaces Claim with the production shape: each of
	// this worker's claim roots lives on its OWN PVC in the agent namespace
	// (COMMUNICATION_AGENT_CLAIMS), so /workspaces and /repos are separate
	// volumes. Claim must be empty (Validate refuses both). Each root gets one
	// pod volume named communication-claim-<n> (n by sorted root) from its
	// PVC, and every mount under that root uses that volume with the path
	// relative to the root — no subPath when the mount IS the root, which is
	// how an attempt pod mounts each root whole.
	RootClaims map[string]string
	// ToolchainClaim is COMMUNICATION_AGENT_TOOLCHAIN_PVC: the claim in the
	// agent namespace bound to the worker node's toolchain volume (ADR-0093).
	// When set, the pod serves /nix and /toolchains from it READ-ONLY — the
	// agent's launch plan grants those read-only for its prepared environment,
	// and uncoveredGrantPaths stops handing them an empty directory. Empty
	// leaves the launcher's behaviour unchanged: no volume, no mounts, and a
	// grant under either path still gets a pod-private emptyDir.
	ToolchainClaim string
	// LocalPaths are absolute paths that get a pod-private emptyDir at the same
	// path: nono's HOME and the self-test scratch must NOT be shared with the
	// worker (probe C-H1's refusal is per-state-root and sticky), and a grant
	// path the claim does not cover gets one too so nono never sees a grant that
	// resolves to nothing (probe C-FC3).
	LocalPaths []string
	// SandboxHome and SandboxSelfTest become container environment variables of
	// the same name. They are paths, not credentials, and the in-pod probe needs
	// them: `pods/exec` inherits the container's environment, not the worker's,
	// so `communication pod-verify` would otherwise have to guess where nono's
	// HOME and its scratch root are (ADR-0082 Decision 5's rule is that no
	// *value* of a credential ever appears in a pod spec).
	SandboxHome     string
	SandboxSelfTest string
	// EnvNames are the Secret's data keys — every launch-environment name this
	// launch carries, projected as `env/<NAME>`. Only names ever reach the pod
	// spec: an exec request or a pod spec that carried a value would put the
	// agent's credentials in apiserver audit and kubelet logs (ADR-0082 Decision 6).
	EnvNames []string
	// ExtraLabels joins the pod's labels (nil is fine).
	ExtraLabels map[string]string
	// Command overrides PodCommand. Tests and the kind script use it; the
	// worker never does.
	Command []string
}

// Validate rejects an input that would build a pod the ADR does not describe,
// or a pod spec that would carry an unquotable path into a shell script.
func (in PodInput) Validate() error {
	if ids := in.ownerIDs(); len(ids) != 1 {
		if len(ids) == 0 {
			return fmt.Errorf("sandbox/k8s: exactly one of attempt id, conversation id and environment id must be set: an id is required to name the pod")
		}
		return fmt.Errorf("sandbox/k8s: exactly one of attempt id, conversation id and environment id may be set, got %s: a pod is named for exactly one owner", strings.Join(ids, ", "))
	}
	if _, err := in.objectName(); err != nil {
		return err
	}
	if in.Namespace == "" {
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_NAMESPACE is required")
	}
	if errs := validation.IsDNS1123Label(in.Namespace); len(errs) > 0 {
		return fmt.Errorf("sandbox/k8s: namespace %q is not a DNS-1123 label: %s", in.Namespace, strings.Join(errs, ", "))
	}
	if in.Image == "" {
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_POD_IMAGE is required")
	}
	if err := checkPathList("workspace paths", in.ClaimPaths); err != nil {
		return err
	}
	if err := checkClaimMap(in.RootClaims); err != nil {
		return err
	}
	if in.Claim != "" && len(in.RootClaims) > 0 {
		return fmt.Errorf("sandbox/k8s: the shared claim %q and per-root claims %v are both set: a pod serves its roots from one layout or the other, never both", in.Claim, sortedKeys(in.RootClaims))
	}
	if err := checkPathList("local paths", in.LocalPaths); err != nil {
		return err
	}
	if err := in.checkClaimMounts(); err != nil {
		return err
	}
	// Volume roots are the paths anything else is checked against: a sandbox
	// directory outside every one of them would be reported by the probe as a
	// state that does not exist.
	volumeRoots := in.volumeRoots()
	for _, p := range []struct{ what, value string }{
		{"COMMUNICATION_SANDBOX_HOME", in.SandboxHome},
		{"COMMUNICATION_SANDBOX_SELFTEST_DIR", in.SandboxSelfTest},
	} {
		if p.value == "" {
			continue
		}
		if err := checkPathList(p.what, []string{p.value}); err != nil {
			return err
		}
		if !coveredPath(p.value, volumeRoots) {
			return fmt.Errorf("sandbox/k8s: %s points at %s, which no volume covers: the pod would report a sandbox state that does not exist", p.what, p.value)
		}
	}
	if in.grantScoped() {
		// ADR-0092 Decision 3: a conversation or environment pod carries the
		// claim only as the subtrees its own plan granted. "Mount the roots
		// whole" would hand it every other chat's clone, which is the isolation
		// this shape exists to provide, so such a pod with no grant is a refusal.
		if in.Claim != "" && len(in.ClaimMounts) == 0 {
			return fmt.Errorf("sandbox/k8s: conversation or environment pod for %q has no grant on the workspace claim: it mounts only the directories its own plan granted, never a claim root whole", in.ownerID())
		}
		if in.Claim == "" && len(in.RootClaims) == 0 && len(in.ClaimMounts) > 0 {
			return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_WORKSPACE_PVC (or COMMUNICATION_AGENT_CLAIMS) is required for the claim mounts %v", in.claimMountPaths())
		}
	}
	if in.Claim != "" && len(in.ClaimPaths) == 0 && len(in.ClaimMounts) == 0 {
		return fmt.Errorf("sandbox/k8s: claim %q names no path to mount", in.Claim)
	}
	if len(in.RootClaims) > 0 && len(in.ClaimPaths) == 0 && len(in.ClaimMounts) == 0 {
		return fmt.Errorf("sandbox/k8s: the per-root claims name no path to mount")
	}
	if in.Claim == "" && len(in.RootClaims) == 0 && len(in.ClaimPaths) > 0 {
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_WORKSPACE_PVC is required for the paths %v", in.ClaimPaths)
	}
	if len(in.RootClaims) > 0 {
		roots := in.sortedClaimRoots()
		for _, p := range in.ClaimPaths {
			if !coveredPath(p, roots) {
				return fmt.Errorf("sandbox/k8s: claim path %q is not under any per-root claim root %v: the pod has no volume that serves it", p, roots)
			}
		}
	}
	if len(in.EnvNames) == 0 {
		return fmt.Errorf("sandbox/k8s: pod for %q carries no launch environment: the plan's env is delivered whole through the per-pod Secret, so an empty name list means nothing was parsed", in.ownerID())
	}
	for _, k := range in.EnvNames {
		if !safeKey.MatchString(k) {
			return fmt.Errorf("sandbox/k8s: credential name %q is not a usable file name", k)
		}
	}
	all := append(append(volumeRoots, AttemptDir), EnvSrcDir)
	for _, p := range all {
		for _, q := range all {
			if p != q && pathWithin(q, p) {
				return fmt.Errorf("sandbox/k8s: mount %q sits inside mount %q: the attempt pod would hide one volume behind another", p, q)
			}
		}
	}
	return nil
}

// grantScoped reports whether this pod is named for something that outlives a
// single launch — a conversation (ADR-0092 Decision 3) or an
// environment-preparation pod (ADR-0093, Dogfood D3) — and so carries the claim
// only as the subtrees its own plan granted, never a claim root whole.
func (in PodInput) grantScoped() bool {
	return in.ConversationID != "" || in.EnvironmentID != ""
}

// ownerIDs lists the owner-id fields that are set, formatted for the
// exactly-one-owner refusal in Validate.
func (in PodInput) ownerIDs() []string {
	var out []string
	if in.AttemptID != "" {
		out = append(out, fmt.Sprintf("attempt id %q", in.AttemptID))
	}
	if in.ConversationID != "" {
		out = append(out, fmt.Sprintf("conversation id %q", in.ConversationID))
	}
	if in.EnvironmentID != "" {
		out = append(out, fmt.Sprintf("environment id %q", in.EnvironmentID))
	}
	return out
}

// ClaimMount is one subtree of the workspace claim a conversation pod is
// allowed to see (ADR-0092 Decision 3).
//
//	Path     the absolute path the plan grants; it is the mount path
//	SubPath  what the claim holds at it, relative to the claim root
//	ReadOnly nono's `--read` grant: the mirror, never the chat's own clone
type ClaimMount struct {
	Path     string
	SubPath  string
	ReadOnly bool
}

// checkClaimMap is the shape check of RootClaims: every root is a clean
// absolute path (it becomes a mount path) and every PVC name a non-empty
// DNS-1123 label (it is written into the pod spec as claimName).
func checkClaimMap(claims map[string]string) error {
	for _, root := range sortedKeys(claims) {
		pvc := claims[root]
		if !path.IsAbs(root) || path.Clean(root) != root || !safePath.MatchString(root) {
			return fmt.Errorf("sandbox/k8s: per-root claim root %q is not a clean absolute path of [A-Za-z0-9._/-]: a pod spec is built from it", root)
		}
		if pvc == "" {
			return fmt.Errorf("sandbox/k8s: per-root claim root %q names no PVC", root)
		}
		if errs := validation.IsDNS1123Label(pvc); len(errs) > 0 {
			return fmt.Errorf("sandbox/k8s: per-root claim PVC %q for root %s is not a DNS-1123 label: %s", pvc, root, strings.Join(errs, ", "))
		}
	}
	return nil
}

// sortedKeys is the keys of a map in sorted order, for deterministic names.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sortedClaimRoots is the RootClaims roots in sorted order: the order the
// per-root volume numbers are assigned in, so the built pod spec is
// deterministic and two pods for the same layout number their volumes alike.
func (in PodInput) sortedClaimRoots() []string {
	if len(in.RootClaims) == 0 {
		return nil
	}
	return sortedKeys(in.RootClaims)
}

// claimVolumeNameAndSubPath resolves, for a mount at p, the per-root pod volume
// that serves it and the subPath inside that volume: the deepest RootClaims
// root covering p names the volume (communication-claim-<n>, n by sorted root
// starting at 1), and the subPath is p relative to that root — "" when the
// mount IS the root, which mounts the whole claim.
func (in PodInput) claimVolumeNameAndSubPath(p string) (string, string, bool) {
	roots := in.sortedClaimRoots()
	root, ok := coveringRoot(p, roots)
	if !ok {
		return "", "", false
	}
	for i, r := range roots {
		if r == root {
			return fmt.Sprintf("communication-claim-%d", i+1), relativeClaimPath(root, p), true
		}
	}
	return "", "", false // unreachable: root came from roots
}

// relativeClaimPath is p relative to the root that serves it: the root itself
// is "" (the whole claim), a descendant is the remainder. Unlike claimSubPath
// it carries no path.Base prefix: a per-root PVC holds exactly that root's
// tree, with the root at the PVC's own directory.
func relativeClaimPath(root, p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
}

// claimVolumeRoots is the set of per-root claims this pod actually mounts:
// the covering roots of the claim paths for an attempt pod, of the claim
// mounts for a grant-scoped (conversation or environment) pod. A root nobody
// mounts gets no volume — a chat pod should not hold the bind of a claim it
// never reads.
func (in PodInput) claimVolumeRoots() map[string]bool {
	used := map[string]bool{}
	if len(in.RootClaims) == 0 {
		return used
	}
	roots := in.sortedClaimRoots()
	if in.grantScoped() {
		for _, m := range in.ClaimMounts {
			if root, ok := coveringRoot(m.Path, roots); ok {
				used[root] = true
			}
		}
		return used
	}
	for _, p := range in.ClaimPaths {
		if root, ok := coveringRoot(p, roots); ok {
			used[root] = true
		}
	}
	return used
}

// claimMountPaths is the mount-path list of ClaimMounts.
func (in PodInput) claimMountPaths() []string {
	out := make([]string, 0, len(in.ClaimMounts))
	for _, m := range in.ClaimMounts {
		out = append(out, m.Path)
	}
	return out
}

// volumeRoots is every path the claim serves plus every pod-private path: the
// set the sandbox-directory checks and the nesting check are made against. An
// attempt pod contributes its whole ClaimPaths; a grant-scoped pod
// (conversation or environment) contributes only the subtrees its ClaimMounts
// name.
func (in PodInput) volumeRoots() []string {
	if in.grantScoped() {
		// The claim roots are NOT mounted in a conversation pod, so they neither
		// cover a path nor take part in the nesting check. The toolchain mounts
		// are the pod's own in either shape, so they take part in both.
		return append(append(append([]string{}, in.LocalPaths...), in.claimMountPaths()...), in.toolchainMountPaths()...)
	}
	return append(append(append([]string{}, in.ClaimPaths...), in.LocalPaths...), in.toolchainMountPaths()...)
}

// toolchainMountPaths is what the toolchain claim serves (ADR-0093): /nix and
// /toolchains. Without a claim nothing is contributed — the paths are then
// neither covered by a volume nor part of the nesting check, and a grant under
// one of them falls through to a pod-private emptyDir as before.
func (in PodInput) toolchainMountPaths() []string {
	if in.ToolchainClaim == "" {
		return nil
	}
	return []string{ToolchainNixPath, ToolchainDir}
}

// checkClaimMounts refuses a mount the kubelet could not honour: the mount path
// has to be the plan's own clean absolute path, and the subPath a clean
// relative path inside the claim — a `..` in it would let one chat mount its
// way out of its own directory.
func (in PodInput) checkClaimMounts() error {
	if err := checkPathList("claim mount paths", in.claimMountPaths()); err != nil {
		return err
	}
	for _, m := range in.ClaimMounts {
		if m.Path == "" {
			return fmt.Errorf("sandbox/k8s: a claim mount has no path")
		}
		if len(in.RootClaims) > 0 {
			// Per-root claims compute the subPath themselves, so the check is an
			// equality: the subPath must be exactly the path the mount's own PVC
			// serves it at ("" when the mount IS a root). A wrong subPath would
			// let one chat mount another chat's directory from the same volume.
			wantName, wantSub, ok := in.claimVolumeNameAndSubPath(m.Path)
			if !ok {
				return fmt.Errorf("sandbox/k8s: claim mount %q is not under any per-root claim root: the pod has no volume that serves it", m.Path)
			}
			if m.SubPath != wantSub {
				return fmt.Errorf("sandbox/k8s: claim mount %q has subPath %q, but %s serves it at %q: a wrong subPath would let one chat read another's directory", m.Path, m.SubPath, wantName, wantSub)
			}
			continue
		}
		if m.SubPath == "" || path.IsAbs(m.SubPath) || path.Clean(m.SubPath) != m.SubPath || m.SubPath == "." {
			return fmt.Errorf("sandbox/k8s: claim mount %q has subPath %q, which is not a clean relative path inside the claim", m.Path, m.SubPath)
		}
		for _, seg := range strings.Split(m.SubPath, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return fmt.Errorf("sandbox/k8s: claim mount %q has subPath %q that escapes the claim", m.Path, m.SubPath)
			}
			if !safePath.MatchString("/" + seg) {
				return fmt.Errorf("sandbox/k8s: claim mount %q has subPath %q outside [A-Za-z0-9._-]", m.Path, m.SubPath)
			}
		}
	}
	return nil
}

func checkPathList(what string, paths []string) error {
	for _, p := range paths {
		if !safePath.MatchString(p) || !path.IsAbs(p) || path.Clean(p) != p {
			return fmt.Errorf("sandbox/k8s: %s %q is not a clean absolute path of [A-Za-z0-9._/-]: a pod spec and an init script are built from it", what, p)
		}
	}
	return nil
}

// ownerID is the id that names this pod: the conversation id for a conversation
// pod, the environment id for an environment-preparation pod, the attempt id
// for an attempt pod.
func (in PodInput) ownerID() string {
	if in.ConversationID != "" {
		return in.ConversationID
	}
	if in.EnvironmentID != "" {
		return in.EnvironmentID
	}
	return in.AttemptID
}

// objectName is the single place a PodInput becomes an object name: the pod and
// its Secret share it (Validate has already refused an input with more than one
// or no id set).
func (in PodInput) objectName() (string, error) {
	if in.ConversationID != "" {
		return ConversationObjectName(in.ConversationID)
	}
	if in.EnvironmentID != "" {
		return EnvironmentObjectName(in.EnvironmentID)
	}
	return ObjectName(in.AttemptID)
}

// ObjectName is `att-<attemptID-lower-16>`: the name of BOTH the attempt pod and
// its per-attempt Secret (distinct kinds may share a name, and sharing one makes
// the ownerReference relationship obvious in `kubectl get`).
func ObjectName(attemptID string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(attemptID))
	if id == "" {
		return "", fmt.Errorf("sandbox/k8s: an attempt id is required to name the attempt pod")
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	id = strings.Trim(b.String(), "-")
	if id == "" {
		return "", fmt.Errorf("sandbox/k8s: attempt id %q carries no name-safe characters", attemptID)
	}
	if len(id) > idNameLen {
		id = strings.Trim(id[:idNameLen], "-")
	}
	name := NamePrefix + id
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return "", fmt.Errorf("sandbox/k8s: pod name %q is not a DNS-1123 label: %s", name, strings.Join(errs, ", "))
	}
	return name, nil
}

// ConversationObjectName is `chat-<conversationID>` with every character
// outside [a-z0-9] dropped and NO truncation: a conversation id is a UUID, so
// the full 32 hex characters survive and `chat-<32hex>` stays a DNS-1123
// label. Unlike the attempt name there is nothing to collide — the id itself is
// unique — so the name and the label both carry the whole id.
func ConversationObjectName(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	var b strings.Builder
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("sandbox/k8s: conversation id %q carries no name-safe characters", id)
	}
	name := ChatNamePrefix + b.String()
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return "", fmt.Errorf("sandbox/k8s: pod name %q is not a DNS-1123 label: %s", name, strings.Join(errs, ", "))
	}
	return name, nil
}

// EnvironmentObjectName is `env-<environmentID>` with the same normalisation as
// ConversationObjectName: every character outside [a-z0-9] dropped and no
// truncation, so a UUID becomes `env-<32hex>` and the name stays a DNS-1123
// label. The preparation pod is short-lived and named for the conversation it
// prepares (COMMUNICATION_ENV_PREPARE_ID), never the attempt.
func EnvironmentObjectName(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	var b strings.Builder
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("sandbox/k8s: environment id %q carries no name-safe characters", id)
	}
	name := EnvironmentNamePrefix + b.String()
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return "", fmt.Errorf("sandbox/k8s: pod name %q is not a DNS-1123 label: %s", name, strings.Join(errs, ", "))
	}
	return name, nil
}

// LabelValue keeps an attempt id inside the 63-character, alphanumeric-edged
// label-value rule while remaining the full id for any id the store issues
// today (a 36-character UUID fits unchanged).
func LabelValue(attemptID string) string {
	v := strings.ToLower(strings.TrimSpace(attemptID))
	if len(v) <= 63 {
		return v
	}
	return v[:63]
}

// Pod builds the attempt pod: one container running the pod-wait entrypoint, no
// service-account token, no service links, no capabilities, and the credential
// initContainer in front of it.
func (in PodInput) Pod() (*corev1.Pod, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	name, err := in.objectName()
	if err != nil {
		return nil, err
	}
	command := in.Command
	if len(command) == 0 {
		command = PodCommand
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: in.Namespace,
			Labels:    in.labels(),
		},
		Spec: corev1.PodSpec{
			// One attempt, one pod, never restarted: a restart would run a second
			// agent under an already-answered attempt (ADR-0082 Decision 2).
			RestartPolicy:                 corev1.RestartPolicyNever,
			NodeName:                      in.NodeName,
			AutomountServiceAccountToken:  boolPtr(false),
			EnableServiceLinks:            boolPtr(false),
			TerminationGracePeriodSeconds: int64Ptr(DefaultGracePeriodSeconds),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: boolPtr(true),
				RunAsUser:    int64Ptr(AttemptUID),
				RunAsGroup:   int64Ptr(AttemptGID),
				FSGroup:      int64Ptr(AttemptFS),
				SeccompProfile: &corev1.SeccompProfile{
					// RuntimeDefault is what the research §1 shows to allow the
					// landlock + seccomp syscalls nono needs.
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
				// ADR-0094: the pod's ephemeral ports are exactly the range the
				// agent's nono profile grants on loopback, so a test's
				// listen(":0") lands on a port the sandbox lets it connect to.
				// ip_local_port_range is a namespaced safe sysctl.
				Sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: LoopbackPortRangeValue()}},
			},
			InitContainers: []corev1.Container{in.envInit()},
			Containers: []corev1.Container{{
				Name:            ContainerName,
				Image:           in.Image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         command,
				Env:             in.env(),
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: boolPtr(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				VolumeMounts: in.agentMounts(),
			}},
			Volumes: in.volumes(),
		},
	}
	return pod, nil
}

// secretName is the pod name; an unnameable id yields no volume secret and
// Validate has already refused that input.
func (in PodInput) secretName() string {
	name, err := in.objectName()
	if err != nil {
		return ""
	}
	return name
}

// env is the container environment: the two sandbox directory variables, and
// nothing else. The session's own environment is built from scratch by the exec
// script (SessionCommand), which is why the pod spec carries no PATH or HOME.
func (in PodInput) env() []corev1.EnvVar {
	var out []corev1.EnvVar
	if in.SandboxHome != "" {
		out = append(out, corev1.EnvVar{Name: "COMMUNICATION_SANDBOX_HOME", Value: in.SandboxHome})
	}
	if in.SandboxSelfTest != "" {
		out = append(out, corev1.EnvVar{Name: "COMMUNICATION_SANDBOX_SELFTEST_DIR", Value: in.SandboxSelfTest})
	}
	return out
}

func (in PodInput) labels() map[string]string {
	labels := map[string]string{
		LabelManagedBy: ManagedByValue,
	}
	if in.ConversationID != "" {
		labels[LabelConversation] = LabelValue(in.ConversationID)
	} else if in.EnvironmentID != "" {
		labels[LabelEnvironment] = LabelValue(in.EnvironmentID)
	} else {
		labels[LabelAttempt] = LabelValue(in.AttemptID)
	}
	for k, v := range in.ExtraLabels {
		labels[k] = v
	}
	return labels
}

func (in PodInput) volumes() []corev1.Volume {
	vols := []corev1.Volume{
		{
			Name: VolumeAttempt,
			VolumeSource: corev1.VolumeSource{
				// The 0700 is put on the directory inside this volume by the
				// initContainer; see AttemptDir.
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		{
			Name: VolumeEnvSrc,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					// The Secret carries the pod's own name (BuildSecret below), so
					// the two objects are one pair in `kubectl get`.
					SecretName:  in.secretName(),
					DefaultMode: int32Ptr(secretFileMode),
					Items:       secretItems(in.EnvNames),
				},
			},
		},
	}
	if in.Claim != "" {
		vols = append(vols, corev1.Volume{
			Name: VolumeWorkspace,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: in.Claim},
			},
		})
	}
	if len(in.RootClaims) > 0 {
		// One volume per root the pod actually mounts, named by position in the
		// sorted roots so the number is stable across every pod of this layout.
		used := in.claimVolumeRoots()
		for i, r := range in.sortedClaimRoots() {
			if !used[r] {
				continue
			}
			vols = append(vols, corev1.Volume{
				Name: fmt.Sprintf("communication-claim-%d", i+1),
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: in.RootClaims[r]},
				},
			})
		}
	}
	if in.ToolchainClaim != "" {
		vols = append(vols, corev1.Volume{
			Name: VolumeToolchains,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: in.ToolchainClaim},
			},
		})
	}
	for _, p := range in.LocalPaths {
		vols = append(vols, corev1.Volume{
			Name: localVolumeName(p),
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})
	}
	return vols
}

// secretItems lists exactly the launch-environment names, each projected into
// the volume's `env/` directory: a Secret volume that projected the whole Secret
// unchecked would put its keys wherever the kubelet chose, and the wrapper needs
// one directory it can enumerate.
func secretItems(names []string) []corev1.KeyToPath {
	items := make([]corev1.KeyToPath, 0, len(names))
	for _, n := range names {
		items = append(items, corev1.KeyToPath{Key: n, Path: EnvFileDir + "/" + n})
	}
	return items
}

// EnvSourcePath is the `env/<NAME>` file the Secret projection writes, under
// EnvSrcDir.
func EnvSourcePath(name string) string {
	return EnvSrcDir + "/" + EnvFileDir + "/" + name
}

// EnvFilePath is the `env/<NAME>` file the in-pod wrapper (`communication
// pod-exec`, ADR-0082 Decision 6) reads: the initContainer's 0600 copy under the
// 0700 EnvDir.
func EnvFilePath(name string) string {
	return EnvDir + "/" + name
}

// agentMounts is the agent container's view: the credential emptyDir plus one
// mount per path the claim serves and one per pod-private path.
//
// An attempt pod mounts each claim root WHOLE at its own absolute path with the
// root's last element as subPath (ADR-0082 Decision 4). A grant-scoped pod —
// conversation or environment (ADR-0092 Decision 3) — mounts only the subtrees
// its plan granted: ClaimPaths is empty there by construction, and mounting a
// root whole would put every other chat's clone inside a pod that outlives the
// chat.
func (in PodInput) agentMounts() []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{{
		Name:      VolumeAttempt,
		MountPath: AttemptDir,
		// Read-only: the agent's environment is an input, and a session that could
		// rewrite its own delivered values could rewrite the next exec's view of
		// them.
		ReadOnly: true,
	}}
	if in.grantScoped() {
		for _, m := range in.ClaimMounts {
			name := VolumeWorkspace
			if len(in.RootClaims) > 0 {
				// The root is a Validate-time invariant (checkClaimMounts), so
				// the lookup cannot miss here.
				name, _, _ = in.claimVolumeNameAndSubPath(m.Path)
			}
			mounts = append(mounts, corev1.VolumeMount{
				Name:      name,
				MountPath: m.Path,
				SubPath:   m.SubPath,
				ReadOnly:  m.ReadOnly,
			})
		}
	} else {
		for _, p := range in.ClaimPaths {
			if len(in.RootClaims) > 0 {
				// Each root whole from its OWN claim: no subPath when the mount
				// IS the root, the relative path when it is under one.
				name, sub, _ := in.claimVolumeNameAndSubPath(p)
				mounts = append(mounts, corev1.VolumeMount{
					Name:      name,
					MountPath: p,
					SubPath:   sub,
				})
				continue
			}
			mounts = append(mounts, corev1.VolumeMount{
				Name:      VolumeWorkspace,
				MountPath: p,
				SubPath:   path.Base(p),
			})
		}
	}
	// The prepared environment (ADR-0093) is read-only input for every pod but
	// one: an agent or attempt pod that could rewrite /nix or the mise tree
	// could poison the next environment prepared on the node. An
	// environment-preparation pod (EnvironmentID set, ADR-0093 Dogfood D3) is
	// the node's single installer — it is the one pod that installs into /nix
	// and /toolchains — so its toolchain mounts are read-write and every other
	// pod's stay read-only.
	toolchainReadOnly := in.EnvironmentID == ""
	for _, p := range in.toolchainMountPaths() {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      VolumeToolchains,
			MountPath: p,
			SubPath:   path.Base(p),
			ReadOnly:  toolchainReadOnly,
		})
	}
	for _, p := range in.LocalPaths {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      localVolumeName(p),
			MountPath: p,
		})
	}
	return mounts
}

// envInit is the home manifest's keyring pattern: copy the projected Secret
// files into the 0700 attempt directory as 0600 regular files, so nothing in the
// launch path reads through a `..data` symlink and so the delivered environment
// is a set of files the agent's own uid owns. The name list is the only thing
// rendered into the script — never a value.
func (in PodInput) envInit() corev1.Container {
	return corev1.Container{
		Name:            InitEnv,
		Image:           in.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sh", "-ec"},
		Args:            []string{envCopyScript(in.EnvNames)},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             boolPtr(true),
			RunAsUser:                int64Ptr(AttemptUID),
			RunAsGroup:               int64Ptr(AttemptGID),
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: VolumeEnvSrc, MountPath: EnvSrcDir, ReadOnly: true},
			{Name: VolumeAttempt, MountPath: AttemptDir},
		},
	}
}

// envCopyScript is the initContainer body. It fails (non-zero) on a missing
// file: a launch whose environment did not arrive must not start an agent that
// will fail confusingly mid-turn. It names files only — a value never passes
// through this shell.
func envCopyScript(names []string) string {
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	var b strings.Builder
	b.WriteString("set -e\numask 077\n")
	fmt.Fprintf(&b, "mkdir -p '%s'\nchmod 700 '%s'\n", EnvDir, EnvDir)
	for _, n := range sorted {
		fmt.Fprintf(&b, "cp '%s' '%s'\n", EnvSourcePath(n), EnvFilePath(n))
		fmt.Fprintf(&b, "chmod %o '%s'\n", envFileMode, EnvFilePath(n))
	}
	return b.String()
}

// localVolumeName derives a DNS-1123 volume name from an absolute path.
func localVolumeName(p string) string {
	name := "local-" + strings.NewReplacer("/", "-", "_", "-", ".", "-").Replace(strings.TrimPrefix(p, "/"))
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	name = strings.Trim(name, "-")
	if len(name) > 63 {
		name = strings.Trim(name[:63], "-")
	}
	return name
}

// pathWithin reports whether child sits under parent (both clean, absolute).
func pathWithin(parent, child string) bool {
	if parent == "/" {
		return child != "/"
	}
	return strings.HasPrefix(child, parent+"/")
}

// coveredPath reports whether p sits at or under one of roots.
func coveredPath(p string, roots []string) bool {
	for _, r := range roots {
		if p == r || pathWithin(r, p) {
			return true
		}
	}
	return false
}

// LoopbackPortFirst and LoopbackPortLast bound an agent pod's ephemeral port
// range (ADR-0094); the worker grants the same range on loopback in the chat's
// nono profile.
const (
	LoopbackPortFirst = 40000
	LoopbackPortLast  = 40999
)

// LoopbackPortRangeValue is the ip_local_port_range sysctl value.
func LoopbackPortRangeValue() string {
	return fmt.Sprintf("%d %d", LoopbackPortFirst, LoopbackPortLast)
}

func boolPtr(b bool) *bool    { return &b }
func int32Ptr(i int32) *int32 { return &i }
func int64Ptr(i int64) *int64 { return &i }
