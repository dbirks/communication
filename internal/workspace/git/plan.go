package git

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// Grant roles are the names a sandbox grant is *reported* by. The role is what
// travels in an event or an API response; the path stays inside the worker
// (contract deviation D14: the journal is streamed to every project member, so
// a resolved grant list — a list of absolute host paths — cannot appear there
// even though the browser is the least of the readers).
//
// The list is ADR-0017 D4's table read as names, plus the two the corrected
// grant shape needs (agent_home, launcher_home).
// The names are internal/events' grant vocabulary, not a private one: the same
// strings go into sandbox.verified.grants, where a test asserts
// events.ValidGrantRole on each (TestRoleVocabularyMatchesTheWire in plan_test.go
// pins the two together so a rename here cannot silently invent a role the
// schema rejects).
const (
	RoleCheckout      = "workspace_repo"      // the run's worktree: rw
	RoleScratch       = "workspace_scratch"   // generated output: rw
	RoleAgentHome     = "workspace_home"      // the agent's HOME + .gitconfig: rw
	RoleMirrorRead    = "mirror_read"         // required by *any* git command (P10)
	RoleMirrorObjects = "mirror_objects"      // commit axis: content-addressed, shared
	RoleMirrorRef     = "mirror_run_refs"     // commit axis: <scope> only
	RoleMirrorReflog  = "mirror_run_logs"     // commit axis: <scope> only
	RoleWorktreeAdmin = "mirror_admin_dir"    // commit axis: this worktree only
	RoleHarnessAuth   = "harness_credentials" // rw: a launcher credential tree (ADR-0019 D4)
)

// Access levels, matching nono's two grant flags.
const (
	AccessReadWrite = "rw"
	AccessReadOnly  = "ro"
)

// Grant is one named sandbox grant. Path is set for the launcher and cleared
// by Redacted, which is what makes it safe to put a grant list in an event.
type Grant struct {
	Role string
	Path string
	// AccessLevel narrows this grant below the level its role carries by
	// default. Only AccessReadOnly (or "" = the role's default) is representable:
	// a field that could name `rw` would let a caller widen `mirror_read` into a
	// write, which is the mistake the role table exists to make impossible.
	// ADR-0072 § 12 is why the field exists at all: the asked side of an
	// agent-mail link mounts its repository read-only, and the plan — not a
	// prompt — is the thing the kernel enacts and the journal reports.
	AccessLevel string
}

// Access returns the level the grant carries: the role's table entry, narrowed
// by AccessLevel when one was named. A grant may be read-only beside a role
// that defaults to rw; it is never wider than its role.
func (g Grant) Access() string {
	switch {
	case g.Role == RoleMirrorRead || g.AccessLevel == AccessReadOnly:
		return AccessReadOnly
	default:
		return AccessReadWrite
	}
}

// Label is the event/API form: role + access, never a path.
func (g Grant) Label() string { return g.Role + ":" + g.Access() }

// LaunchPlan is everything a sandboxed launch needs: the grant set, the two
// HOMEs, and the axes the profile chose.
//
// The two HOMEs are the correction C-H1 forces. Handing HOME=<workspace>/home
// to *nono* makes nono refuse its own workspace grant
// ("Refusing to grant '<ws>' … overlaps protected nono state root
// '<ws>/home/.local/state/nono'"), and the trap is sticky: once nono has run
// with HOME=X, every later grant covering X is refused. So:
//
//	nono's own HOME      = LauncherHome (outside every grant, worker-owned)
//	the agent's HOME     = the child's first argv entry (`env HOME=… <adapter>`)
//
// which is C-H1c — the shell-free form, because internal/sandbox/nono execs
// the adapter directly and cannot go through a shell to set it.
type LaunchPlan struct {
	// WorkspaceID / WorkerID tie the record to its rows.
	WorkspaceID string
	// Layout is the tree the grants came from.
	Layout Layout
	// Grants is the resolved set, in a stable order.
	Grants []Grant
	// LauncherHome is nono's own HOME: a worker-owned directory that is never
	// under any workspace and never itself granted.
	LauncherHome string
	// AgentHome is <agent_root>/home — the child's HOME, inside the grants.
	AgentHome string
	// Cwd is the working directory the adapter starts in. It must sit inside
	// one of the rw grants: in profile mode nono does NOT abort on a cwd
	// outside the grants (probe C-CWD), it relocates the child to /, so this
	// rule is the adapter's own, asserted before exec (C-CWD2).
	Cwd string
	// CommitGranted is the ADR-0017 D4 axis. Without it the four mirror
	// writes are absent and the agent's own `git commit` fails.
	CommitGranted bool
	// RepoReadOnly records that the repository grants were mounted read-only
	// for this launch (ADR-0072 § 12). It is recorded rather than inferred so a
	// reader of the plan can tell "this turn was not allowed to edit" from "this
	// turn's profile grants nothing" — the first is a policy the sandbox holds,
	// the second is an absent capability.
	RepoReadOnly bool
	// DeniedPaths are the profile's deny requests. nono has no CLI deny flag
	// and Linux filesystem.deny is point-in-time (probes C-TMP2/C-TMP3), so
	// under `required` this is a configuration error rather than a policy —
	// which is why the plan carries it and the launcher refuses it.
	DeniedPaths []string
}

// Labels returns the event form of the grant set: {role, access} per grant, no
// paths, sorted so a digest over it is stable.
func (p LaunchPlan) Labels() []string {
	out := make([]string, 0, len(p.Grants))
	for _, g := range p.Grants {
		out = append(out, g.Label())
	}
	sort.Strings(out)
	return out
}

// EventGrants is the grant set in the shape sandbox.verified carries.
func (p LaunchPlan) EventGrants() []Grant { return append([]Grant(nil), p.Grants...) }

// Resolved returns the grant set as role=path, for the worker log and the
// nono argv. Never for an event.
func (p LaunchPlan) Resolved() []Grant { return append([]Grant(nil), p.Grants...) }

// Check the plan is launchable, before anything is exec'd:
//
//   - every grant path is absolute, `..`-free, outside the temp tree and
//     exists (C-FC3: nono silently ignores a grant that does not resolve);
//   - the cwd sits inside an rw grant (C-CWD: in profile mode nono relocates
//     the child to / instead of refusing, so a wrong cwd is a silently broken
//     turn, not a failed launch);
//   - nono's own HOME is not covered by any grant (C-H1's sticky trap);
//   - the agent HOME is covered by one (P6: git aborts otherwise).
func (p LaunchPlan) Check() error {
	if len(p.Grants) == 0 {
		return fmt.Errorf("workspace: launch plan has no grants; refusing to launch a sandbox with an empty allowlist")
	}
	seen := map[string]bool{}
	for _, g := range p.Grants {
		if g.Role == "" {
			return fmt.Errorf("workspace: grant with no role at %s", g.Path)
		}
		if g.AccessLevel != "" && g.AccessLevel != AccessReadOnly {
			// The one shape that would make the field a widening, refused rather
			// than normalised: a caller that meant rw means the role table.
			return fmt.Errorf("workspace: grant %s (%s) names access level %q; only %q (or empty for the role's default) is representable — a grant may be narrowed, never widened",
				g.Role, g.Path, g.AccessLevel, AccessReadOnly)
		}
		if seen[g.Path] {
			continue
		}
		seen[g.Path] = true
		if err := CheckGrantPath(g.Path); err != nil {
			return fmt.Errorf("workspace: grant %s (%s): %w", g.Role, g.Path, err)
		}
	}
	if p.Cwd == "" {
		return fmt.Errorf("workspace: launch plan has no working directory")
	}
	// The cwd must be covered by a grant. Probe C-CWD's finding is about a cwd
	// outside *every* grant: nono does not refuse it, it moves the child to /,
	// so the turn fails confusingly. A read-only grant covering the cwd is a
	// different case and a legal one — measured with the shipped nono 0.80.0
	// (internal/worker's real-nono read-only test): inside a `--read` checkout
	// the child's pwd is the checkout, `cat` works and `echo > file` is refused
	// with EACCES. That is ADR-0072 § 12's asked turn exactly: it works in the
	// repository it was asked about and cannot change it.
	if err := insideAny(p.Cwd, p.rwPaths()); err != nil {
		if !p.readOnlyRepoCoversCwd() {
			return fmt.Errorf("workspace: cwd %s is outside every grant; in profile mode nono does not refuse this, it moves the child to / (probe C-CWD), so the turn would fail confusingly: %w", p.Cwd, err)
		}
	}
	if err := insideAny(p.AgentHome, p.rwPaths()); err != nil {
		return fmt.Errorf("workspace: agent home %s is outside the read-write grants; git aborts on an ungranted HOME (probe P6): %w", p.AgentHome, err)
	}
	if p.LauncherHome != "" {
		for _, g := range p.Grants {
			if covers(g.Path, p.LauncherHome) {
				return fmt.Errorf("workspace: nono's own HOME %s is inside the %s grant %s: nono refuses a grant that overlaps its own state root, and once it has run with that HOME every later grant covering it is refused (probe C-H1)", p.LauncherHome, g.Role, g.Path)
			}
		}
	}
	if len(p.DeniedPaths) > 0 {
		return fmt.Errorf("workspace: %d denied path(s) requested; the sandbox backend has no deny mechanism that holds under `required` (probes C-TMP2/C-TMP3, contract deviation D4), so absence-of-grant is the only rule: refusing to launch", len(p.DeniedPaths))
	}
	return nil
}

func (p LaunchPlan) rwPaths() []string {
	var out []string
	for _, g := range p.Grants {
		if g.Access() == AccessReadWrite {
			out = append(out, g.Path)
		}
	}
	return out
}

// readOnlyRepoCoversCwd is the one read-only shape a launch may start inside:
// its own repository mount, narrowed by ADR-0072 § 12. A cwd covered only by
// some other read grant (the mirror, a tool directory) is still refused — this
// is not a general "read is enough" rule, it is the asked turn working in the
// repo it was asked about.
func (p LaunchPlan) readOnlyRepoCoversCwd() bool {
	for _, g := range p.Grants {
		if g.Role == RoleCheckout && g.Access() == AccessReadOnly && covers(g.Path, p.Cwd) {
			return true
		}
	}
	return false
}

// Plan builds the launch plan for a prepared workspace.
//
// The grant set is the *narrow* shape (probes C-GRANT/C-GRANT2), which is what
// keeps meta/ out by omission: the three children of agent_root are named
// individually, and a fourth child would have to be named here to be reached.
// commit adds exactly ADR-0017 D4's four mirror writes — objects, this scope's
// refs, this scope's reflog, this worktree's admin dir — and nothing else:
// P4 measured another run's ref write being denied under this set while the
// identical unsandboxed command succeeded, and X4 measured <mirror>/info being
// unreachable with the mirror read-only.
func Plan(prep *PreparedWorkspace, opts PlanOptions) (LaunchPlan, error) {
	if prep == nil {
		return LaunchPlan{}, fmt.Errorf("workspace: nothing prepared")
	}
	if opts.WorkspaceID == "" {
		return LaunchPlan{}, fmt.Errorf("workspace: launch plan needs the workspace id")
	}
	// Read-only is a narrowing of the whole repository axis: the worktree is
	// mounted ro *and* the commit axis is withheld, because the four mirror
	// writes are how a worktree's contents become a commit. Granting them to a
	// turn that may not edit its repo would describe a boundary the launch does
	// not have.
	repoReadOnly := opts.RepoAccess == AccessReadOnly
	commitGranted := opts.CommitGranted && !repoReadOnly
	plan := LaunchPlan{
		WorkspaceID:   opts.WorkspaceID,
		Layout:        prep.Layout,
		AgentHome:     prep.Layout.Home,
		LauncherHome:  opts.LauncherHome,
		CommitGranted: commitGranted,
		RepoReadOnly:  repoReadOnly,
		DeniedPaths:   opts.DeniedPaths,
	}
	add := func(role, path string) {
		plan.Grants = append(plan.Grants, Grant{Role: role, Path: path})
	}
	add(RoleScratch, prep.Layout.Scratch)
	add(RoleAgentHome, prep.Layout.Home)

	// cwd: the first checkout, or scratch for a repository-free workspace.
	if len(prep.Repos) > 0 {
		plan.Cwd = prep.Repos[0].CheckoutPath
	} else {
		plan.Cwd = prep.Layout.Scratch
	}

	for _, repo := range prep.Repos {
		checkout := Grant{Role: RoleCheckout, Path: repo.CheckoutPath}
		if repoReadOnly {
			checkout.AccessLevel = AccessReadOnly
		}
		plan.Grants = append(plan.Grants, checkout)
		// ADR-0091 D4: a standalone clone gets no commit axis on the shared
		// mirror. Its git dir is `<checkout>/.git`, so every path git writes —
		// index, HEAD, any branch, stash, tags, reflogs, new objects — is inside
		// the checkout grant above; the four mirror writes exist because a linked
		// worktree keeps them in the mirror. The read-only mirror grant stays:
		// the clone's `objects/info/alternates` names it, so every git command
		// reads through it (P10 says the read is never optional).
		commit := commitGranted && !repo.Standalone
		for _, g := range MirrorGrants(prep.Layout.ScopeID, repo.MirrorPath, repo.AdminDir, commit) {
			add(g.Role, g.Path)
		}
	}
	for _, rw := range opts.HarnessCredentialDirs {
		add(RoleHarnessAuth, rw)
	}
	return plan, plan.Check()
}

// MirrorGrants is ADR-0017 D4's per-repository mirror axis — the single
// source of the shape Plan documents: P10's never-optional read of the whole
// mirror (any git command in a linked worktree dies with `fatal: gitfile does
// not point to a valid repository` without it), and, when the commit axis is
// granted, exactly the four mirror writes: objects, this scope's refs, this
// scope's reflog, this worktree's admin dir. Plan uses it; so does any path
// that consumes a preparation it did not run itself (the agent.acp attempt,
// which reads the rows § 4 step 3 wrote) and must therefore rebuild the
// grant set from workspace_repos rather than from a *PreparedWorkspace.
func MirrorGrants(scopeID, mirrorPath, adminDir string, commitGranted bool) []Grant {
	grants := []Grant{{Role: RoleMirrorRead, Path: mirrorPath}}
	if !commitGranted {
		return grants
	}
	return append(grants,
		Grant{Role: RoleMirrorObjects, Path: filepath.Join(mirrorPath, "objects")},
		Grant{Role: RoleMirrorRef, Path: filepath.Join(mirrorPath, "refs", "heads", scopeID)},
		Grant{Role: RoleMirrorReflog, Path: filepath.Join(mirrorPath, "logs", "refs", "heads", scopeID)},
		Grant{Role: RoleWorktreeAdmin, Path: adminDir},
	)
}

// PlanOptions are the profile axes and runtime paths Plan needs.
type PlanOptions struct {
	WorkspaceID   string
	CommitGranted bool
	// RepoAccess names the level the repository (workspace_repo) grants carry:
	// "" (rw, every run's default) or AccessReadOnly — ADR-0072 § 12's enforced
	// read-only for the asked side of an agent-mail link. It is an *access*
	// rather than a bool so a caller states the level it means; read-only also
	// withholds the commit axis, whatever the profile asked for.
	RepoAccess string
	// LauncherHome is nono's own HOME: checked against the grants, never one.
	LauncherHome          string
	HarnessCredentialDirs []string
	DeniedPaths           []string
}

func insideAny(path string, roots []string) error {
	clean := filepath.Clean(path)
	for _, root := range roots {
		if covers(root, clean) {
			return nil
		}
	}
	return fmt.Errorf("not inside %v", roots)
}

// covers reports whether root is, or contains, path.
func covers(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if root == "/" {
		return true
	}
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}
