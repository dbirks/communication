package postgres

// ADR-0067 amendment (docs/adr/ADR-0067-repo-scoped-conversations.md
// "Amendment: scope can change"): the controller may move a conversation's
// repository scope through the update route — a project repository, or null
// for the whole project — and the move journals conversation.scope_changed
// with the from/to ids and actor, in the same transaction as the column
// write. Against a real PostgreSQL: the binding lands and the detail read
// echoes it; a foreign project's repository and any other unknown id are
// ErrConversationValidation (422 repository_not_in_project), answered
// identically so a probe leaks nothing; null unbinds; the same write is an
// idempotent no-op; and the same authorization as sending a turn refuses the
// viewer, the non-member and the non-controller.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/events"
)

// cscRepo inserts one repository of the fixture's project and returns its id,
// with a cleanup that unbinds any conversation before the row goes (the
// composite FK of migration 00022 out-references bound threads).
// cscChatBoundTo starts a chat bound to a named repository. The fixture's own
// cnvCreate helper binds nothing, and in a project that binds a folder that is no longer
// a thing a chat may be (ADR-0096 § 3, L2-B4b finding 10): the whole-project read is the
// one scope a folder project cannot run, so the write refuses it rather than the worker
// refusing the turn. Tests in such a project start their chat where a person would.
func cscChatBoundTo(t *testing.T, f *cnvFixture, title, repository string) CnvConversation {
	t.Helper()
	// No first prompt, exactly as the fixture's own helper: a queued turn would make the
	// agent switch below answer with its own conflict rather than the guard under test.
	chat, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, f.profile,
		title, "", repository)
	if err != nil {
		t.Fatalf("CreateConversation(%q bound to %q): %v", title, repository, err)
	}
	return chat
}

func cscRepo(t *testing.T, f *cnvFixture, name string) string {
	t.Helper()
	var id string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by)
		VALUES ($1::uuid, $2, 'file://' || $2, 'main', $3::uuid) RETURNING id::text`,
		f.project, name, f.alice).into(t, &id)
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := f.pool.Exec(bg,
			`UPDATE conversations SET repository_id = NULL WHERE repository_id = $1::uuid`, id); err != nil {
			f.t.Errorf("unbind conversations from repository (%s): %v", id, err)
		}
		if _, err := f.pool.Exec(bg, `DELETE FROM repositories WHERE id = $1::uuid`, id); err != nil {
			f.t.Errorf("cleanup repository %s: %v", id, err)
		}
	})
	return id
}

// cscScopeEvent reads the conversation.scope_changed rows the fixture's
// conversation carries, oldest first, decoded.
func cscScopeEvents(t *testing.T, f *cnvFixture, conversationID string) []events.ScopeChangedPayload {
	t.Helper()
	var out []events.ScopeChangedPayload
	for _, row := range f.journalRows(t, conversationID) {
		if row.typ != events.TypeConversationScopeChanged {
			continue
		}
		var p events.ScopeChangedPayload
		if err := json.Unmarshal(row.payload, &p); err != nil {
			t.Fatalf("decode scope_changed payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

func cscBoundRepository(t *testing.T, f *cnvFixture, conversationID string) string {
	t.Helper()
	var id string
	f.queryRow(t,
		"SELECT COALESCE(repository_id::text, '') FROM conversations WHERE id = $1::uuid",
		conversationID).into(t, &id)
	return id
}

func TestConversationScopeChangeByController(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	repoB := cscRepo(t, f, "scope-beta")
	chat := f.cnvCreate(t, f.alice, "cnv scope change", "")

	// Into one of the project's repositories.
	out, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoA)
	if err != nil {
		t.Fatalf("ChangeScope into a project repository: %v", err)
	}
	if cscBoundRepository(t, f, chat.ID) != repoA {
		t.Fatalf("conversations.repository_id = %q, want %s", cscBoundRepository(t, f, chat.ID), repoA)
	}
	if out.RepositoryID != repoA || out.RepositoryName != "scope-alpha" {
		t.Errorf("detail read = %s/%q, want the alpha repository", out.RepositoryID, out.RepositoryName)
	}

	// The journal row: actor, from (null — the thread was unbound) and to.
	rows := cscScopeEvents(t, f, chat.ID)
	if len(rows) != 1 {
		t.Fatalf("%d scope_changed rows, want 1", len(rows))
	}
	ev := rows[0]
	if ev.ConversationID != chat.ID || ev.ActorUserID != f.alice {
		t.Errorf("scope_changed = %+v, want actor alice on %s", ev, chat.ID)
	}
	if ev.FromRepositoryID != nil || ev.FromRepositoryName != nil {
		t.Errorf("from = %v/%v, want nulls (the thread was unbound)",
			ev.FromRepositoryID, ev.FromRepositoryName)
	}
	if ev.ToRepositoryID == nil || *ev.ToRepositoryID != repoA ||
		ev.ToRepositoryName == nil || *ev.ToRepositoryName != "scope-alpha" {
		t.Errorf("to = %v/%v, want %s/scope-alpha", ev.ToRepositoryID, ev.ToRepositoryName, repoA)
	}

	// To the OTHER repository: the from/to pairs move with the binding.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoB); err != nil {
		t.Fatalf("ChangeScope to the beta repository: %v", err)
	}
	if cscBoundRepository(t, f, chat.ID) != repoB {
		t.Fatalf("binding = %s, want %s", cscBoundRepository(t, f, chat.ID), repoB)
	}
	rows = cscScopeEvents(t, f, chat.ID)
	if len(rows) != 2 {
		t.Fatalf("%d scope_changed rows after the second move, want 2", len(rows))
	}
	if rows[1].FromRepositoryID == nil || *rows[1].FromRepositoryID != repoA ||
		rows[1].ToRepositoryID == nil || *rows[1].ToRepositoryID != repoB {
		t.Errorf("second row from/to = %v/%v, want %s → %s",
			rows[1].FromRepositoryID, rows[1].ToRepositoryID, repoA, repoB)
	}

	// Null is the whole project: the binding goes NULL and the event's to
	// pair says so (a pre-ADR-0067 row reads exactly this way).
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, ""); err != nil {
		t.Fatalf("ChangeScope to the whole project: %v", err)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != "" {
		t.Fatalf("binding after unbind = %q, want empty", bound)
	}
	rows = cscScopeEvents(t, f, chat.ID)
	if len(rows) != 3 || rows[2].ToRepositoryID != nil || rows[2].ToRepositoryName != nil {
		t.Fatalf("want a third row with null to-pair, got %+v", rows)
	}
}

func TestConversationScopeChangeIsIdempotent(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	chat := f.cnvCreate(t, f.alice, "cnv scope idempotent", "")

	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoA); err != nil {
		t.Fatalf("first ChangeScope: %v", err)
	}
	// Moving to the scope the thread already has: no write, no event —
	// the double-click rule.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoA); err != nil {
		t.Fatalf("repeated ChangeScope: %v", err)
	}
	if rows := cscScopeEvents(t, f, chat.ID); len(rows) != 1 {
		t.Fatalf("%d scope_changed rows after the no-op, want 1", len(rows))
	}
	// The same holds for the whole project on an already-unbound thread.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, ""); err != nil {
		t.Fatalf("ChangeScope to null on an unbound thread: %v", err)
	}
	chat2 := f.cnvCreate(t, f.alice, "cnv scope idempotent two", "")
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat2.ID, ""); err != nil {
		t.Fatalf("ChangeScope to null: %v", err)
	}
	if rows := cscScopeEvents(t, f, chat2.ID); len(rows) != 0 {
		t.Fatalf("no-op unbind journaled %d rows, want none", len(rows))
	}
}

// A repository the conversation's project does not have is 422, answered
// identically for a foreign project's repository and for an id that is no
// repository row anywhere — the probe leaks nothing about who else has it.
func TestConversationScopeChangeForeignAndUnknown(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	chat := f.cnvCreate(t, f.alice, "cnv scope foreign", "")

	// A well-formed id of another project's repository.
	var other string
	f.queryRow(t, `
		INSERT INTO projects (organization_id, slug, name, created_by)
		VALUES ($1::uuid, 'csc-other-' || $2, 'Scope foreign fixture', $3::uuid) RETURNING id::text`,
		f.orgID, migFixtureToken(t), f.alice).into(t, &other)
	var foreign string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by)
		VALUES ($1::uuid, $2, 'file://' || $2, 'main', $3::uuid) RETURNING id::text`,
		other, "scope-foreign", f.alice).into(t, &foreign)
	t.Cleanup(func() {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM repositories WHERE project_id = $1::uuid`,
			`DELETE FROM memberships WHERE project_id = $1::uuid`,
			`DELETE FROM projects WHERE id = $1::uuid`,
		} {
			if _, err := f.pool.Exec(bg, q, other); err != nil {
				f.t.Errorf("cleanup foreign fixture (%q): %v", q, err)
			}
		}
	})

	for name, target := range map[string]string{
		"foreign project's repository":    foreign,
		"an id that is no repository row": "01987a72-9999-7000-8000-abcdef000003",
	} {
		if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, target); !errors.Is(err, ErrConversationValidation) {
			t.Errorf("%s: err = %v, want ErrConversationValidation", name, err)
		} else if !strings.Contains(err.Error(), "repository_not_in_project") {
			t.Errorf("%s: err = %v, want the repository_not_in_project code", name, err)
		}
		if bound := cscBoundRepository(t, f, chat.ID); bound != "" {
			t.Errorf("%s: the refusal wrote binding %q", name, bound)
		}
	}
	// The project's own repository still lands afterwards.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoA); err != nil {
		t.Fatalf("ChangeScope after the refusals: %v", err)
	}
	if rows := cscScopeEvents(t, f, chat.ID); len(rows) != 1 {
		t.Fatalf("the refusals journaled %d rows; only the landed move may journal", len(rows))
	}
}

// The route's authorization, proven at the database: the viewer's 403, the
// non-member's 404, and the non-controller's 409 carrying the live control —
// the same three answers sending a turn gives.
func TestConversationScopeChangeAuthz(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	chat := f.cnvCreate(t, f.alice, "cnv scope authz", "")

	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.carl), chat.ID, repoA); !errors.Is(err, ErrConversationForbidden) {
		t.Errorf("viewer: err = %v, want ErrConversationForbidden", err)
	}
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.outsider), chat.ID, repoA); !errors.Is(err, ErrConversationNotFound) {
		t.Errorf("non-member: err = %v, want ErrConversationNotFound", err)
	}
	var conflict *CnvConflict
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.bob), chat.ID, repoA); !errors.As(err, &conflict) || conflict.Kind != ConflictNotController {
		t.Errorf("non-controller: err = %v, want *CnvConflict not_controller", err)
	}
	// Nobody but the controller may touch the column.
	if bound := cscBoundRepository(t, f, chat.ID); bound != "" {
		t.Errorf("the refusals wrote binding %q", bound)
	}
	if rows := cscScopeEvents(t, f, chat.ID); len(rows) != 0 {
		t.Errorf("the refusals journaled %d rows, want none", len(rows))
	}
}

// An archived thread takes no scope change either: the same 409 PostMessage
// gives, naming the state that refused it.
func TestConversationScopeChangeArchived(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	chat := f.cnvCreate(t, f.alice, "cnv scope archived", "")
	f.exec(t, "UPDATE conversations SET status = 'archived' WHERE id = $1", chat.ID)

	var conflict *CnvConflict
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, repoA); !errors.As(err, &conflict) || conflict.Kind != ConflictArchived {
		t.Errorf("archived: err = %v, want *CnvConflict conversation_archived", err)
	}
}

// The event's from-pair reads the row's own repositories name, so the
// transcript's "moved this chat to <repo>" can print names, never ids — and
// a binding set through the CREATE route (by name) carries the same name
// into the event.
func TestConversationScopeChangeNamesFromCreateBinding(t *testing.T) {
	f := cnvSetup(t)
	repoA := cscRepo(t, f, "scope-alpha")
	chat, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, f.profile,
		"cnv scope from create", "", "scope-alpha")
	if err != nil {
		t.Fatalf("CreateConversation bound to scope-alpha: %v", err)
	}
	if chat.RepositoryID != repoA {
		t.Fatalf("create binding id = %s, want %s", chat.RepositoryID, repoA)
	}

	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, ""); err != nil {
		t.Fatalf("ChangeScope to the whole project: %v", err)
	}
	if got := chat.RepositoryName; got != "scope-alpha" {
		t.Errorf("create binding name = %q, want scope-alpha", got)
	}
	rows := cscScopeEvents(t, f, chat.ID)
	if len(rows) != 1 || rows[0].FromRepositoryName == nil || *rows[0].FromRepositoryName != "scope-alpha" ||
		rows[0].FromRepositoryID == nil || *rows[0].FromRepositoryID != repoA {
		t.Fatalf("scope_changed = %+v, want from scope-alpha (%s)", rows, repoA)
	}
}

// cscFolderRepo inserts one BOUND FOLDER row of the fixture's project — the shape
// `communication local ~/app` writes, and the shape migration 00044's CHECK forces:
// kind local_folder, a path in git_url, no branch, the one execution policy a folder
// admits. It returns the id, and cleans up exactly as cscRepo does.
func cscFolderRepo(t *testing.T, f *cnvFixture, name, path string) string {
	t.Helper()
	var id string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by,
		                          kind, local_vcs, execution_policy)
		VALUES ($1::uuid, $2, 'file://' || $3, '', $4::uuid, 'local_folder', 'none', 'os_user')
		RETURNING id::text`,
		f.project, name, path, f.alice).into(t, &id)
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := f.pool.Exec(bg,
			`UPDATE conversations SET repository_id = NULL WHERE repository_id = $1::uuid`, id); err != nil {
			f.t.Errorf("unbind conversations from folder repository (%s): %v", id, err)
		}
		if _, err := f.pool.Exec(bg, `DELETE FROM repositories WHERE id = $1::uuid`, id); err != nil {
			f.t.Errorf("cleanup repository %s: %v", id, err)
		}
	})
	return id
}

// TestConversationScopeRefusesABoundFolder is ADR-0096 § 3's bind rule at the two
// writes that can create the pair, and — with the second half below — the pair it
// admits. A folder is a directory of the machine `communication local` runs on, and the
// only turn that can work in a directory the product does not own is one running as the
// operator's own OS user, so the guard reads the conversation's profile mode: the half a
// conversation write can see. The other half is implied by the two rows the guard joins,
// since neither a `local_folder` row nor an `os_user` profile is writable on a store
// that was not armed for the local deployment.
//
// The refusal is ErrConversationValidation, which is the sentinel the route already maps
// to a 422 whose detail names the code, and the binding does not move on the way out: a
// chat left pointing at a folder the write refused would be a conversation whose next
// turn fails somewhere the person cannot see. The guard belongs in the store, beside the
// lookup that already answers "is this repository one of mine?", because that is the one
// place a client cannot route around: the UI hides the row from its picker on a team
// replica, and an older UI, the assistant or a direct request would not.
func TestConversationScopeRefusesABoundFolderUnderANonLocalProfile(t *testing.T) {
	f := cnvSetup(t)
	folder := cscFolderRepo(t, f, "scope-folder", "/srv/code/app")
	forked := cscFolderRepo(t, f, "scope-forked", "/srv/code/fork")
	git := cscRepo(t, f, "scope-git")
	// Bound to the project's git repository, not left unbound: an unbound create in a
	// project that binds folders is refused by ADR-0096 § 3 one guard above this one
	// (finding 10 moved that refusal to the write), so the control chat a folder-refusal
	// test starts from has to name a repository like every chat in such a project does.
	chat := cscChatBoundTo(t, f, "cnv folder refusal", "scope-git")

	// ChangeScope: refused, and the binding does not move.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, folder); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("ChangeScope onto a bound folder: err = %v, want ErrConversationValidation", err)
	} else if !strings.Contains(err.Error(), "local_folder") {
		t.Errorf("err = %v, want the answer to say the repository is a local_folder", err)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != git {
		t.Errorf("the refusal wrote binding %q, want the thread left where it was (%s)", bound, git)
	}
	if rows := cscScopeEvents(t, f, chat.ID); len(rows) != 0 {
		t.Errorf("the refusal journaled %d scope_changed rows, want none", len(rows))
	}

	// Create: refused with the same code, and no thread written. The id is passed the
	// way the route passes it, by name; the store resolves names, so a caller cannot
	// reach the folder by its id either.
	if _, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, f.profile,
		"cnv folder refusal create", "", "scope-folder"); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("CreateConversation bound to a folder: err = %v, want ErrConversationValidation", err)
	}

	// Both arms of the guard: a second folder is refused exactly like the first, so the
	// rule is about the kind and not about one row's history.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, forked); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("ChangeScope onto the other bound folder: err = %v, want ErrConversationValidation", err)
	}

	// A git repository of the same project still lands, before and after the refusals:
	// the guard narrows the answer for one kind and breaks nothing else.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, git); err != nil {
		t.Fatalf("ChangeScope onto the project's git repository after the refusals: %v", err)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != git {
		t.Errorf("binding = %q, want %s: a folder refusal must not cost the thread its ability to bind",
			bound, git)
	}

	// And the id-shaped caller cannot dodge the name-shaped one: the refusal is the
	// same for a folder addressed by id as for a folder addressed by name, so there is
	// no spelling of the request that reaches the binding.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, folder); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("ChangeScope onto a folder by id after a landed move: err = %v, want ErrConversationValidation", err)
	}
}

// TestConversationScopeBindsABoundFolderUnderOsUser is the same guard's admitted pair
// (ADR-0096 § 3, L2-B4b): a folder of this machine, a profile that runs as the operator,
// and the bind lands — through a scope change and through the create route's repository
// name. It is the half the previous milestone had no way to write, and the half the
// local picker depends on: a chip that offered a bind the store refused would be a
// control that can only ever fail, and a chip that hid the one repository the operator
// bound from the command line would hide their project from their own chat list.
func TestConversationScopeBindsABoundFolderUnderOsUser(t *testing.T) {
	f := cnvSetup(t)
	folder := cscFolderRepo(t, f, "scope-os-folder", "/srv/code/inplace")
	git := cscRepo(t, f, "scope-os-git")
	prof := cscOsUserProfile(t, f, "scope-os-user")
	// Bound to the git repository for the same reason as the refusal test above: in a
	// project that binds a folder, the whole-project chat is now the refusal.
	askChat := cscChatBoundTo(t, f, "cnv folder pair", "scope-os-git")

	// The refusal is about the MODE, so switching it is the whole fix: the same chat,
	// the same folder, the same caller — refused under the fixture's `ask` profile and
	// bound under `os_user`, with one scope_changed row and nothing else written.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), askChat.ID, folder); !errors.Is(err, ErrConversationValidation) {
		t.Fatalf("the pair must start as a refusal: %v", err)
	}
	if _, err := f.store.SwitchAgent(testCtx(t), f.caller(f.alice), askChat.ID, prof); err != nil {
		t.Fatalf("switch the chat to the os_user profile: %v", err)
	}
	chat, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), askChat.ID, folder)
	if err != nil {
		t.Fatalf("bind a folder under an os_user profile: %v", err)
	}
	if chat.RepositoryID != folder || chat.RepositoryName != "scope-os-folder" {
		t.Errorf("bound chat = %q/%q, want the folder by id and name", chat.RepositoryID, chat.RepositoryName)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != folder {
		t.Errorf("binding column = %q, want %s", bound, folder)
	}
	if rows := cscScopeEvents(t, f, chat.ID); len(rows) != 1 {
		t.Errorf("scope_changed rows = %d, want the one the landed move owes", len(rows))
	}

	// The create route's name-shaped form, same pair: the store resolves names, and a
	// folder is now a name it may bind.
	created, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, prof,
		"cnv folder pair create", "", "scope-os-folder")
	if err != nil {
		t.Fatalf("CreateConversation bound to a folder under an os_user profile: %v", err)
	}
	// The column, not the returned view: the create route's read is the same one every
	// other create test checks the binding through.
	if bound := cscBoundRepository(t, f, created.ID); bound != folder {
		t.Errorf("created chat binding = %q, want the folder %s", bound, folder)
	}

	// Out of the folder the way it came: a scope change to a git repository lands even
	// under the os_user profile, because the guard refuses kinds and modes, not moves.
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, git); err != nil {
		t.Fatalf("move the folder-bound chat to the git repository: %v", err)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != git {
		t.Errorf("binding = %q, want %s", bound, git)
	}
}

// cscOsUserProfile seeds the profile a folder bind requires. It is inserted directly:
// the store's own os_user WRITE guard is another test's subject, and this file needs a
// profile row carrying the mode the bind reads. The enforcement axis is the one
// ADR-0096 § 2.2 pairs with the mode (permissive-dev), which migration 00044's CHECK
// demands of any os_user profile.
func cscOsUserProfile(t *testing.T, f *cnvFixture, name string) string {
	t.Helper()
	var id string
	f.queryRow(t, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, sandbox_enforcement)
		VALUES ($1, $2, 'pi', 'os_user', 'permissive-dev') RETURNING id`,
		f.orgID, name+"-"+migFixtureToken(t)).into(t, &id)
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := f.pool.Exec(bg, `DELETE FROM agent_profile_versions WHERE profile_id = $1`, id); err != nil {
			f.t.Errorf("cleanup profile versions: %v", err)
		}
		if _, err := f.pool.Exec(bg, `
			UPDATE conversations SET agent_profile_id = $2 WHERE agent_profile_id = $1`, id, f.profile); err != nil {
			f.t.Errorf("unpin conversations from the os_user profile: %v", err)
		}
		if _, err := f.pool.Exec(bg, `DELETE FROM agent_profiles WHERE id = $1`, id); err != nil {
			f.t.Errorf("cleanup profile: %v", err)
		}
	})
	return id
}

// TestConversationScopeRefusesAnUnboundChatInAFolderProject is L2-B4b finding 10: the
// worker has refused a whole-project chat in a project that binds folders since the arm
// landed, and the refusal arriving at the first turn means the chat was created, titled,
// prompted and paid for before anyone said no. The write is where the hole is, so the
// write is where it closes: the create that names no repository, and the scope change
// that unbinds one, are refused in a folder-bearing project and admitted everywhere else
// — which is every project on a team deployment, and every project on a local one until
// somebody binds a directory to it.
func TestConversationScopeRefusesAnUnboundChatInAFolderProject(t *testing.T) {
	f := cnvSetup(t)
	folder := cscFolderRepo(t, f, "unbound-folder", "/srv/code/whole")
	git := cscRepo(t, f, "unbound-git")

	// The create, by way of the route's own store method: no repository named.
	if _, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, f.profile,
		"cnv whole project in a folder project", "", ""); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("unbound create in a folder-bearing project: err = %v, want the 422 sentinel", err)
	} else if !strings.Contains(err.Error(), "local_folder_needs_a_bound_chat") {
		t.Errorf("err = %v, want the code the UI can name", err)
	}

	// The scope change to the same scope: unbinding is the same write.
	chat := cscChatBoundTo(t, f, "cnv unbind me", "unbound-git")
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, ""); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("unbinding a chat in a folder-bearing project: err = %v, want the 422 sentinel", err)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != git {
		t.Errorf("the refused unbind moved the binding to %q, want it left at %s", bound, git)
	}

	// Unbind the folder and both writes are ordinary again: the guard is about the
	// project's folders, not about this fixture.
	f.exec(t, `DELETE FROM repositories WHERE id = $1::uuid`, folder)
	if _, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, f.profile,
		"cnv whole project, no folders", "", ""); err != nil {
		t.Errorf("an unbound create in a folder-free project: %v", err)
	}
	if _, err := f.store.ChangeScope(testCtx(t), f.caller(f.alice), chat.ID, ""); err != nil {
		t.Errorf("unbinding with no folder left in the project: %v", err)
	}
}

// TestConversationSwitchAgentRefusesAFolderChatUnderANonLocalProfile is L2-B4b finding
// 8: the bind rule lives on the profile, and SwitchAgent changes the profile. Before
// this, a chat bound to a folder could be moved from an `os_user` agent to an `ask` one
// by its own controller, the write would be admitted, and the NEXT turn would die at the
// worker's pair guard — a refusal the conversation surface could have given at the click
// that caused it. The switch now answers the same 422 the bind and the create answer.
func TestConversationSwitchAgentRefusesAFolderChatUnderANonLocalProfile(t *testing.T) {
	f := cnvSetup(t)
	folder := cscFolderRepo(t, f, "switch-folder", "/srv/code/switched")
	prof := cscOsUserProfile(t, f, "switch-os-user")
	// The pair ADR-0096 § 3 admits, arrived at by the create route rather than by a
	// switch: an `os_user` profile and the folder, in one write.
	chat, err := f.store.CreateConversation(testCtx(t), f.caller(f.alice), f.project, prof,
		"cnv switch the agent", "", "switch-folder")
	if err != nil {
		t.Fatalf("create the folder chat under its os_user profile: %v", err)
	}

	// And away from it, under the fixture's `ask` profile: refused, with the code.
	if _, err := f.store.SwitchAgent(testCtx(t), f.caller(f.alice), chat.ID, f.profile); !errors.Is(err, ErrConversationValidation) {
		t.Errorf("switching a folder chat to an ask profile: err = %v, want the 422 sentinel", err)
	} else if !strings.Contains(err.Error(), "local_folder_needs_os_user_profile") {
		t.Errorf("err = %v, want the refusal the bind route gives", err)
	}
	// The switch wrote nothing: the chat still runs the profile its binding requires.
	after, err := f.store.GetConversation(testCtx(t), f.caller(f.alice), chat.ID)
	if err != nil {
		t.Fatalf("re-read the chat: %v", err)
	}
	if after.AgentProfileID != prof {
		t.Errorf("profile after the refusal = %s, want the os_user profile %s it was before", after.AgentProfileID, prof)
	}
	if bound := cscBoundRepository(t, f, chat.ID); bound != folder {
		t.Errorf("the refusal moved the binding to %q, want the folder %s it was on", bound, folder)
	}

	// The same switch on a chat bound to a git repository is none of this guard's
	// business, which is what makes it a folder rule rather than a mode rule.
	cscRepo(t, f, "switch-git")
	gitChat := cscChatBoundTo(t, f, "cnv git chat", "switch-git")
	if _, err := f.store.SwitchAgent(testCtx(t), f.caller(f.alice), gitChat.ID, f.profile); err != nil {
		t.Errorf("switching a git-bound chat to the ask profile: %v", err)
	}
}

// TestConversationSwitchAgentGuardIsNotWidenedByAnAbsentBinding is the guard's floor: a
// chat with NO binding (legal in a folder-free project, which is what the fixture's
// project was before these rows landed) is switched by the ordinary rules — the folder
// guard reads the binding, and an unbound chat has no folder to run in.
func TestConversationSwitchAgentGuardIsNotWidenedByAnAbsentBinding(t *testing.T) {
	f := cnvSetup(t)
	chat := f.cnvCreate(t, f.alice, "cnv unbound in a clean project", "")
	prof := cscOsUserProfile(t, f, "clean-os-user")
	if _, err := f.store.SwitchAgent(testCtx(t), f.caller(f.alice), chat.ID, prof); err != nil {
		t.Fatalf("switch an unbound chat to an os_user profile: %v", err)
	}
	if _, err := f.store.SwitchAgent(testCtx(t), f.caller(f.alice), chat.ID, f.profile); err != nil {
		t.Fatalf("and back: %v", err)
	}
}
