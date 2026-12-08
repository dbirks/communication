package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The patch half of a unit capture. `Status` answers the bookkeeping question
// (how many paths differ, is the tree dirty) and `Summary.Diff` is its
// `--stat` line; neither is a *reviewable* diff. ADR-0078 § Patch artifacts
// needs one place in the tree that says what actually changed, and the only
// honest place to read it is the same unsandboxed `git -C <checkout>` read the
// capture already runs (AGENTS.md: the worker's own git plumbing is never put
// under Landlock; the agent's child processes are).
//
// This is capture-only like every other read here (ADR-0017 D8, D-024 stays
// Open): a patch artifact records what the tree said at one boundary. Nothing
// in this file re-applies, stages or commits anything.

// Patch is one checkout's unified diff against a base, bounded to a byte cap at
// a hunk boundary. The counts are the counts of the FULL diff — a reader told
// "42 files, 5 118 lines total, this is the first 64 KiB" can judge the
// truncation, which a clipped blob cannot.
type Patch struct {
	Text string
	// Files counts the `diff --git` sections of the full diff.
	Files int
	// Lines counts the lines of the full diff.
	Lines int
	// Truncated is true when Text holds fewer bytes than the whole diff.
	Truncated bool
}

// patchNewFileMaxBytes bounds what one untracked file contributes to a patch:
// an agent that dropped a 40 MB vendored blob into the tree must not make the
// capture read it all. Over the bound the file is named, not quoted.
const patchNewFileMaxBytes = 64 << 10

// Patch renders one checkout's unified diff against baseCommit: everything the
// tree now says that the base did not, whether the agent committed it, staged
// it or left it in the working tree (`git diff <base>` compares the base commit
// to the working tree, so a moved ref and an uncommitted edit both show up),
// plus a new-file section for each untracked path.
//
// The excluded set is applied twice on purpose (ADR-0017 D6): once as git
// pathspecs, and once here in Go, because the exclusion file lives in the
// mirror's admin directory — editable by anything with write access to it —
// while this filter is code. An excluded path therefore contributes nothing to
// the returned text even if git's ignore state moved under the capture.
//
// An empty baseCommit falls back to HEAD, which is the honest reading of "what
// changed in this attempt" for a capture whose row never recorded a base.
//
// This form runs git with the CHECKOUT as the repository, so it reads that
// repository's config: correct and unchanged for a linked worktree (whose config
// is the mirror's, worker-written), and an execution risk for a standalone clone,
// whose `.git/config` the agent owns. A caller holding a clone-mode checkout calls
// PatchVia instead (ADR-0091 D7), which routes the same question through the
// mirror.
func (m *Manager) Patch(ctx context.Context, checkout string, baseCommit string, excluded []string) (string, error) {
	raw, err := m.trackedPatch(ctx, checkout, baseCommit, excluded)
	if err != nil {
		return "", err
	}
	fresh, err := m.untrackedPatch(ctx, checkout, excluded)
	if err != nil {
		// The tracked half is already the security-relevant reading of the
		// tree; a `ls-files` that will not run degrades the patch to
		// modifications-only rather than losing the whole diff.
		fresh = "(new files unread: " + Redact(err.Error()) + ")\n"
	}
	return raw + fresh, nil
}

// PatchVia is Patch for a checkout whose git config the agent may have written
// (ADR-0091 D7). A linked worktree's config, index and HEAD are the mirror's, so
// it is diffed exactly as Patch does it. A standalone clone's are the agent's,
// and `git diff --no-ext-diff` is NOT enough to neutralise them: the flags bound
// the *diff driver*, while `filter.<x>.clean` and `core.fsmonitor` are read from
// `<checkout>/.git/config` before git looks at any flag, and both run as the
// worker, outside the sandbox, on a command the worker itself typed.
//
// So for a clone the read goes through the mirror, in the shape D7 names: park the
// run ref (parkedState → parkRunRef's fetch, the one command git documents as safe
// against an untrusted repository, and the gate that refuses a clone whose
// `objects/info/alternates` names a foreign store), then run every git command as
//
//	GIT_INDEX_FILE=<worker temp> git --git-dir=<mirror> --work-tree=<checkout> \<
//	    read-tree <parked head> | diff <base> … | ls-files --others …
//
// With that argv the filter, hook and fsmonitor settings come from
// `<mirror>/config`, which the worker wrote and which defines none, and the
// index git may refresh is the worker's own temp file, not the mirror's shared
// one. `--exclude-standard` therefore reads the MIRROR's info/exclude — which is
// why ADR-0091 D6 declares every exclusion in both files — and the Go-side
// second filter runs again here, as Patch's does.
//
// The base's empty/HEAD-shaped fallback, which for the plain read means "the run
// branch's tip", names the parked run head here: through the mirror, HEAD is the
// mirror's default branch, and diffing against that would be a different
// question with a confident answer.
func (m *Manager) PatchVia(ctx context.Context, mirror, checkout, runRef, base string, excluded []string) (string, error) {
	if !standaloneCheckout(checkout) {
		return m.Patch(ctx, checkout, base, excluded)
	}
	head, err := m.parkedState(ctx, mirror, checkout, runRef)
	if err != nil {
		return "", err
	}
	view, err := m.openMirrorView(ctx, mirror, checkout, head)
	if err != nil {
		return "", err
	}
	defer view.Close()
	baseRef := strings.TrimSpace(base)
	if baseRef == "" || strings.HasPrefix(baseRef, "-") {
		baseRef = head
	}
	raw, err := m.mirrorTrackedPatch(ctx, view, baseRef, excluded)
	if err != nil {
		return "", err
	}
	fresh, err := m.mirrorUntrackedPatch(ctx, view, excluded)
	if err != nil {
		// The tracked half is the security-relevant reading of the tree; an
		// `ls-files` that will not run degrades the patch to modifications-only
		// rather than losing the whole diff (Patch's rule, kept).
		fresh = "(new files unread: " + Redact(err.Error()) + ")\n"
	}
	return raw + fresh, nil
}

// mirrorView is one worker-owned view of a standalone checkout: the mirror as the
// repository, the checkout as only a work tree, and an index in the worker's own
// temp directory seeded from one commit. It is the argv ADR-0091 D7 describes,
// written once so the status read, the diff read and the restore's measurement
// cannot drift into re-introducing the hole in different files.
type mirrorView struct {
	git      *Runner
	mirror   string
	checkout string
	tmp      string
	index    string
	env      []string
}

// tmp is the directory to remove on Close, empty for a view opened over a caller's
// own index file — which Close must not remove.

// openMirrorView creates the temp index and seeds it with read-tree <seed>. The
// seeding is not decoration: `read-tree` would otherwise write the MIRROR's own
// index (a file every other worktree of that project reads), and `status`,
// `ls-files` and `diff` all refresh stat data into whatever index they are
// pointed at.
func (m *Manager) openMirrorView(ctx context.Context, mirror, checkout, seed string) (*mirrorView, error) {
	tmp, err := os.MkdirTemp("", "communication-workspace-index-")
	if err != nil {
		return nil, fmt.Errorf("workspace: create the temporary index for %s: %w", checkout, err)
	}
	v := &mirrorView{git: m.Git, mirror: mirror, checkout: checkout, tmp: tmp,
		index: filepath.Join(tmp, "index")}
	v.env = []string{"GIT_INDEX_FILE=" + v.index}
	if _, err := m.Git.RunEnv(ctx, "", v.env, v.argv("read-tree", seed)...); err != nil {
		v.Close()
		return nil, fmt.Errorf("workspace: seed the temporary index of %s from %s: %w", checkout, shortSHA(seed), err)
	}
	return v, nil
}

func (v *mirrorView) argv(args ...string) []string {
	return append([]string{"--git-dir=" + v.mirror, "--work-tree=" + v.checkout}, args...)
}

// stdout runs one command through the view and returns its standard output.
func (v *mirrorView) stdout(ctx context.Context, args ...string) (string, error) {
	res, err := v.git.ExecEnv(ctx, "", v.env, v.argv(args...)...)
	if err != nil {
		return res.Stdout, fmt.Errorf("workspace: %s of %s through mirror %s: %w",
			args[0], v.checkout, v.mirror, err)
	}
	return res.Stdout, nil
}

// Close drops the temp index. A leftover is a leak, not a hazard: the directory
// is 0700 under the system temp root and holds nothing but a seed index.
func (v *mirrorView) Close() {
	if v != nil && v.tmp != "" {
		_ = os.RemoveAll(v.tmp)
	}
}

// mirrorTrackedPatch is trackedPatch's argv through the mirror view.
func (m *Manager) mirrorTrackedPatch(ctx context.Context, view *mirrorView, base string, excluded []string) (string, error) {
	argv := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=3", "--no-renames"}
	argv = append(argv, base)
	argv = append(argv, "--", ".")
	argv = append(argv, excludePathspecs(excluded)...)
	out, err := view.stdout(ctx, argv...)
	if err != nil {
		return "", err
	}
	return filterPatch(out, excluded), nil
}

// mirrorUntrackedPatch is untrackedPatch's `ls-files` through the mirror view;
// the file bytes themselves are read in Go, which runs no git at all.
func (m *Manager) mirrorUntrackedPatch(ctx context.Context, view *mirrorView, excluded []string) (string, error) {
	out, err := view.stdout(ctx, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		// cleanCheckoutPath is the reason the clone's own `.git` can never be
		// quoted here: through the mirror view that directory is an ordinary path in
		// the work tree rather than the command's repository, and an agent-written
		// config or hook script must not reach a browser-visible artifact.
		path := cleanCheckoutPath(line)
		if path == "" || dropPath(path, excluded) {
			continue
		}
		writeNewFilePatch(ctx, &b, view.checkout, path)
	}
	return b.String(), nil
}

// cleanCheckoutPath is the filter every checkout-relative path this package reads
// goes through before it is quoted (diff.go) or deleted (restore.go):
// slash-normalized, dot-dot-free, and never the clone's own `.git` — through a
// mirror view that directory is an ordinary path in the work tree, so a discard
// list naming it would be an instruction to delete the agent's repository.
func cleanCheckoutPath(line string) string {
	path := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(line)), "./")
	path = strings.TrimSuffix(path, "/")
	if path == "" || path == "." || path == ".git" || strings.HasPrefix(path, ".git/") {
		return ""
	}
	if path == ".." || strings.HasPrefix(path, "../") || strings.Contains(path, "/../") {
		return ""
	}
	return path
}

// trackedPatch is `git diff <base>` with the exclusion set as pathspecs, then
// filtered again in Go.
func (m *Manager) trackedPatch(ctx context.Context, checkout string, baseCommit string, excluded []string) (string, error) {
	argv := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=3", "--no-renames"}
	if base := strings.TrimSpace(baseCommit); base != "" && !strings.HasPrefix(base, "-") {
		argv = append(argv, base)
	} else {
		argv = append(argv, "HEAD")
	}
	argv = append(argv, "--", ".")
	for _, spec := range excludePathspecs(excluded) {
		argv = append(argv, spec)
	}
	out, err := m.Git.Stdout(ctx, checkout, argv...)
	if err != nil {
		return "", fmt.Errorf("workspace: diff of %s: %w", checkout, err)
	}
	return filterPatch(out, excluded), nil
}

// untrackedPatch quotes the paths `git status` would call untracked (and that
// git's own ignore rules do NOT already hide) as new-file sections. They are
// not in `git diff`, and an agent that answered a task by writing a new file
// would otherwise have produced an empty patch — which is exactly the fiction
// ADR-0078's patch artifact exists to close.
//
// The section is assembled here rather than through `git diff --no-index`
// because that form prints the caller's own path spelling in its header: an
// absolute checkout path inside a browser-visible artifact is a host-path leak,
// and `ls-files --others` answers with checkout-relative slashes.
func (m *Manager) untrackedPatch(ctx context.Context, checkout string, excluded []string) (string, error) {
	out, err := m.Git.Stdout(ctx, checkout, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("workspace: untracked paths of %s: %w", checkout, err)
	}
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		path := filepath.ToSlash(strings.TrimSpace(line))
		if path == "" || dropPath(path, excluded) {
			continue
		}
		writeNewFilePatch(ctx, &b, checkout, path)
	}
	return b.String(), nil
}

// writeNewFilePatch appends one `+++ b/<path>` section. A file that is not
// regular, not readable, or bigger than patchNewFileMaxBytes is named with a
// `\ No newline`-style comment line instead of quoted: the patch says the path
// appeared without pretending to carry content it did not read.
func writeNewFilePatch(_ context.Context, b *strings.Builder, checkout, path string) {
	fmt.Fprintf(b, "diff --git a/%s b/%s\nnew file mode %s\n--- /dev/null\n+++ b/%s\n",
		path, path, modeFor(filepath.Join(checkout, path)), path)
	content, size, ok := readPatchFile(filepath.Join(checkout, path))
	if !ok {
		fmt.Fprintf(b, "@@ -0,0 +0,0 @@\n# (not quoted: %d bytes over the patch read bound, or not a regular file)\n", size)
		return
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	fmt.Fprintf(b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		b.WriteString("+" + line + "\n")
	}
}

// readPatchFile returns a file's text when it is a regular file under the read
// bound that does not look binary. Binary content in a unified diff is noise
// the truncation rule cannot bound meaningfully, and the manifest already
// names the path.
func readPatchFile(absolute string) (string, int, bool) {
	info, err := os.Stat(absolute)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, false
	}
	if info.Size() > patchNewFileMaxBytes {
		return "", int(info.Size()), false
	}
	content, err := os.ReadFile(absolute)
	if err != nil {
		return "", int(info.Size()), false
	}
	if bytes.IndexByte(content, 0) >= 0 {
		return "", int(info.Size()), false
	}
	return string(content), int(info.Size()), true
}

// modeFor is the file's octet mode as git would spell it in a new-file header,
// with the only distinction that matters for a reader being executable or not.
func modeFor(absolute string) string {
	info, err := os.Stat(absolute)
	if err == nil && info.Mode().Perm()&0o111 != 0 {
		return "100755"
	}
	return "100644"
}

// excludePathspecs turns a declared exclusion set into git exclude pathspecs.
// `literal` is deliberate: these are paths, not patterns, and a set containing
// `reports/2026` must not be read as a glob.
func excludePathspecs(excluded []string) []string {
	var out []string
	for _, e := range excluded {
		e = strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(e)), "./"), "/")
		if e == "" || strings.Contains(e, "..") {
			continue
		}
		out = append(out, ":(exclude,literal)"+strings.TrimSuffix(e, "/"))
	}
	return out
}

// dropPath is the Go-side half of the second filter: exact or directory match,
// slash-normalized, the same rule the artifact store's own re-filter applies.
func dropPath(path string, excluded []string) bool {
	path = strings.TrimPrefix(filepath.ToSlash(path), "./")
	for _, e := range excluded {
		e = strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(e)), "./"), "/")
		if e == "" {
			continue
		}
		e = strings.TrimSuffix(e, "/")
		if path == e || strings.HasPrefix(path, e+"/") {
			return true
		}
	}
	return false
}

// filterPatch drops whole file sections whose path is excluded. Sections are
// delimited by git's own `diff --git` header; anything before the first header
// (a warning line, say) is kept, because dropping it would hide the reason a
// half of the diff is missing.
func filterPatch(diff string, excluded []string) string {
	if len(excluded) == 0 || diff == "" {
		return diff
	}
	var keep strings.Builder
	inDropped := false
	for _, line := range strings.SplitAfter(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			inDropped = dropPath(patchHeaderPath(line), excluded)
		}
		if !inDropped {
			keep.WriteString(line)
		}
	}
	return keep.String()
}

// patchHeaderPath reads b/<path> out of a `diff --git a/x b/x` header. A header
// git wrote with a quoted or renamed path yields "" and the section is kept —
// keeping a section is the conservative direction when the parse is unsure,
// because git's own pathspec filter already ran.
func patchHeaderPath(header string) string {
	const marker = " b/"
	head := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(header), "diff --git a/"), "\n")
	i := strings.LastIndex(head, marker)
	if i < 0 {
		return ""
	}
	return head[i+len(marker):]
}

// BoundPatch clips a unified diff to maxBytes AT A HUNK BOUNDARY and reports
// what the whole diff held. A mid-hunk clip would be a fabricated diff — the
// line counts would not add up and the reader could not tell — so the cut only
// ever lands between complete hunks, and a file section whose hunks do not fit
// is left out whole.
func BoundPatch(text string, maxBytes int) Patch {
	files, lines := countPatchLines(text)
	if maxBytes <= 0 || len(text) <= maxBytes {
		return Patch{Text: text, Files: files, Lines: lines}
	}
	// The marker's own bytes are charged to the cap: the artifact the store
	// gets is the one that fits, note and all.
	marker := fmt.Sprintf("… (truncated, %d files, %d lines total)\n", files, lines)
	remaining := maxBytes - len(marker)
	if remaining < 0 {
		remaining = 0
	}
	var out strings.Builder
	for _, section := range splitPatchSections(text) {
		if len(section.body) <= remaining {
			out.WriteString(section.body)
			remaining -= len(section.body)
			continue
		}
		// The cut lands here, between hunks: the largest run of this section's
		// leading hunks that still fits, then the note.
		out.WriteString(sectionFit(section, remaining))
		break
	}
	return Patch{Text: out.String() + marker, Files: files, Lines: lines, Truncated: true}
}

type patchSection struct {
	header string // index lines before the first hunk
	hunks  []string
	body   string
}

// splitPatchSections cuts a diff into per-file sections at `diff --git`
// headers. Leading text before the first header rides on the first section.
func splitPatchSections(text string) []patchSection {
	var sections []patchSection
	current := patchSection{}
	started := false
	for _, line := range strings.SplitAfter(text, "\n") {
		if strings.HasPrefix(line, "diff --git ") && started {
			sections = append(sections, current)
			current = patchSection{}
		}
		if strings.HasPrefix(line, "diff --git ") {
			started = true
		}
		if strings.HasPrefix(line, "@@") {
			current.hunks = append(current.hunks, line)
			continue
		}
		if len(current.hunks) == 0 {
			current.header += line
		} else {
			current.hunks[len(current.hunks)-1] += line
		}
	}
	if current.header != "" || len(current.hunks) > 0 {
		sections = append(sections, current)
	}
	for i := range sections {
		sections[i].body = sections[i].header + strings.Join(sections[i].hunks, "")
	}
	return sections
}

// sectionFit is the largest run of a section's leading hunks that fits the
// remaining budget, with its header. The section header is charged to the
// budget too: a patch that reports a file it did not have room for is the
// fabrication this function exists to avoid.
func sectionFit(s patchSection, budget int) string {
	if len(s.header) > budget {
		return ""
	}
	out := s.header
	used := len(out)
	for _, h := range s.hunks {
		if used+len(h) > budget {
			break
		}
		out += h
		used += len(h)
	}
	return out
}

// countPatchLines counts `diff --git` sections and total lines, on the whole
// text — these are the numbers the truncation note quotes.
func countPatchLines(text string) (files, lines int) {
	if text == "" {
		return 0, 0
	}
	lines = strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lines++
	}
	return strings.Count(text, "\ndiff --git ") + boolToInt(strings.HasPrefix(text, "diff --git ")), lines
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
