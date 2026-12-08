package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Manager prepares mirrors, worktrees and exclusions for one worker process.
// It is safe for concurrent use: mirror mutations are serialized per mirror
// (probe G10), and the manager holds no per-workspace state — the persisted
// workspace_repos row is.
type Manager struct {
	// WorkspaceRoot is the `workspaces` storage root (already measured).
	WorkspaceRoot string
	// ReposRoot is the `repos` storage root — the mirror tree (V5b: measured
	// separately from the workspace tree even when they share a device).
	ReposRoot string
	// Git runs the git commands; nil uses a default Runner.
	Git *Runner
	// AllowFileGitURLs (audit F6) admits `file://` repository URLs for this
	// manager's mirror clone/fetch. Default false — the zero value refuses —
	// so a Manager built without threading the setting cannot clone a file://
	// URL. The worker process sources it from its own
	// COMMUNICATION_ALLOW_FILE_GIT_URLS (the same variable the API replica
	// and the M2 Workspace gate read), so a deployment says it once per
	// process, never per call site.
	AllowFileGitURLs bool
	// Locks serializes per-mirror mutations.
	locks *mirrorLocks
}

// FileGitURLRefusal is the sentence every file:// gate answers with — the M2
// conversation-workspace note and this package's prepare error share it verbatim
// so an operator grepping one string finds every gate (audit F6).
const FileGitURLRefusal = "file:// repository URLs are disabled on this worker; set COMMUNICATION_ALLOW_FILE_GIT_URLS=true for local development"

// NewManager validates the two roots and returns a Manager. Both roots must be
// absolute, `..`-free and outside the temp tree (ADR-0017 D5).
func NewManager(workspaceRoot, reposRoot string, runner *Runner) (*Manager, error) {
	for kind, root := range map[string]string{RootKindWorkspaces: workspaceRoot, RootKindRepos: reposRoot} {
		if err := checkAbsoluteNoDotDot(root); err != nil {
			return nil, fmt.Errorf("workspace: %s root: %w", kind, err)
		}
		if err := RefuseTempPath(root); err != nil {
			return nil, err
		}
	}
	if runner == nil {
		runner = &Runner{}
	}
	return &Manager{WorkspaceRoot: workspaceRoot, ReposRoot: reposRoot, Git: runner, locks: newMirrorLocks()}, nil
}

// NewReadManager returns a Manager for the operations that only ever read a
// checkout — HeadCommit and Status run `git -C <checkout>` and never touch the
// mirror root, which is exactly what a node-boundary capture reads after the
// fact (ADR-0017 D8: the proof is a ref read, never an exit status). The
// boundary capture in internal/worker needs that pair without being handed the
// mirror root, and a Manager whose ReposRoot is empty cannot serve any of the
// mirror-writing operations — Prepare, mirror fetches and Measure all fail on
// the empty root, so the narrowed capability is structural, not a convention.
func NewReadManager(workspaceRoot string) (*Manager, error) {
	if err := checkAbsoluteNoDotDot(workspaceRoot); err != nil {
		return nil, fmt.Errorf("workspace: %s root: %w", RootKindWorkspaces, err)
	}
	if err := RefuseTempPath(workspaceRoot); err != nil {
		return nil, err
	}
	return &Manager{WorkspaceRoot: workspaceRoot, ReposRoot: "", Git: &Runner{}, locks: newMirrorLocks()}, nil
}

// Measure returns the identity of both configured storage roots, keyed by root
// kind. Case 20's honest-loss arm depends on these two being distinct rows.
func (m *Manager) Measure() (map[string]Volume, error) {
	out := make(map[string]Volume, 2)
	for kind, root := range map[string]string{RootKindWorkspaces: m.WorkspaceRoot, RootKindRepos: m.ReposRoot} {
		v, err := MeasureVolume(kind, root)
		if err != nil {
			return nil, err
		}
		out[kind] = v
	}
	return out, nil
}

// RepoSpec is one repository of a project as the caller knows it.
type RepoSpec struct {
	// RepositoryID is the repositories.id — a uuid, used only for the
	// returned row (it never names a directory).
	RepositoryID string
	// Name is the directory component (safeName).
	Name string
	// GitURL is the upstream clone URL (may name a local path).
	GitURL string
	// DefaultBranch is the ref to base the run branch on; empty means the
	// mirror's HEAD.
	DefaultBranch string
	// BaseCommit (ADR-0053) is the pinned starting base for the scope branch:
	// a commit identity the run snapshotted at creation (runs.repo_snapshot)
	// — normally the thread branch's recorded head. Non-empty, the scope
	// branch is created from EXACTLY this commit and a mirror that does not
	// contain it refuses the prepare (infra, never a guess); empty keeps
	// today's default-branch startPoint. An already-existing run ref always
	// resumes from itself, pin or not (ADR-0017 D1).
	BaseCommit string
	// Token (ADR-0061) is the repository's GitHub credential, resolved by the
	// worker before the prepare. Empty is anonymous — today's behaviour.
	// It rides the mirror clone/fetch environment only, via the
	// token-free credential helper mirrorCredentialEnv installs: never
	// logged, never in argv, never written into the mirror's config (the
	// remote URL stays exactly the token-free GitURL), never part of an
	// error string. The worktree that links into the mirror inherits
	// nothing.
	Token string
}

// PreparedRepo is the persisted half of one workspace repository: the four
// paths a policy is built from, plus the ref facts.
type PreparedRepo struct {
	RepositoryID  string
	Name          string
	CheckoutPath  string
	MirrorPath    string
	MirrorVolume  string
	AdminDir      string
	RunRef        string
	BaseCommit    string
	HeadCommit    string
	ExcludedPaths []string
	// Standalone is true when the checkout was prepared in mode "clone"
	// (ADR-0091): the checkout owns a `.git` DIRECTORY, reads history through
	// `objects/info/alternates` from the read-only mirror, and needs no mirror
	// write grant for git to work. False is the linked-worktree layout, whose
	// index/HEAD/refs live inside the mirror.
	Standalone bool
	// MirrorCreated is true when this call built the mirror, false when it
	// fetched an existing one. Drives repository.mirror_updated's mirror_kind.
	MirrorCreated bool
	// FetchDurationMS is the observed fetch/add time, for the same event.
	FetchDurationMS int64
}

// PrepareRequest is one workspace's worth of work.
type PrepareRequest struct {
	// ScopeKind / ScopeID name the tree; ScopeID is a canonical uuid.
	ScopeKind string
	ScopeID   string
	// ProjectID scopes the mirrors (never shared across projects).
	ProjectID string
	// WorkspaceVolumeID / MirrorVolumeID are the worker's current measurements
	// for the two roots; a workspace may not bind to an unmeasured volume.
	WorkspaceVolumeID string
	MirrorVolumeID    string
	// Repos are the project's repositories, in a stable order.
	Repos []RepoSpec
	// ExcludedPaths are the relative paths (per repository) the worker declares
	// must stay out of git: APM-generated trees and materialized secret files.
	// They land in <mirror>/info/exclude (X2) and in workspace_repos.
	// excluded_paths, which the checkpoint and artifact paths filter again.
	ExcludedPaths []string
	// Mode is "worktree" (the default) or "clone" — ADR-0010 D5's escape
	// hatch for an untrusted co-tenant, which clones from the mirror instead
	// of linking to it.
	Mode string
}

// PreparedWorkspace is the outcome of Prepare: the layout plus every repo.
type PreparedWorkspace struct {
	Layout Layout
	Repos  []PreparedRepo
	// WorkspaceVolume is the identity this prepare *observed* for the workspaces
	// root. ADR-0017 D3 requires the claim's volume identity and the current
	// measurement to agree; the only way to know they agreed is to keep the
	// measurement that was compared, because a later re-measure can differ.
	WorkspaceVolume string
	// MirrorVolume is the same for the repos root (probe V5b: the two roots share
	// a device and differ only by inode, so one number cannot stand for both).
	MirrorVolume string
}

// ErrVolumeUnknown reports a prepare request that did not carry a measured
// volume identity for one of the two roots. No M3 workspace may bind to an
// unknown volume (migration 00004's comment on exactly this).
var ErrVolumeUnknown = errors.New("workspace: volume identity not measured")

// Prepare creates or reuses the workspace tree and one linked worktree per
// repository, in the order ADR-0017 D4 states:
//
//	mirror create-or-fetch → git worktree add -b <scope>/<name> →
//	read the real admin dir back (`rev-parse --absolute-git-dir`, G1b/G1c) →
//	pre-create <mirror>/logs/refs/heads/<scope>/ (P7) →
//	establish exclusions in <mirror>/info/exclude (X2/X4) →
//	declare the tree's shape (AssertNothingBut, C-GRANT2).
//
// It is idempotent: a re-run on a killed attempt reuses the existing worktree
// rather than failing on `already registered`, because a killed prepare can
// leave a half-added worktree behind and the next attempt must not be wedged.
func (m *Manager) Prepare(ctx context.Context, req PrepareRequest) (*PreparedWorkspace, error) {
	if req.WorkspaceVolumeID == "" || req.MirrorVolumeID == "" {
		return nil, ErrVolumeUnknown
	}
	mode := req.Mode
	if mode == "" {
		mode = "worktree"
	}
	if mode != "worktree" && mode != "clone" {
		return nil, fmt.Errorf("workspace: mode %q is not worktree or clone", mode)
	}
	layout, err := LayoutOf(m.WorkspaceRoot, req.ScopeKind, req.ScopeID)
	if err != nil {
		return nil, err
	}
	if err := layout.Ensure(""); err != nil {
		return nil, err
	}
	if err := layout.AssertNothingBut(); err != nil {
		return nil, err
	}

	// The identities the caller presented are echoed back rather than
	// re-measured: the claim was made against *these* numbers, and a
	// workspace.prepared event carrying a digest from a later measurement would
	// compare volumes that were never compared (probe V3: two named volumes can
	// share a device, so the digest is the only thing that identifies which one).
	out := &PreparedWorkspace{Layout: layout, WorkspaceVolume: req.WorkspaceVolumeID, MirrorVolume: req.MirrorVolumeID}
	for _, spec := range req.Repos {
		repo, err := m.prepareRepo(ctx, req, layout, spec, mode)
		if err != nil {
			return nil, err
		}
		out.Repos = append(out.Repos, *repo)
	}
	if err := layout.AssertNothingBut(); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *Manager) prepareRepo(ctx context.Context, req PrepareRequest, layout Layout, spec RepoSpec, mode string) (*PreparedRepo, error) {
	mirror, err := MirrorFor(m.ReposRoot, req.ProjectID, spec.Name)
	if err != nil {
		return nil, err
	}
	mirror.VolumeID = req.MirrorVolumeID
	checkout := filepath.Join(layout.Repos, spec.Name)
	started := time.Now()

	var mirrorCreated bool
	err = m.locks.withMirror(mirror.Path, func() error {
		created, ferr := m.ensureMirror(ctx, mirror, spec)
		if ferr != nil {
			return ferr
		}
		mirrorCreated = created
		if ferr := linkRefNamespace(ctx, m.Git, mirror, req.ScopeID); ferr != nil {
			return ferr
		}
		if ferr := m.ensureCheckout(ctx, mirror, req.ScopeID, spec, checkout, mode); ferr != nil {
			return ferr
		}
		return declareExclusions(ctx, m.Git, mirror, checkout, req.ExcludedPaths)
	})
	if err != nil {
		return nil, err
	}

	// The admin dir is read back, never constructed. Probe G1: two worktrees
	// of one repository get `worktrees/backend` and `worktrees/backend1`, and
	// G1b falsified the mechanism ADR-0017 D4 named (`git worktree list
	// --porcelain` emitted no `gitdir:` line at all on git 2.56.0 and 2.39.5).
	// G1c confirms `rev-parse --absolute-git-dir` and the worktree's own .git
	// file agree, so that is the read-back — and if it ever answers nothing,
	// the commit grant would have no path to name (the failure C-P3 measured),
	// which is why an empty answer is fatal here rather than empty.
	adminDir, err := m.Git.Stdout(ctx, checkout, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, fmt.Errorf("workspace: read back the git dir of %s: %w", checkout, err)
	}
	adminDir = strings.TrimSpace(firstLine(adminDir))
	if err := checkAbsoluteNoDotDot(adminDir); err != nil {
		return nil, fmt.Errorf("workspace: admin dir of %s: %w", checkout, err)
	}
	base, err := m.Git.Stdout(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("workspace: base commit of %s: %w", checkout, err)
	}
	head, err := m.Git.Stdout(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("workspace: head commit of %s: %w", checkout, err)
	}
	// The exclusion set for the row is the declared set, which
	// declareExclusions has already proven git honors (per path, with
	// `check-ignore -q`) — an exclusion git does not honor is a failed prepare
	// (ADR-0017 D3's `exclusion_failed`), never a row claiming protection that
	// is not there.
	excluded := declared(req.ExcludedPaths)
	return &PreparedRepo{
		RepositoryID:    spec.RepositoryID,
		Name:            spec.Name,
		CheckoutPath:    checkout,
		MirrorPath:      mirror.Path,
		MirrorVolume:    req.MirrorVolumeID,
		AdminDir:        adminDir,
		RunRef:          req.ScopeID + "/" + spec.Name,
		Standalone:      mode == "clone",
		BaseCommit:      strings.TrimSpace(firstLine(base)),
		HeadCommit:      strings.TrimSpace(firstLine(head)),
		ExcludedPaths:   excluded,
		MirrorCreated:   mirrorCreated,
		FetchDurationMS: time.Since(started).Milliseconds(),
	}, nil
}

// declared normalizes a declared exclusion set: deduped, sorted, no empty or
// absolute/traversal entries (those are refused earlier by declareExclusions,
// so seeing one here would be a caller bug worth recording).
func declared(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		p = strings.TrimSuffix(strings.TrimSpace(p), "/")
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// mirrorCredentialEnv returns the exec-environment entries that hand the
// mirror's clone/fetch the repository's GitHub credential (ADR-0061): the
// token-free credential helper for https://github.com that reads the token
// from COMM_GIT_TOKEN, wired exactly the way ADR-0045 wires the push token —
// environment only. An empty token returns nil, so a repository without a
// credential keeps today's anonymous clone/fetch.
//
// The caller must apply the result to the mirror's `clone --mirror` and
// `fetch` and to nothing else: the worktree/checkout linking into the mirror
// gets no credential, the mirror's config and remote URL never see the
// token, and no error path may format this slice (the token is only ever
// delivered to git as a child-process environment entry).
func mirrorCredentialEnv(token string) []string {
	if token == "" {
		return nil
	}
	// GIT_TERMINAL_PROMPT=0 comes from the Runner's base env (gitcmd.go
	// Runner.env); GIT_CONFIG_COUNT is not set by anything else in the
	// from-scratch env, so index 0 is free — PrepareEnv is the only place
	// a GIT_CONFIG_* entry enters, and this is its only caller.
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_0=!f() { echo username=x-access-token; echo password=$COMM_GIT_TOKEN; }; f",
		"COMM_GIT_TOKEN=" + token,
	}
}

// ensureMirror creates <repos root>/<project>/<name>.git with
// `git clone --mirror` or fetches into it. It never runs `gc` (ADR-0010 D6:
// no mirror maintenance inside an attempt).
//
// When the spec carries a repository credential (ADR-0061), ONLY the two
// network-facing commands — the mirror clone and the mirror fetch — run with
// the credential in their process environment. Everything else in the
// prepare (ref work, worktree add, clone into the workspace, exclusions)
// runs on the ordinary Runner and inherits nothing.
func (m *Manager) ensureMirror(ctx context.Context, mirror Mirror, spec RepoSpec) (bool, error) {
	if !m.AllowFileGitURLs && strings.HasPrefix(spec.GitURL, "file://") {
		// Defence in depth (audit F6), checked before the mirror is even
		// stat'ed — the same rule the M2 Workspace applies to its shallow
		// clones: a file:// mirror created while the flag was on is not
		// silently fetched (the fetch talks to the same file:// remote) by a
		// worker that has since turned the flag off. Refusing here keeps both
		// network-facing commands — `clone --mirror` and `fetch origin` —
		// behind one gate, and the error is an ordinary prepare failure:
		// RunWorkspaceExecutor classifies it `infra` (not a lost-workspace
		// sentinel), exactly as a failed clone is classified today.
		return false, fmt.Errorf("workspace: clone of %s from %s refused: %s",
			spec.Name, Redact(spec.GitURL), FileGitURLRefusal)
	}
	if _, err := os.Stat(filepath.Join(mirror.Path, "HEAD")); err == nil {
		// `--git-dir` is not decoration: `git fetch <mirror> <refspec>` from
		// anywhere else means "fetch *from* the mirror into the repository at
		// the current directory", which is what git said when this was tried
		// from the worker's own checkout — `fatal: refusing to fetch into
		// branch 'refs/heads/main' checked out at …`.
		if err := m.pinFetchRefspec(ctx, mirror.Path); err != nil {
			return false, err
		}
		out, err := m.Git.RunEnv(ctx, "", mirrorCredentialEnv(spec.Token), "--git-dir="+mirror.Path, "fetch", "--quiet", "--prune", "origin")
		if err != nil {
			return false, fmt.Errorf("workspace: fetch mirror %s: %w (%s)", mirror.Path, err, Redact(out))
		}
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("workspace: inspect mirror %s: %w", mirror.Path, err)
	}
	if spec.GitURL == "" {
		return false, fmt.Errorf("workspace: mirror %s does not exist and repository %q has no clone URL", mirror.Path, spec.Name)
	}
	if err := os.MkdirAll(filepath.Dir(mirror.Path), 0o755); err != nil {
		return false, fmt.Errorf("workspace: create %s: %w", filepath.Dir(mirror.Path), err)
	}
	// A half-written mirror (killed clone) must not be reused: git reports it
	// as an existing repository while every ref inside it is missing.
	if st, err := os.Stat(mirror.Path); err == nil && st.IsDir() {
		if err := os.RemoveAll(mirror.Path); err != nil {
			return false, fmt.Errorf("workspace: clear half-written mirror %s: %w", mirror.Path, err)
		}
	}
	// The clone argv carries the token-free GitURL: the credential rides
	// the environment only (mirrorCredentialEnv), so the remote URL that
	// lands in the mirror's config can never carry it.
	if _, err := m.Git.RunEnv(ctx, "", mirrorCredentialEnv(spec.Token), "clone", "--quiet", "--mirror", spec.GitURL, mirror.Path); err != nil {
		return false, fmt.Errorf("workspace: create mirror %s from %s: %w", mirror.Path, Redact(spec.GitURL), err)
	}
	if err := m.pinFetchRefspec(ctx, mirror.Path); err != nil {
		return false, err
	}
	return true, nil
}

// mirrorFetchRefspec is the refspec that keeps a mirror refresh from eating
// the run branches.
//
// `git clone --mirror` (ADR-0017 D1's wording) sets `remote.origin.mirror=true`
// with refspec `+refs/*:refs/*`, and `git fetch --prune` (D2's update path)
// then deletes every ref the remote does not have — including
// `refs/heads/<conversation>/<repo>`, the branch D4 hands the agent as its
// commit grant. The first time this was exercised the second prepare pruned
// the first run's branch out from under its own worktree and `rev-parse HEAD`
// died with "ambiguous argument 'HEAD': unknown revision". So the mirror
// refresh owns refs/remotes/origin/* and nothing else; prune reaches no
// further than that namespace, and the run namespace is invisible to it.
const mirrorFetchRefspec = "+refs/heads/*:refs/remotes/origin/*"

func (m *Manager) pinFetchRefspec(ctx context.Context, mirrorPath string) error {
	if _, err := m.Git.Run(ctx, "", "--git-dir="+mirrorPath, "config", "--replace-all",
		"remote.origin.fetch", mirrorFetchRefspec); err != nil {
		return fmt.Errorf("workspace: pin the fetch refspec on mirror %s: %w", mirrorPath, err)
	}
	// An absent key makes `config --unset` exit 3, which is the steady state
	// rather than a failure; re-reading is cheaper than parsing git's stderr.
	if _, err := m.Git.Run(ctx, "", "--git-dir="+mirrorPath, "config", "--unset", "remote.origin.mirror"); err == nil {
		return nil
	}
	if _, err := m.Git.Stdout(ctx, "", "--git-dir="+mirrorPath, "config", "--get", "remote.origin.mirror"); err == nil {
		return fmt.Errorf("workspace: mirror %s still has remote.origin.mirror set, which would let a prune delete the run branches", mirrorPath)
	}
	return nil
}

// linkRefNamespace pre-creates the two per-scope directories a confined
// commit needs. P7 is the reflog half (git creates reflog dirs lazily and
// cannot mkdir through a leaf-only grant); the refs half is the same failure
// shape one commit later.
func linkRefNamespace(ctx context.Context, r *Runner, mirror Mirror, scopeID string) error {
	if err := CheckScopeID(scopeID); err != nil {
		return err
	}
	for _, dir := range []string{mirror.RefsDir(scopeID), mirror.LogsRefDir(scopeID)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("workspace: pre-create %s: %w", dir, err)
		}
	}
	return nil
}

// ensureCheckout adds the linked worktree (or, in clone mode, a standalone
// clone from the mirror) on the per-scope branch.
func (m *Manager) ensureCheckout(ctx context.Context, mirror Mirror, scopeID string, spec RepoSpec, checkout, mode string) error {
	runRef := scopeID + "/" + spec.Name
	if _, err := os.Stat(filepath.Join(checkout, ".git")); err == nil {
		if !standaloneCheckout(checkout) {
			return nil // a linked worktree already prepared: an earlier attempt (or a restart) did it
		}
		// ADR-0091 D7: a standalone checkout found at prepare is a repository the
		// agent owned, and its `.git/config` is the agent's. Nothing here may read
		// it (`rev-parse`, `status`, an `ls-files` probe — anything that parses the
		// config could run the `core.fsmonitor` / `filter.*.clean` / `diff.external`
		// it names, as the worker, outside the sandbox). So park the run branch
		// through the mirror — which reads only `objects/info/alternates` in Go and
		// refuses a clone whose alternates name anything but this mirror — then drop
		// the directory and clone a fresh one, whose config the worker wrote. The
		// commit axis is untouched: the parked ref is what the resume below checks
		// out, so a crash between turns costs the dirty edits and not the history.
		if err := m.parkRunRef(ctx, PreparedRepo{CheckoutPath: checkout, MirrorPath: mirror.Path, RunRef: runRef}, runRef); err != nil {
			return err
		}
		if err := os.RemoveAll(checkout); err != nil {
			return fmt.Errorf("workspace: remove the stale clone %s before re-cloning it: %w", checkout, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("workspace: inspect %s: %w", checkout, err)
	}
	if err := os.MkdirAll(filepath.Dir(checkout), 0o755); err != nil {
		return fmt.Errorf("workspace: create %s: %w", filepath.Dir(checkout), err)
	}
	// Does this conversation already have a run branch? A *released* workspace
	// keeps its refs by design (ADR-0017 D1: the run ref persists so the next turn
	// on the same conversation continues from what the last one committed), so on
	// the second turn of any conversation the branch exists and the worktree does
	// not. `worktree add -b` cannot express that and fails with
	// "fatal: a branch named '<run-ref>' already exists", which means every
	// resumed conversation would be permanently unpreparable — a bug visible only
	// on turn two, and therefore only against a real store.
	//
	// `rev-parse --verify` is the read; the branch is either there or not, and a
	// refusal to guess is the same rule that makes startPoint reject a
	// branch-name heuristic.
	existing, hasRunRef := m.refCommit(ctx, mirror, "refs/heads/"+runRef)

	base := existing
	if !hasRunRef {
		if spec.BaseCommit != "" {
			// ADR-0053's pinned base: the run snapshotted this commit identity
			// at creation and it never moves. The mirror must contain it —
			// thread refs are local mirror state (mirrorFetchRefspec never
			// fetches them), so on another worker's fresh mirror the honest
			// answer is a named refusal, never a silent fall-back to the
			// default branch (that would move the pinned base).
			if _, ok := m.refCommit(ctx, mirror, spec.BaseCommit); !ok {
				return fmt.Errorf("workspace: pinned base commit %s for %s is not present in mirror %s (it came from a thread branch this worker does not own); the run refuses rather than move its base (ADR-0053)",
					shortSHA(spec.BaseCommit), spec.Name, mirror.Path)
			}
			base = spec.BaseCommit
		} else {
			resolved, err := m.startPoint(ctx, mirror, spec)
			if err != nil {
				return err
			}
			base = resolved
		}
	}
	if mode == "clone" {
		// ADR-0091: `--shared`, not `--no-local`. The old argv was a full object
		// copy per chat (that is what `--no-local` forces) with the mirror's path
		// as origin and no way for the agent's ordinary git to reach upstream.
		// `--shared` makes the checkout a self-contained repository — its own
		// index, refs, config and new objects — that reads existing history
		// through `objects/info/alternates` pointing into the mirror, which stays
		// read-only to the agent. Observed on git 2.56.1: the clone writes only
		// `objects/info/alternates` (no copied objects, therefore no hardlinks —
		// a hardlink would share the mirror's inode, and a write through the
		// clone path would change the mirror's copy).
		if _, err := m.Git.Run(ctx, "", "clone", "--quiet", "--shared", mirror.Path, checkout); err != nil {
			return fmt.Errorf("workspace: clone %s from mirror: %w", checkout, err)
		}
		if spec.GitURL != "" {
			// The clone's origin is the mirror path git was handed; an agent's
			// `fetch`, `push -u` and `gh pr create` must talk to the repository,
			// not to a worker-local directory (ADR-0091 D3). Credentials stay
			// env-only (ADR-0045/ADR-0061) and egress stays the profile's.
			// An empty GitURL (a mirror that outlived its row's URL, or a bare-path
			// fixture) leaves origin at the mirror: there is nothing better to name.
			if _, err := m.Git.Run(ctx, checkout, "remote", "set-url", "origin", spec.GitURL); err != nil {
				return fmt.Errorf("workspace: point origin of %s at %s: %w", checkout, Redact(spec.GitURL), err)
			}
		}
		// TODO Dogfood D1: the mirror's refs/heads also holds the run refs
		// (<scope>/<repo>) that released chats parked there (ADR-0091 D5), and the
		// clone copies every one of them in as a remote-tracking ref — a chat
		// listed thirty-six other chats' run branches in `git branch -a`. The
		// worker deletes them here, before the agent has run at all, so the only
		// thing touched is this clone's own refs. The fetch refspec stays the
		// clone default (+refs/heads/*:refs/remotes/origin/*): origin now names
		// the repository, which never holds run refs, so a later `git fetch
		// origin` cannot bring them back. (With an empty GitURL origin remains
		// the mirror path, where a manual fetch *would* re-add them — there is
		// nothing better to name, and the prune is the only protection.)
		if err := m.pruneForeignRunRefs(ctx, checkout, runRef); err != nil {
			return err
		}
		if hasRunRef {
			// A clone-mode workspace was released with its branch still in the
			// mirror (ADR-0091 D5 parked it there); the clone saw that branch as a
			// remote-tracking ref, so resume from it explicitly. `checkout <runRef>`
			// would lean on DWIM creating a local branch out of the remote-tracking
			// one — and the run ref's own name contains a slash
			// (`<scope>/<repo>`), which is exactly the shape DWIM guesses about.
			if _, err := m.Git.Run(ctx, checkout, "checkout", "-q", "-b", runRef, "refs/remotes/origin/"+runRef); err != nil {
				return fmt.Errorf("workspace: resume run branch %s in cloned %s: %w", runRef, checkout, err)
			}
			return nil
		}
		if _, err := m.Git.Run(ctx, checkout, "checkout", "-q", "-b", runRef, base); err != nil {
			return fmt.Errorf("workspace: create run branch %s: %w", runRef, err)
		}
		return nil
	}
	// `--git-dir` on the mirror is what makes worktree add work from a bare
	// repository; the alternative (`git -C <mirror> worktree add`) is the same
	// command, but the explicit form is what the probes recorded.
	//
	// `-b <ref>` only when the ref does not already exist. `git worktree add
	// <path> <existing-branch>` checks that branch out in the new worktree, which
	// is the resume; passing `-b` for a name that exists is the failure above.
	args := []string{"--git-dir=" + mirror.Path, "worktree", "add", "-q"}
	if hasRunRef {
		args = append(args, checkout, runRef)
	} else {
		args = append(args, "-b", runRef, checkout, base)
	}
	if _, err := m.Git.Run(ctx, "", args...); err != nil {
		return fmt.Errorf("workspace: add worktree %s on %s: %w", checkout, runRef, err)
	}
	return nil
}

// pruneForeignRunRefs deletes, from a fresh clone, every remote-tracking ref
// whose upstream name is a run ref — <scope>/<anything> with <scope> a canonical
// uuid — except ownRunRef, which the resume path checks out from. Upstream
// branches (main, feature/x, ...) do not carry a uuid-named first component and
// are kept.
func (m *Manager) pruneForeignRunRefs(ctx context.Context, checkout, ownRunRef string) error {
	out, err := m.Git.Stdout(ctx, checkout, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")
	if err != nil {
		return fmt.Errorf("workspace: list the remote-tracking refs of cloned %s: %w", checkout, err)
	}
	for _, line := range strings.Split(out, "\n") {
		ref := strings.TrimSpace(line)
		if ref == "" {
			continue
		}
		name := strings.TrimPrefix(ref, "refs/remotes/origin/")
		if name == ownRunRef {
			continue // this chat's own parked run ref: the resume below needs it
		}
		scope := name
		if i := strings.IndexByte(name, '/'); i >= 0 {
			scope = name[:i]
		}
		if !uuidText.MatchString(scope) {
			continue // an upstream branch, not a parked run ref
		}
		if _, err := m.Git.Run(ctx, checkout, "update-ref", "-d", ref); err != nil {
			return fmt.Errorf("workspace: delete foreign run ref %s from cloned %s: %w", ref, checkout, err)
		}
	}
	return nil
}

// refCommit reads one ref out of a mirror and reports both its commit and whether
// it exists at all. The two-valued return is the point: an empty string cannot
// distinguish "no such ref" from "a ref whose value we failed to read", and the
// caller is choosing between creating a branch and resuming one.
func (m *Manager) refCommit(ctx context.Context, mirror Mirror, ref string) (string, bool) {
	out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror.Path, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", false
	}
	commit := strings.TrimSpace(firstLine(out))
	if commit == "" {
		return "", false
	}
	return commit, true
}

// shortSHA abbrevates a commit id for a refusal message: the full identity is
// what the journal carries (PreparedRepo / the error), the short form is the
// human half of "which commit".
func shortSHA(sha string) string {
	if len(sha) >= 7 {
		return sha[:7]
	}
	return sha
}

// startPoint resolves the commit a run bases on, in the order ADR-0017 D2
// allows: the fetched remote-tracking branch, then a ref the mirror already
// had (a mirror that was just cloned has refs/heads/*), and never a guess.
// With no configured default branch the mirror's own HEAD is the answer.
func (m *Manager) startPoint(ctx context.Context, mirror Mirror, spec RepoSpec) (string, error) {
	candidates := []string(nil)
	if spec.DefaultBranch != "" {
		if err := checkRefName(spec.DefaultBranch); err != nil {
			return "", fmt.Errorf("workspace: repository %q: %w", spec.Name, err)
		}
		candidates = append(candidates,
			"refs/remotes/origin/"+spec.DefaultBranch+"^{commit}",
			"refs/heads/"+spec.DefaultBranch+"^{commit}")
	}
	for _, cand := range candidates {
		out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror.Path, "rev-parse", "--verify", "--quiet", cand)
		if err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out), nil
		}
	}
	if spec.DefaultBranch != "" {
		return "", fmt.Errorf("workspace: mirror %s has no branch %q to base %s on (ADR-0017 D2 refuses a branch-name guess)", mirror.Path, spec.DefaultBranch, spec.Name)
	}
	// No configured default: follow the mirror's HEAD, which git set from the
	// remote's default branch at clone time.
	sym, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror.Path, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", fmt.Errorf("workspace: mirror %s has neither a default branch nor a HEAD to base %s on", mirror.Path, spec.Name)
	}
	head := strings.TrimSpace(strings.TrimSuffix(sym, "\n"))
	for _, cand := range []string{"refs/remotes/origin/" + strings.TrimPrefix(head, "refs/heads/") + "^{commit}", head + "^{commit}"} {
		out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror.Path, "rev-parse", "--verify", "--quiet", cand)
		if err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out), nil
		}
	}
	return "", fmt.Errorf("workspace: mirror %s HEAD %s does not resolve to a commit for %s", mirror.Path, head, spec.Name)
}

// declareExclusions appends the declared exclusion set to the mirror's shared
// exclude file and confirms git honors it. An exclusion that git does not
// honor is the one security failure a workspace can have quietly, so it is
// fatal and reported as `exclusion_failed` (ADR-0017 D3's quarantine reason).
//
// Appending is idempotent and the file is sorted-deduped on write, so a
// million prepares do not grow it.
// dropTracked removes from `paths` every path the checkout tracks (git's own
// answer, not our guess: `ls-files --error-unmatch`, exit 0 means tracked).
func dropTracked(ctx context.Context, r *Runner, checkout string, paths []string) ([]string, error) {
	keep := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, err := r.Run(ctx, checkout, "ls-files", "--error-unmatch", "--", p); err == nil {
			continue
		}
		keep = append(keep, p)
	}
	return keep, nil
}

func declareExclusions(ctx context.Context, r *Runner, mirror Mirror, checkout string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	uniq := map[string]bool{}
	var want []string
	for _, p := range paths {
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
			return fmt.Errorf("workspace: exclusion %q is not a safe relative path", p)
		}
		if !uniq[p] {
			uniq[p] = true
			want = append(want, p)
		}
	}
	sort.Strings(want)

	// A path the repository *tracks* cannot be hidden by an exclude file: git
	// ignores exclusions for tracked content, and `check-ignore` will honestly
	// report "not ignored" — so declaring one would fail the whole prepare at
	// the confirmation step below. APM's apm.lock.yaml is exactly this case: it
	// must be committed to pin a context, and `install --frozen` rewrites it in
	// place (apm 0.34 probe A5). The real guarantee for a tracked file — that
	// the packaged bytes are the pinned bytes — is the profile's lock-digest
	// gate at staging time, not an exclude; and a rewritten lock lands on the
	// run ref, the unit's own scratch lineage, never on main. Tracked paths
	// are therefore dropped from the declaration set.
	if kept, err := dropTracked(ctx, r, checkout, want); err != nil {
		return err
	} else {
		want = kept
	}
	if len(want) == 0 {
		return nil
	}

	// ADR-0091 D6+D7: a standalone clone is excluded in BOTH files. It needs the
	// clone's own `.git/info/exclude` because that is the file the agent's git
	// reads inside the sandbox (probes X1/X2 say a *linked worktree*'s own
	// $(git-dir)/info/exclude is ignored — for a clone the relation inverts, the
	// clone never reads the mirror's). And it needs the mirror's because after
	// the agent ran, the worker reads the tree through the mirror
	// (`--git-dir=<mirror> --work-tree=<checkout>`, StatusVia), and *that* git
	// reads only the mirror's file. A tracked-then-ignored `.env` would otherwise
	// be missing from the agent's view and present in the checkpoint — the one
	// exclusion failure mode ADR-0017 D3 calls fatal. Both files are worker-
	// written before the agent starts, so both carry the same trust; an agent may
	// clear its own, which is why Status filters the declared set again in code.
	files := []string{mirror.InfoExclude()}
	if standaloneCheckout(checkout) {
		files = append(files, filepath.Join(checkout, ".git", "info", "exclude"))
	}
	for _, file := range files {
		if err := appendExclusions(file, want); err != nil {
			return err
		}
	}

	// Confirm it took, per path, in the checkout that will hold it. Probes
	// X1/X3 are the history: writing to the wrong file "succeeds" completely
	// and hides nothing. For a standalone clone this is the agent's own view of
	// the tree; the mirror's file (which the worker-side StatusVia reads) takes
	// the same bytes, written by the same call.
	for _, p := range want {
		if _, err := r.Run(ctx, checkout, "check-ignore", "-q", p); err != nil {
			return fmt.Errorf("workspace: %s is not ignored in %s after declaring it in %s (probes X1/X3): %w", p, checkout, strings.Join(files, " and "), err)
		}
	}
	return nil
}

// appendExclusions adds the declared set to one exclude file: idempotent
// (sorted-deduped read first, append-only write), so a million prepares do not
// grow it and every file of a standalone checkout gets the same bytes.
func appendExclusions(file string, want []string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("workspace: create %s: %w", filepath.Dir(file), err)
	}
	existing := map[string]bool{}
	if data, err := os.ReadFile(file); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			existing[strings.TrimSuffix(strings.TrimSpace(line), "/")] = true
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("workspace: read %s: %w", file, err)
	}
	var add []string
	for _, p := range want {
		if !existing[p] {
			add = append(add, p)
		}
	}
	if len(add) == 0 {
		return nil
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("workspace: open %s: %w", file, err)
	}
	var sb strings.Builder
	for _, p := range add {
		sb.WriteString(p)
		sb.WriteString("\n")
	}
	if _, err := f.WriteString(sb.String()); err != nil {
		_ = f.Close()
		return fmt.Errorf("workspace: append %s: %w", file, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("workspace: close %s: %w", file, err)
	}
	return nil
}

// standaloneCheckout reports whether a checkout carries its own git directory —
// mode "clone" (ADR-0091) — rather than a `.git` FILE pointing at an admin dir
// inside the mirror. The answer is read from the tree, not from the caller's
// memory, because the same call sites run against a row written by an earlier
// attempt (RemoveWorktrees on cleanup, DeclareExclusions between prepare and
// launch) and the layout on disk is the only thing both agree on.
func standaloneCheckout(checkout string) bool {
	if checkout == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(checkout, ".git"))
	return err == nil && st.IsDir()
}

// RemoveWorktrees releases a workspace's checkouts: for a linked worktree,
// `worktree remove --force` then `prune`, proven not to disturb another live run
// by W6; for a standalone clone (ADR-0091), first PARK the run ref in the mirror
// under the mirror lock, then remove the directory. It returns false (never an
// error) when a checkout could not be released, which the caller reports as
// workspace.released with repos_pruned=false rather than pretending.
func (m *Manager) RemoveWorktrees(ctx context.Context, layout Layout, repos []PreparedRepo) bool {
	ok := true
	for _, repo := range repos {
		standalone := repo.Standalone || standaloneCheckout(repo.CheckoutPath)
		err := m.locks.withMirror(repo.MirrorPath, func() error {
			if standalone {
				// `worktree remove` has nothing to remove for a clone (it is not
				// registered) and answers with an error, which used to make every
				// clone-mode release report repos_pruned=false; the directory loop
				// below is the whole of the removal.
				return m.parkRunRef(ctx, repo, runRefFor(layout, repo))
			}
			if _, err := m.Git.Run(ctx, "", "--git-dir="+repo.MirrorPath, "worktree", "remove", "--force", repo.CheckoutPath); err != nil {
				return err
			}
			_, _ = m.Git.Run(ctx, "", "--git-dir="+repo.MirrorPath, "worktree", "prune")
			return nil
		})
		if err != nil {
			ok = false
		}
	}
	// A clone-mode checkout has no worktree registration; removing the
	// directory is the whole of it.
	if entries, err := os.ReadDir(layout.Repos); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				if err := os.RemoveAll(filepath.Join(layout.Repos, e.Name())); err != nil {
					ok = false
				}
			}
		}
	}
	return ok
}

// runRefFor names a repo's run branch. The prepared row carries it; a caller
// holding an older row can still derive it from the scope and the repository
// name, which is the one rule Prepare uses.
func runRefFor(layout Layout, repo PreparedRepo) string {
	if repo.RunRef != "" {
		return repo.RunRef
	}
	if layout.ScopeID == "" || repo.Name == "" {
		return ""
	}
	return layout.ScopeID + "/" + repo.Name
}

// parkRunRef copies a standalone clone's run branch back into the mirror, so
// the next turn on the same conversation resumes it (ADR-0091 D5, the clone-mode
// twin of ADR-0017 D1). It runs as the worker, outside the sandbox, under the
// caller's mirror lock.
//
// It runs NO git command with the clone as its repository (ADR-0091 D7). The old
// form began with `rev-parse --verify` in the clone, and the clone's
// `.git/config` is written by the agent: `core.fsmonitor = <cmd>` or
// `filter.x.clean = <cmd>` (with a `.gitattributes` of `* filter=x`) would run
// <cmd> as the worker, outside the sandbox, before the first byte of the park.
// So the branch's existence is not probed — the fetch says so by failing — and
// what is checked first is read in Go: the clone's `objects/info/alternates`
// must be absent, or name this mirror's object store and nothing else. An
// alternates file pointing elsewhere is the clone reading history out of a
// repository the worker has not vetted; the fetch would then copy objects from
// it into the shared mirror.
//
// The fetch itself is the one command ADR-0091 D7 allows against the clone:
// `git --git-dir=<mirror> fetch <checkout> …` runs `upload-pack` inside the
// clone, which git documents as safe on an untrusted repository (it negotiates
// objects and reads refs; it does not run hooks, fsmonitor or clean/convert
// filters). It is forced and names one ref:
// `+refs/heads/<runRef>:refs/heads/<runRef>` moves the mirror's run branch to
// the clone's tip (including a branch the agent rewrote with `commit --amend` or
// `rebase`) and touches no other ref — the mirror's remote-tracking namespace
// belongs to the upstream fetch and stays that command's business. Other local
// branches the agent made are not parked: the run ref is the conversation's
// durable axis, and work meant to survive elsewhere is pushed.
//
// A clone with no run branch has nothing to park (an agent that deleted it, or a
// prepare that died before the checkout): git answers `couldn't find remote ref`,
// which is a clean pass, not a failure. Anything else — foreign alternates, a
// mirror that cannot be reached, a fetch that died — is returned, and the caller
// removes the directory anyway: a lost turn's commits must not wedge the
// workspace.
func (m *Manager) parkRunRef(ctx context.Context, repo PreparedRepo, runRef string) error {
	if runRef == "" || repo.MirrorPath == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(repo.MirrorPath, "HEAD")); err != nil {
		return fmt.Errorf("workspace: cannot park run ref %s of %s: mirror %s is not a repository: %w", runRef, repo.CheckoutPath, repo.MirrorPath, err)
	}
	if err := checkCloneAlternates(repo.MirrorPath, repo.CheckoutPath); err != nil {
		return err
	}
	out, err := m.Git.Run(ctx, "", "--git-dir="+repo.MirrorPath, "fetch", "--quiet", repo.CheckoutPath,
		"+refs/heads/"+runRef+":refs/heads/"+runRef)
	if err != nil {
		if nothingToPark(out + err.Error()) {
			return nil
		}
		return fmt.Errorf("workspace: park run ref %s of clone %s in mirror %s: %w", runRef, repo.CheckoutPath, repo.MirrorPath, err)
	}
	return nil
}

// ParkRunRef is the exported park: it names the run branch from the row
// itself and takes the mirror lock the fetch needs. A caller that already
// holds the lock (RemoveWorktrees, ensureCheckout inside a prepare) calls the
// unexported form with the layout-derived ref instead — the lock is not
// reentrant, and parking under a lock the caller does not hold would race a
// concurrent prepare of the same mirror.
func (m *Manager) ParkRunRef(ctx context.Context, repo PreparedRepo) error {
	runRef := runRefFor(Layout{}, repo)
	if runRef == "" || repo.MirrorPath == "" || !standaloneCheckout(repo.CheckoutPath) {
		return nil
	}
	return m.withMirrorLock(repo.MirrorPath, func() error {
		return m.parkRunRef(ctx, repo, runRef)
	})
}

// withMirrorLock runs fn under one mirror's lock, when this manager has a lock
// table at all. NewManager and NewReadManager both build one; a Manager written
// as a struct literal (a fixture's, or a caller that only ever used the plain
// reads) does not, and the mirror reads it then reaches are single-command and
// independently locked by git itself — the table is this process's protection
// against its own concurrency, not a git-level guarantee.
func (m *Manager) withMirrorLock(path string, fn func() error) error {
	if m.locks == nil {
		return fn()
	}
	return m.locks.withMirror(path, fn)
}

// nothingToPark recognizes git's own words for "that ref does not exist in the
// remote": the fetch is how parkRunRef learns the clone has no run branch, so
// the sentence must be read as the pass it is, not as an infra failure.
func nothingToPark(out string) bool {
	low := strings.ToLower(out)
	return strings.Contains(low, "couldn't find remote ref") ||
		strings.Contains(low, "could not find remote ref")
}

// checkCloneAlternates reads a standalone clone's `objects/info/alternates` in
// Go — never through git — and refuses a clone whose history comes from anywhere
// but this mirror. Absent is allowed: `git clone --shared` writes the file, and
// an agent that deleted it has made its own clone unable to resolve history,
// which is damage inside the checkout, not a path into the mirror. Anything
// else — two lines, another directory, a `-` removal line — is a refusal: the
// fetch would run upload-pack in a repository whose object graph reaches a
// store the worker has not vetted and copy those objects into the shared mirror.
func checkCloneAlternates(mirrorPath, checkout string) error {
	file := filepath.Join(checkout, ".git", "objects", "info", "alternates")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("workspace: read the alternates of clone %s: %w", checkout, err)
	}
	want := filepath.Clean(filepath.Join(mirrorPath, "objects"))
	lines := []string(nil)
	for _, line := range strings.Split(string(data), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) == 0 {
		return nil // an empty alternates file shares no store: the same fact as absent
	}
	if len(lines) > 1 {
		return fmt.Errorf("workspace: clone %s names %d alternates in %s, not just its own mirror %s; refusing to fetch from it (ADR-0091 D7)",
			checkout, len(lines), file, want)
	}
	got := lines[0]
	if !filepath.IsAbs(got) {
		// Refused rather than resolved: git's own rule for a relative alternate is
		// version- and layout-dependent, and a clone whose history lives at a path
		// the worker cannot name absolutely is a clone whose history the worker
		// cannot vet. `git clone --shared` is handed an absolute mirror path (the
		// roots are validated absolute), so it always writes an absolute line.
		return fmt.Errorf("workspace: clone %s names the relative alternate %q in %s, which cannot be checked against its mirror %s; refusing to fetch from it (ADR-0091 D7)",
			checkout, got, file, want)
	}
	if filepath.Clean(got) != want {
		return fmt.Errorf("workspace: clone %s reads history from %s, not from its mirror %s; refusing to fetch from it (ADR-0091 D7)",
			checkout, filepath.Clean(got), want)
	}
	return nil
}

// PruneMirrors asks each mirror to drop registrations whose worktree directory
// is gone. Called after a crash, where the directory was deleted out from
// under the registration (WORKSPACES.md W6).
func (m *Manager) PruneMirrors(ctx context.Context, mirrors []string) {
	for _, mirror := range mirrors {
		_ = m.locks.withMirror(mirror, func() error {
			_, err := m.Git.Run(ctx, "", "--git-dir="+mirror, "worktree", "prune")
			return err
		})
	}
}

// HeadCommit reads a repository's current commit unsandboxed, after the unit
// ended. ADR-0017's P8 rule makes this read the proof a commit landed — an
// exit status is not, because the probe observed a *successful* commit print
// `packed-refs.lock: Permission denied` and a *failed* one look fine.
func (m *Manager) HeadCommit(ctx context.Context, checkout string) (string, error) {
	out, err := m.Git.Stdout(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("workspace: head commit of %s: %w", checkout, err)
	}
	return strings.TrimSpace(firstLine(out)), nil
}

// HeadCommitVia is HeadCommit for a checkout the agent may have written config
// into (ADR-0091 D7). A linked worktree's index, HEAD and config are the
// mirror's, so it is read as it always was. A standalone clone's are the
// agent's, and the worker does not run git with them: the run branch is parked
// into the mirror first, and HEAD is read as that parked ref.
//
// The answer is therefore the commit the conversation's durable axis now holds.
// Uncommitted edits stay in the tree and are what StatusVia reports; a clone on
// a branch other than the run ref has no parked head of its own to report — the
// ADR's rule is that only the run ref survives a turn.
func (m *Manager) HeadCommitVia(ctx context.Context, mirror, checkout, runRef string) (string, error) {
	if !standaloneCheckout(checkout) {
		return m.HeadCommit(ctx, checkout)
	}
	head, err := m.parkedState(ctx, mirror, checkout, runRef)
	if err != nil {
		return "", err
	}
	return head, nil
}

// parkedState is the shared half of the two Via reads: it validates that the
// caller named a mirror and a run ref (a capture row that lost its mirror cannot
// read a clone safely, and falling back to the clone's own git dir is the exact
// thing ADR-0091 D7 exists to stop), parks the run ref under the mirror lock,
// and reads the parked commit back out of the mirror.
func (m *Manager) parkedState(ctx context.Context, mirror, checkout, runRef string) (string, error) {
	if mirror == "" || runRef == "" {
		return "", fmt.Errorf("workspace: read the parked state of standalone clone %s: it needs both its mirror and its run ref, got mirror %q and run ref %q (ADR-0091 D7)",
			checkout, mirror, runRef)
	}
	repo := PreparedRepo{CheckoutPath: checkout, MirrorPath: mirror, RunRef: runRef}
	if err := m.withMirrorLock(mirror, func() error { return m.parkRunRef(ctx, repo, runRef) }); err != nil {
		return "", err
	}
	out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror, "rev-parse", "--verify", "--quiet", "refs/heads/"+runRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("workspace: parked run ref %s of %s is not in mirror %s: %w", runRef, checkout, mirror, err)
	}
	return strings.TrimSpace(firstLine(out)), nil
}

// Status reports the dirty summary and modified-path manifest of one checkout,
// with the excluded set subtracted twice over: git already hides excluded
// paths, and ADR-0017 D6 requires the declared exclusions to be filtered again
// in code, because a git-level exclusion must never be the only thing standing
// between a `.env` and an artifact.
func (m *Manager) Status(ctx context.Context, checkout string, excluded []string) (Summary, error) {
	out, err := m.Git.Stdout(ctx, checkout, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return Summary{}, fmt.Errorf("workspace: status of %s: %w", checkout, err)
	}
	diff, diffErr := m.Git.Stdout(ctx, checkout, "diff", "--stat", "--no-color")
	return summarize(out, excluded, diff, diffErr, false), nil
}

// StatusVia is Status for a checkout whose git config the agent controls
// (ADR-0091 D7). A linked worktree's is the mirror's, so it is read as it always
// was. For a standalone clone the worker runs git with the MIRROR as its git dir
// and the clone only as the work tree, on an index the worker wrote in its own
// temp dir:
//
//	GIT_INDEX_FILE=<tmp> git --git-dir=<mirror> --work-tree=<checkout> read-tree <parked head>
//	GIT_INDEX_FILE=<tmp> git --git-dir=<mirror> --work-tree=<checkout> status --porcelain=v1 --untracked-files=all
//	GIT_INDEX_FILE=<tmp> git --git-dir=<mirror> --work-tree=<checkout> diff --stat --no-color
//
// With that argv git reads its filter, hook and fsmonitor settings from
// `<mirror>/config` — which the worker wrote and defines none — so the clone's
// `core.fsmonitor = <cmd>` and `filter.x.clean = <cmd>` are inert. The temp
// index matters twice: `read-tree` would otherwise write the mirror's own index
// (a shared file other worktrees read), and `status` refreshes stat data into
// whatever index it is pointed at. The parked tree is the baseline the manifest
// is measured against, which is the same baseline the run ref carries for a
// worktree.
//
// Exclusions are subtracted by the same parser and the same second filter in
// code; the clone's `.git/info/exclude` is not read by this argv (it is the
// mirror's file that governs), which is why declareExclusions writes both.
func (m *Manager) StatusVia(ctx context.Context, mirror, checkout, runRef string, excluded []string) (Summary, error) {
	if !standaloneCheckout(checkout) {
		return m.Status(ctx, checkout, excluded)
	}
	head, err := m.parkedState(ctx, mirror, checkout, runRef)
	if err != nil {
		return Summary{}, err
	}
	tmp, err := os.MkdirTemp("", "communication-workspace-index-")
	if err != nil {
		return Summary{}, fmt.Errorf("workspace: create the temporary index for %s: %w", checkout, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := m.Git.RunEnv(ctx, "", env, "--git-dir="+mirror, "--work-tree="+checkout, "read-tree", head); err != nil {
		return Summary{}, fmt.Errorf("workspace: seed the temporary index of %s from parked %s: %w", checkout, shortSHA(head), err)
	}
	statusRes, err := m.Git.ExecEnv(ctx, "", env, "--git-dir="+mirror, "--work-tree="+checkout, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return Summary{}, fmt.Errorf("workspace: status of %s through mirror %s: %w", checkout, mirror, err)
	}
	diffRes, diffErr := m.Git.ExecEnv(ctx, "", env, "--git-dir="+mirror, "--work-tree="+checkout, "diff", "--stat", "--no-color")
	return summarize(statusRes.Stdout, excluded, diffRes.Stdout, diffErr, true), nil
}

// summarize builds one Summary from a `status --porcelain=v1` body and its
// diffstat: the parser the two Status forms share, so a Via read and a plain
// one cannot drift apart in the half that decides what a checkpoint names.
//
// worktreeOnly is the Via read's one difference, and it is forced by the argv,
// not chosen: with the mirror as the git dir, `status`'s HEAD is the MIRROR's
// HEAD (its default branch), not the conversation's run ref. The temp index is
// seeded from the parked run head, so every path the chat committed lands in the
// index-versus-HEAD column — a chat with one commit would report its whole
// commit as modified paths, which is not what modified_paths means anywhere
// else. The X column is therefore ignored and the Y column (worktree versus
// index, and `??` for untracked) is the whole of the manifest, which is exactly
// the set the linked-worktree read reports against a HEAD that *is* the run ref.
func summarize(statusOut string, excluded []string, diff string, diffErr error, worktreeOnly bool) Summary {
	drop := map[string]bool{}
	for _, e := range excluded {
		drop[strings.TrimSuffix(e, "/")] = true
	}
	var paths []string
	for _, line := range strings.Split(statusOut, "\n") {
		if len(line) < 4 {
			continue
		}
		if worktreeOnly && line[1] == ' ' {
			continue // staged against a HEAD that is not this scope's run ref
		}
		path := strings.TrimSpace(line[3:])
		if i := strings.Index(path, " -> "); i >= 0 {
			path = path[i+4:]
		}
		if path == "" {
			continue
		}
		if drop[filepath.ToSlash(filepath.Clean(path))] || drop[strings.TrimSuffix(path, "/")] {
			continue
		}
		paths = append(paths, filepath.ToSlash(path))
	}
	sort.Strings(paths)
	if diffErr != nil {
		// The manifest above is already the security-relevant half; a diff
		// that will not render is reported, not hidden.
		diff = "(diff unavailable: " + Redact(diffErr.Error()) + ")"
	}
	diff = strings.TrimSpace(diff)
	return Summary{
		Dirty:   len(paths) > 0 || diff != "",
		Raw:     strings.TrimSpace(statusOut),
		Paths:   paths,
		Summary: fmt.Sprintf("%d tracked/untracked path(s) differ from the run branch", len(paths)),
		Diff:    diff,
	}
}

// Summary is one checkout's captured state at a unit boundary (ADR-0017 D8:
// capture only, no recoverability claim — D-024 stays Open).
type Summary struct {
	Dirty   bool
	Summary string
	Paths   []string
	Raw     string
	Diff    string
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func listLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// DeclareExclusions adds paths to a repository's project exclusion file after
// the tree already exists.
//
// It exists because two of the paths that must be excluded are not knowable at
// topology time: APM only reveals what it generated once it has run (probe A6:
// the generated paths are git-visible until the exclusion file names them), and
// a materialized secret is written between prepare and launch. Calling this is
// therefore part of the pre-launch sequence, not a correction afterwards —
// an exclusion established after the agent's first commit is an exclusion that
// missed one capture.
//
// It returns the repository's full declared set, so the caller's row records
// what git honors rather than what one caller asked for.
func (m *Manager) DeclareExclusions(ctx context.Context, repo *PreparedRepo, paths []string) ([]string, error) {
	if repo == nil {
		return nil, fmt.Errorf("workspace: no prepared repository to declare exclusions for")
	}
	// The mirror identity comes from the prepared row, not from re-deriving it
	// from the layout: a row written by an earlier attempt is the authority on
	// which mirror this worktree links to, and writing the exclusion into a
	// different one would exclude nothing while reporting that it did.
	mirror := Mirror{Name: repo.Name, Path: repo.MirrorPath, VolumeID: repo.MirrorVolume}
	if err := CheckGrantPath(mirror.Path); err != nil {
		return nil, fmt.Errorf("workspace: exclusion target for %s: %w", repo.Name, err)
	}
	if _, err := os.Stat(filepath.Join(mirror.Path, "HEAD")); err != nil {
		return nil, fmt.Errorf("workspace: exclusion target %s is not a repository: %w", mirror.Path, err)
	}
	if err := m.locks.withMirror(mirror.Path, func() error {
		return declareExclusions(ctx, m.Git, mirror, repo.CheckoutPath, paths)
	}); err != nil {
		return nil, err
	}
	declared := mergeDeclared(repo.ExcludedPaths, paths)
	repo.ExcludedPaths = declared
	return declared, nil
}

// SeedAgentHome writes the agent HOME's git identity and returns the file path.
//
// The per-attempt HOME is created 0700 by Ensure and is where APM puts its state
// (probe A2), where the harnesses put theirs, and where git looks for its
// configuration. Probe P6 is the reason this is not optional: with an unreadable
// or absent HOME git aborts every command with
// `fatal: unknown error occurred while reading the configuration files`, so a
// turn would fail in a way that looks like an agent bug.
//
// Identity only — no credential helper, no includes, nothing that could reach a
// path outside the home. The env form (GIT_AUTHOR_*) is set too, so a home that
// gets wiped mid-unit still attributes commits instead of failing.
func (m *Manager) SeedAgentHome(home string, id GitIdentity) error {
	if err := CheckGrantPath(home); err != nil {
		return fmt.Errorf("workspace: agent home: %w", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("workspace: create agent home %s: %w", home, err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return fmt.Errorf("workspace: tighten agent home %s: %w", home, err)
	}
	if id.Name == "" || id.Email == "" {
		// No identity configured: leave the file alone rather than writing an
		// empty [user] section, which git reads as "no identity" and refuses to
		// commit with. The seeded config is a convenience; the env vars are the
		// guarantee.
		return nil
	}
	body := fmt.Sprintf("[user]\n\tname = %s\n\temail = %s\n", sanitizeConfigValue(id.Name), sanitizeConfigValue(id.Email))
	file := filepath.Join(home, ".gitconfig")
	if existing, err := os.ReadFile(file); err == nil && strings.Contains(string(existing), "[user]") {
		return nil // someone (or an earlier attempt) already seeded it
	}
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		return fmt.Errorf("workspace: seed %s: %w", file, err)
	}
	return nil
}

// sanitizeConfigValue keeps a name or email from breaking out of a git config
// value. The values come from worker configuration, not from a user, but a
// quoted newline in a name would otherwise be an injection into a file the
// agent can read.
func sanitizeConfigValue(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, `"`, "'")
	return strings.TrimSpace(s)
}

func mergeDeclared(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, set := range [][]string{a, b} {
		for _, p := range set {
			p = strings.TrimSuffix(strings.TrimSpace(p), "/")
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
