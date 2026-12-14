package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/api/auth"
	"github.com/dbirks/communication/internal/local"
	"github.com/dbirks/communication/internal/secrets"
	"github.com/dbirks/communication/internal/store/postgres"
)

// --- the command line ------------------------------------------------------

func TestParseLocalArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    localOptions
		wantErr bool
	}{
		{name: "defaults", args: nil, want: localOptions{}},
		{
			name: "every flag",
			args: []string{"--data-dir", "/tmp/comm", "--force", "--port", "8123", "--no-open"},
			want: localOptions{dataDir: "/tmp/comm", force: true, port: 8123, noOpen: true},
		},
		{
			name: "equals form and folders",
			args: []string{"--port=9", "repo", filepath.Join("a", "b")},
			want: localOptions{port: 9, folders: []string{"repo", filepath.Join("a", "b")}},
		},
		{name: "unknown flag", args: []string{"--nope"}, wantErr: true},
		{name: "port is a number", args: []string{"--port", "http"}, wantErr: true},
		// A port the listener cannot bind must be refused by the parser, not by the
		// bind after the bundle download, initdb and the whole migration set.
		{name: "port above 65535", args: []string{"--port", "70000"}, wantErr: true},
		{name: "negative port", args: []string{"--port", "-1"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseLocalArgs(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseLocalArgs(%v) accepted a bad command line: %+v", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseLocalArgs(%v): %v", tc.args, err)
			}
			if got.dataDir != tc.want.dataDir || got.force != tc.want.force ||
				got.port != tc.want.port || got.noOpen != tc.want.noOpen {
				t.Fatalf("parseLocalArgs(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
			if strings.Join(got.folders, ",") != strings.Join(tc.want.folders, ",") {
				t.Errorf("folders = %v, want %v", got.folders, tc.want.folders)
			}
		})
	}
}

func TestRunLocalHelp(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		var out, errOut strings.Builder
		if got := runLocal(context.Background(), []string{arg}, &out, &errOut); got != 0 {
			t.Fatalf("runLocal(%s) = %d, want 0", arg, got)
		}
		if want := "usage: communication local"; !strings.Contains(out.String(), want) {
			t.Errorf("runLocal(%s) stdout = %q, want it to contain %q", arg, out.String(), want)
		}
	}
}

// --- the root refusal ------------------------------------------------------

func TestRunLocalRefusesRoot(t *testing.T) {
	root := t.TempDir()
	var out, errOut strings.Builder
	deps := localDeps{
		geteuid: func() int { return 0 },
		// Nothing below the refusal may run: an opener that fails the test here
		// proves the command stopped at the uid check.
		openBrowser: func(context.Context, string) error {
			t.Error("a root refusal must not reach the browser")
			return nil
		},
	}
	// The data dir is a real, adoptable one, so the only possible refusal is the
	// uid: a root invocation must never be one that got as far as the layout.
	if got := runLocalWith(context.Background(), []string{"--data-dir", root}, &out, &errOut, deps); got != 2 {
		t.Fatalf("runLocalWith(as root) = %d, want 2", got)
	}
	if want := "communication local must not run as root"; !strings.Contains(errOut.String(), want) {
		t.Fatalf("stderr = %q, want it to say %q", errOut.String(), want)
	}
	if strings.Contains(errOut.String(), root) {
		t.Errorf("stderr = %q, want no data-dir complaint before the root refusal", errOut.String())
	}
}

// --- folders ---------------------------------------------------------------

// TestCheckFolders is L2's half of the folder arguments: L1 read them, warned that
// binding was not built yet and started without them. Now a folder that cannot be
// bound is a refusal (exit 2, before the cluster comes up), and one that can is
// returned in the shape the bind records — the resolved path, the base name, and
// what its version control is.
func TestCheckFolders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plain")
	git := filepath.Join(root, "repo")
	for _, d := range []string{dir, git} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(git, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "communication-data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// A relative argument is the operator's relative path, resolved: refusing
	// `communication local .` would be refusing the most natural way to say "here".
	t.Chdir(root)
	got, err := checkFolders([]string{"plain", git}, dataDir)
	if err != nil {
		t.Fatalf("checkFolders: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("folders = %d, want both arguments", len(got))
	}
	if got[0].checked.Path != dir {
		t.Errorf("first path = %q, want the argument resolved against the working directory: %q", got[0].checked.Path, dir)
	}
	if got[0].checked.Name != "plain" || got[0].checked.VCS != "none" {
		t.Errorf("first folder recorded as (%q,%q), want (plain,none)", got[0].checked.Name, got[0].checked.VCS)
	}
	if got[1].checked.VCS != "git" {
		t.Error("a folder with a .git was recorded as version control none")
	}

	for _, tc := range []struct {
		name string
		args []string
		part string
	}{
		{"empty argument", []string{""}, "empty folder argument"},
		{"missing", []string{filepath.Join(root, "not-here")}, "there is no folder"},
		{"a file", []string{filepath.Join(root, "file")}, "not a directory"},
		{"inside the data dir", []string{mkdirForTest(t, dataDir, "workspaces")}, "data dir"},
		{"the same folder twice", []string{dir, "./plain/"}, "same directory"},
		// The name collision the command CAN see before the cluster boots: two
		// directories with the same base name are two rows wanting one name, and the
		// project names its repositories once (migration 00001). Refusing it here is
		// the difference between an argument error printed before anything started and
		// a unique-constraint failure printed after (finding 3).
		{"two folders, one base name", []string{
			mkdirForTest(t, root, "work", "app"),
			mkdirForTest(t, root, "side", "app"),
		}, "already took"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "a file" {
				if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := checkFolders(tc.args, dataDir)
			if err == nil {
				t.Fatalf("checkFolders(%v) accepted %s", tc.args, tc.name)
			}
			if !strings.Contains(err.Error(), tc.part) {
				t.Errorf("error = %q, want it to name %q", err, tc.part)
			}
		})
	}

	// The home directory itself is refused without any configuration, because it is
	// the one folder that is not a project — it is the account.
	t.Run("home itself", func(t *testing.T) {
		t.Setenv("HOME", dir)
		if _, err := checkFolders([]string{dir}, dataDir); err == nil ||
			!strings.Contains(err.Error(), "home directory") {
			t.Errorf("checkFolders(HOME) = %v, want the home refusal", err)
		}
	})

	if got, err := checkFolders(nil, dataDir); err != nil || got != nil {
		t.Errorf("checkFolders(nil) = %v, %v, want no folders and no error", got, err)
	}
}

func mkdirForTest(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	return path
}

// lfBinder is the folder-bind seam of the local command: it answers the way
// postgres.ProjectStore.BindLocalFolder does, including the restart arm (an existing
// binding returned with created=false), because that difference is the whole reason
// a second `communication local ~/app` is the same command as the first.
//
// The name it answers is the STORE's rule rather than a re-implementation of it: the
// double calls postgres.CheckLocalFolder, the same exported function the real bind
// runs to derive a default label, so a folder called `my notes` comes back `my-notes`
// here exactly as it would from the database. A fake that returned
// `filepath.Base(in.Path)` instead would let the CLI's own test assert a sentence
// production is incapable of printing (finding 10).
type lfBinder struct {
	calls []postgres.LocalFolderInput
	paths map[string]postgres.Repository
	// created counts how many times each path was WRITTEN, which is the one number a
	// restart must not raise.
	created map[string]int
	err     error
	// nameTaken is the store's NAME-rule refusal, per path: the label the bind
	// derived is already a repository of the project.
	nameTaken map[string]*postgres.LocalFolderNameConflict
	// otherCasing is the store's path-rule refusal, per path: a row binds the same
	// folded path spelled differently, and the answer carries the row's path.
	otherCasing map[string]*postgres.LocalFolderBoundCasing
}

func (b *lfBinder) BindLocalFolder(_ context.Context, _ postgres.Caller, _ string, in postgres.LocalFolderInput) (postgres.Repository, bool, error) {
	b.calls = append(b.calls, in)
	if b.err != nil {
		return postgres.Repository{}, false, b.err
	}
	if c, bad := b.nameTaken[in.Path]; bad {
		return postgres.Repository{}, false, c
	}
	if c, bad := b.otherCasing[in.Path]; bad {
		return postgres.Repository{Path: c.BoundPath}, false, c
	}
	repo, seen := b.paths[in.Path]
	if seen {
		return repo, false, nil
	}
	name := in.Name
	if name == "" {
		checked, err := postgres.CheckLocalFolder(in.Path, "")
		if err != nil {
			return postgres.Repository{}, false, err
		}
		name = checked.Name
	}
	repo = postgres.Repository{
		ID: "r" + in.Path, Name: name, Path: in.Path,
		Kind: "local_folder", ExecutionPolicy: in.ExecutionPolicy,
	}
	b.paths[in.Path] = repo
	b.created[in.Path]++
	return repo, true, nil
}

// TestBindFoldersToIsIdempotentAndSaysSo is the CLI's own contract: one line per
// folder, printed whether or not this start wrote the row, and the facts the bind
// needs carried down to the store on every call.
func TestBindFoldersToIsIdempotentAndSaysSo(t *testing.T) {
	root := t.TempDir()
	app := mkdirForTest(t, root, "app")
	notes := mkdirForTest(t, root, "my notes")
	dataDir := mkdirForTest(t, root, "data")

	folders, err := checkFolders([]string{app, notes}, dataDir)
	if err != nil {
		t.Fatalf("checkFolders: %v", err)
	}
	binder := &lfBinder{paths: map[string]postgres.Repository{}, created: map[string]int{}}
	c := postgres.Caller{UserID: "u", OrganizationID: "o", IsOrgAdmin: true}

	var first strings.Builder
	if err := bindFoldersTo(context.Background(), binder, c, "project-1", dataDir, folders, &first); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	// The name in the line is the ROW's, and the row's name is the store's defaulting
	// rule: a folder called `my notes` is recorded as `my-notes`, because a repository
	// name is one filename-safe component (TestCheckLocalFolderAcceptsAndRecords pins
	// that against the real function, and the double above derives it the same way
	// rather than echoing the base name — finding 10). What is asserted here is the
	// shape of the sentence, the folder getting exactly one, and the line carrying the
	// label the operator will find in the UI.
	want := []string{
		"Folder ready: app (" + app + ")",
		"Folder ready: my-notes (" + notes + ")",
	}
	for _, w := range want {
		if !strings.Contains(first.String(), w) {
			t.Errorf("stdout = %q, want it to carry %q", first.String(), w)
		}
	}
	for _, call := range binder.calls {
		if !call.Local {
			t.Error("a bind was sent without the local fact: the store's guard 1 would refuse it, and rightly")
		}
		if call.DataDir != dataDir {
			t.Errorf("DataDir = %q, want the layout root the command prepared: %q", call.DataDir, dataDir)
		}
		if call.ExecutionPolicy != postgres.LocalFolderExecutionPolicy {
			t.Errorf("ExecutionPolicy = %q, want the one policy a folder admits", call.ExecutionPolicy)
		}
	}
	if len(binder.calls) != 2 {
		t.Fatalf("binds = %d, want one per argument", len(binder.calls))
	}

	// Restart. Same arguments, same data: the second run reuses both rows, prints
	// the same two lines, and the operator learns nothing new — which is correct,
	// because nothing new happened.
	var second strings.Builder
	if err := bindFoldersTo(context.Background(), binder, c, "project-1", dataDir, folders, &second); err != nil {
		t.Fatalf("restart bind: %v", err)
	}
	if second.String() != first.String() {
		t.Errorf("restart stdout = %q, want the same lines as the first start: %q", second.String(), first.String())
	}
	for path, writes := range binder.created {
		if writes != 1 {
			t.Errorf("%s was written %d times across the two starts, want exactly one", path, writes)
		}
	}
	if len(binder.calls) != 4 {
		t.Errorf("bind calls = %d, want one per folder per start", len(binder.calls))
	}

	// A bind that fails names the folder the operator typed, and stops the loop: a
	// command that bound half the arguments and exited 0 would be the trial's worst
	// failure mode — a folder silently missing from the UI.
	failing := &lfBinder{paths: map[string]postgres.Repository{}, created: map[string]int{},
		err: errors.New("database is busy")}
	var out strings.Builder
	err = bindFoldersTo(context.Background(), failing, c, "project-1", dataDir, folders, &out)
	if err == nil {
		t.Fatal("a failing bind reported no error")
	}
	if !strings.Contains(err.Error(), app) {
		t.Errorf("error = %q, want it to name the folder that failed (%s)", err, app)
	}
	if out.String() != "" {
		t.Errorf("stdout = %q, want no Folder ready line for a bind that did not land", out.String())
	}
	// A runtime failure stays exit 1: nothing about the operator's arguments is wrong.
	if errors.Is(err, errLocalFolderArgument) {
		t.Error("a database failure was marked as an argument refusal, so the command would exit 2")
	}

	// The two refusals that ARE about the arguments, and that only the database can
	// see: the name the folder derived is already taken, and the path collides
	// case-folded with a binding. Each gets a sentence an operator can act on, the
	// exit-2 mark runLocal maps to a configuration refusal, and no `Folder ready`
	// line (finding 3: the constraint text after a booted cluster is not an answer).
	taken := &lfBinder{
		paths: map[string]postgres.Repository{}, created: map[string]int{},
		nameTaken: map[string]*postgres.LocalFolderNameConflict{
			app: {Name: "app", Path: app},
		},
	}
	var takenOut strings.Builder
	err = bindFoldersTo(context.Background(), taken, c, "project-1", dataDir, folders, &takenOut)
	if err == nil {
		t.Fatal("a name-colliding bind reported no error")
	}
	if !errors.Is(err, errLocalFolderArgument) {
		t.Errorf("error = %v, want it marked as an argument refusal (exit 2)", err)
	}
	for _, want := range []string{"already a repository of the Local project", app} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if takenOut.String() != "" {
		t.Errorf("stdout = %q, want no Folder ready line for a refused bind", takenOut.String())
	}

	folded := &lfBinder{
		paths: map[string]postgres.Repository{}, created: map[string]int{},
		otherCasing: map[string]*postgres.LocalFolderBoundCasing{
			notes: {BoundPath: filepath.Join(root, "MY-NOTES"), AskedPath: notes},
		},
	}
	var foldedOut strings.Builder
	err = bindFoldersTo(context.Background(), folded, c, "project-1", dataDir, folders, &foldedOut)
	if err == nil {
		t.Fatal("a case-folded path collision reported no error")
	}
	if !errors.Is(err, errLocalFolderArgument) {
		t.Errorf("error = %v, want it marked as an argument refusal (exit 2)", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(root, "MY-NOTES")) {
		t.Errorf("error = %q, want it to name the path that IS bound", err)
	}
	// The loop stops at the refusal, so the folder before it printed and this one did
	// not: the assertion is about the REFUSED folder, not about the whole stream.
	if strings.Contains(foldedOut.String(), "Folder ready: my-notes") {
		t.Errorf("stdout = %q, want no Folder ready line for the refused bind", foldedOut.String())
	}

	// And the restart whose path is only spelled differently: the row's path is what
	// the line prints, never the argument's (finding 4).
	spelled := &lfBinder{
		paths: map[string]postgres.Repository{
			app: {ID: "r-app", Name: "app", Path: filepath.Join(root, "APP"), Kind: "local_folder"},
		},
		created: map[string]int{},
	}
	var spelledOut strings.Builder
	if err := bindFoldersTo(context.Background(), spelled, c, "project-1", dataDir, folders, &spelledOut); err != nil {
		t.Fatalf("bind with a stored path of another spelling: %v", err)
	}
	if !strings.Contains(spelledOut.String(), "Folder ready: app ("+filepath.Join(root, "APP")+")") {
		t.Errorf("stdout = %q, want the line to carry the row's path", spelledOut.String())
	}
	if strings.Contains(spelledOut.String(), "("+app+")") {
		t.Errorf("stdout = %q, want the argument's spelling NOT to be reported as the bound path", spelledOut.String())
	}
}

// TestLocalAlreadyRunningRefusesFolderArguments is finding 7: the second invocation
// holds the mint bearer, which authorises the mint route and nothing else — binding
// lives behind the session cookie and the CSRF echo. Running it against a live
// instance used to print a fresh link, exit 0, and say nothing about the folder the
// operator named. Now it refuses, names what it did not bind, and exits 2.
func TestLocalAlreadyRunningRefusesFolderArguments(t *testing.T) {
	dir := preparedLocalDir(t)
	folder := mkdirForTest(t, t.TempDir(), "app")
	localWriteSecret(t, dir, localMintFile, "mint-token\n")
	localWriteRun(t, dir, 4321)
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	deps := localDeps{
		geteuid: func() int { return 1000 },
		// A client that fails every request: if the refusal were not first, this
		// invocation would be waiting on a mint it never gets an answer from, and the
		// exit code would be 1 rather than the argument refusal's 2.
		client:      &http.Client{Timeout: 250 * time.Millisecond},
		mintURL:     func(int) string { return "http://127.0.0.1:1/auth/local/mint" },
		openBrowser: func(context.Context, string) error { return nil },
		alreadyWait: 500 * time.Millisecond,
	}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open", folder},
		&out, &errOut, deps); got != 2 {
		t.Fatalf("second invocation with a folder argument = %d, want 2 (stdout %q stderr %q)",
			got, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "communication is already running; add folders in the app or restart it") {
		t.Errorf("stderr = %q, want the refusal that names what to do instead", errOut.String())
	}
	if !strings.Contains(errOut.String(), folder) {
		t.Errorf("stderr = %q, want it to name the folder that was not bound", errOut.String())
	}
	// And the mint was not attempted: the refusal happens before the wait, because
	// the arguments are unusable against a running instance either way, and printing
	// a link as though the command had gone through is the lie being fixed.
	if strings.Contains(out.String(), "Open:") {
		t.Errorf("stdout = %q, want no sign-in link printed alongside a refusal", out.String())
	}
}

// --- the environment the stack starts with ---------------------------------

func TestLocalEnvIsTheTable(t *testing.T) {
	layout := mustLocalResolve(t, filepath.Join(t.TempDir(), "data"))
	const url = "postgres://communication:pw@127.0.0.1:5433/communication?sslmode=disable"
	set, unset := localEnv(layout, url, "http://127.0.0.1:8080", 8080,
		localGitID{name: "Ada", email: "ada@example"})

	want := map[string]string{
		"COMMUNICATION_DATABASE_URL":         url,
		"COMMUNICATION_PUBLIC_URL":           "http://127.0.0.1:8080",
		"COMMUNICATION_LISTEN_ADDR":          "127.0.0.1:8080",
		"COMMUNICATION_REPLICA_NAME":         "local",
		"COMMUNICATION_COOKIE_SECURE":        "false",
		"COMMUNICATION_SECRET_KEYRING":       layout.Keyring,
		"COMMUNICATION_ARTIFACT_BACKEND":     "local",
		"COMMUNICATION_ARTIFACT_ROOT":        layout.Artifacts,
		"COMMUNICATION_WORKSPACE_ROOT":       layout.Workspaces,
		"COMMUNICATION_REPOS_ROOT":           layout.Repos,
		"COMMUNICATION_SANDBOX_ENFORCEMENT":  "permissive-dev",
		"COMMUNICATION_SANDBOX_HOME":         layout.SandboxHome,
		"COMMUNICATION_SANDBOX_POLICY_DIR":   layout.SandboxPolicy,
		"COMMUNICATION_SANDBOX_SELFTEST_DIR": filepath.Join(layout.Root, "sandbox-selftest"),
		"COMMUNICATION_ALLOW_FILE_GIT_URLS":  "true",
		"COMMUNICATION_WORKER_NAME":          "local",
		// ADR-0097 § 2 with ADR-0096's "local seeds visuals on": the embedded
		// worker only delivers the tool when this names serve, so the local
		// profile must set it (loopback, the same server as the public URL).
		"COMMUNICATION_VISUALS_URL":       "http://127.0.0.1:8080",
		"COMMUNICATION_AGENT_GIT_NAME":    "Ada",
		"COMMUNICATION_AGENT_GIT_EMAIL":   "ada@example",
		"COMMUNICATION_RATE_AUTH_PER_MIN": "0",
		"COMMUNICATION_RATE_AUTH_BURST":   "0",
		"COMMUNICATION_WORKER_HEARTBEAT":  "10s",
		"COMMUNICATION_WORKER_CAPACITY":   "1",
	}
	for name, value := range want {
		if got := set[name]; got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	for _, name := range []string{
		"COMMUNICATION_RATE_ASSISTANT_PER_MIN", "COMMUNICATION_RATE_ASSISTANT_BURST",
		"COMMUNICATION_RATE_ISSUES_PER_MIN", "COMMUNICATION_RATE_ISSUES_BURST",
		"COMMUNICATION_RATE_MAX_STREAMS", "COMMUNICATION_TRUSTED_PROXY_HOPS",
	} {
		if set[name] != "0" {
			t.Errorf("%s = %q, want 0: one browser drives many streams from one IP", name, set[name])
		}
	}

	// Every writable path is under the data root: the defaults are the lab's
	// /var/lib/communication paths, which a laptop user cannot write.
	for _, name := range []string{"COMMUNICATION_SECRET_KEYRING", "COMMUNICATION_ARTIFACT_ROOT",
		"COMMUNICATION_WORKSPACE_ROOT", "COMMUNICATION_REPOS_ROOT",
		"COMMUNICATION_SANDBOX_HOME", "COMMUNICATION_SANDBOX_POLICY_DIR"} {
		if !strings.HasPrefix(set[name], layout.Root+string(filepath.Separator)) {
			t.Errorf("%s = %q is not under the data root %s", name, set[name], layout.Root)
		}
	}
	// The two storage roots are siblings, never nested: the worker's
	// AssertNothingBut rejects foreign entries inside a workspace root.
	if rel, err := filepath.Rel(set["COMMUNICATION_WORKSPACE_ROOT"], set["COMMUNICATION_REPOS_ROOT"]); err != nil ||
		!strings.HasPrefix(rel, "..") {
		t.Errorf("repos %q must be a sibling of workspaces %q",
			set["COMMUNICATION_REPOS_ROOT"], set["COMMUNICATION_WORKSPACE_ROOT"])
	}
	// The enforcement label is honest, never relabelled (ADR-0096 § 2.5): the
	// local profile names the weakest real mode rather than claiming `required`.
	if set["COMMUNICATION_SANDBOX_ENFORCEMENT"] != "permissive-dev" {
		t.Errorf("sandbox enforcement = %q", set["COMMUNICATION_SANDBOX_ENFORCEMENT"])
	}

	// Nothing OIDC- or preview-shaped is SET, and everything the operator's shell
	// may already carry is explicitly UNSET.
	for name := range set {
		for _, bad := range []string{"OIDC", "PREVIEW", "WORKER_LAUNCHER"} {
			if strings.Contains(name, bad) {
				t.Errorf("local mode must not set %s", name)
			}
		}
	}
	wantUnset := []string{
		auth.EnvIssuer, auth.EnvBrowserIssuer, auth.EnvClientID, auth.EnvClientSecret,
		auth.EnvProvidersFile, auth.EnvBootstrapAdminSubjects,
		"COMMUNICATION_PREVIEW_HOST", api.EnvPreviewBaseURL,
		"COMMUNICATION_PREVIEW_TOKEN_SECRET", "COMMUNICATION_PREVIEW_TOKEN_SECRET_FILE",
		"COMMUNICATION_PREVIEW_TOKEN_TTL",
		"COMMUNICATION_WORKER_LAUNCHER", api.EnvHSTS,
	}
	seen := map[string]bool{}
	for _, name := range unset {
		if seen[name] {
			t.Errorf("%s is unset twice", name)
		}
		seen[name] = true
	}
	for _, name := range wantUnset {
		if !seen[name] {
			t.Errorf("%s must be unset for the local stack", name)
		}
	}
	if len(unset) != len(wantUnset) {
		t.Errorf("unset has %d entries, want the %d documented ones", len(unset), len(wantUnset))
	}
}

func TestApplyLocalEnvSetsUnsetsAndRestores(t *testing.T) {
	// One variable the operator already had, one the local profile must clear out
	// of the inherited environment, and one the operator did not set at all.
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://team@db/team")
	t.Setenv("COMMUNICATION_PREVIEW_BASE_URL", "https://preview.team.example")
	os.Unsetenv("COMMUNICATION_ARTIFACT_ROOT")

	restore, err := applyLocalEnv(
		map[string]string{
			"COMMUNICATION_DATABASE_URL":  "postgres://communication@127.0.0.1:1/communication",
			"COMMUNICATION_ARTIFACT_ROOT": "/data/artifacts",
		},
		[]string{"COMMUNICATION_PREVIEW_BASE_URL"},
	)
	if err != nil {
		t.Fatalf("applyLocalEnv: %v", err)
	}
	defer restore()
	if got := os.Getenv("COMMUNICATION_DATABASE_URL"); !strings.Contains(got, "127.0.0.1:1") {
		t.Errorf("DATABASE_URL = %q after apply, want the local one", got)
	}
	if got := os.Getenv("COMMUNICATION_PREVIEW_BASE_URL"); got != "" {
		t.Errorf("PREVIEW_BASE_URL = %q after apply, want it unset", got)
	}
	if got := os.Getenv("COMMUNICATION_ARTIFACT_ROOT"); got != "/data/artifacts" {
		t.Errorf("ARTIFACT_ROOT = %q after apply", got)
	}

	restore()
	if got := os.Getenv("COMMUNICATION_DATABASE_URL"); !strings.Contains(got, "team@db") {
		t.Errorf("DATABASE_URL = %q after restore, want the operator's value back", got)
	}
	if got := os.Getenv("COMMUNICATION_PREVIEW_BASE_URL"); got != "https://preview.team.example" {
		t.Errorf("PREVIEW_BASE_URL = %q after restore, want the operator's value back", got)
	}
	if _, ok := os.LookupEnv("COMMUNICATION_ARTIFACT_ROOT"); ok {
		t.Error("ARTIFACT_ROOT must be unset again, not set to the empty string")
	}
}

// --- the run file, the mint token, the keyring ----------------------------

func TestLocalRunFileRoundTripAndModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), localRunFile)
	if err := writeLocalRunFile(path, 4321); err != nil {
		t.Fatalf("writeLocalRunFile: %v", err)
	}
	if perm := mustLocalMode(t, path); perm != 0o600 {
		t.Errorf("%s mode = %o, want 600", localRunFile, perm)
	}
	port, err := readLocalRunPort(path)
	if err != nil {
		t.Fatalf("readLocalRunPort: %v", err)
	}
	if port != 4321 {
		t.Errorf("port = %d, want 4321", port)
	}

	// A file that names no usable port is a refusal, never a fallback to a guess.
	for _, junk := range []string{"", "{}", `{"port":0}`, `{"port":70000}`, "not json"} {
		if err := os.WriteFile(path, []byte(junk), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readLocalRunPort(path); err == nil {
			t.Errorf("readLocalRunPort accepted %q", junk)
		}
	}
	if _, err := readLocalRunPort(filepath.Join(filepath.Dir(path), "absent")); err == nil {
		t.Error("readLocalRunPort accepted a missing file")
	}
}

func TestWriteLocalSecretIsAlwaysSixHundred(t *testing.T) {
	path := filepath.Join(t.TempDir(), localMintFile)
	if err := writeLocalSecret(path, "token\n"); err != nil {
		t.Fatalf("writeLocalSecret: %v", err)
	}
	if perm := mustLocalMode(t, path); perm != 0o600 {
		t.Errorf("mint token mode = %o, want 600", perm)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalSecret(path, "next\n"); err != nil {
		t.Fatalf("writeLocalSecret: %v", err)
	}
	if perm := mustLocalMode(t, path); perm != 0o600 {
		t.Errorf("mint token mode = %o after a rewrite, want 600", perm)
	}
}

func TestRandomLocalTokenIsFreshEntropy(t *testing.T) {
	seen := map[string]bool{}
	for range 3 {
		tok, err := randomLocalToken()
		if err != nil {
			t.Fatal(err)
		}
		raw, derr := decodeBase64URL(tok)
		if derr != nil || len(raw) != 32 {
			t.Fatalf("token %q is not 32 bytes of base64url: %v", tok, derr)
		}
		if seen[tok] {
			t.Fatal("two tokens were identical")
		}
		seen[tok] = true
	}
}

func TestEnsureKeyringKeyIsGeneratedOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keyring")
	if err := ensureKeyringKey(dir); err != nil {
		t.Fatalf("ensureKeyringKey: %v", err)
	}
	if perm := mustLocalMode(t, dir); perm != 0o700 {
		t.Errorf("keyring dir mode = %o, want 700", perm)
	}
	path := filepath.Join(dir, localKeyringKey)
	if perm := mustLocalMode(t, path); perm != 0o600 {
		t.Errorf("key file mode = %o, want 600", perm)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.TrimSpace(string(first))) != 64 {
		t.Errorf("key file = %q, want 64 hex characters", strings.TrimSpace(string(first)))
	}
	// What this command writes is what the keyring loader reads: the seam between
	// local mode and internal/secrets, and a mismatch is an exit-2 serve.
	keyring, err := secrets.LoadKeyring(dir)
	if err != nil {
		t.Fatalf("the generated keyring does not load: %v", err)
	}
	if len(keyring.KeyIDs()) != 1 || keyring.KeyIDs()[0] != localKeyringKey {
		t.Errorf("keyring generations = %v, want exactly %s", keyring.KeyIDs(), localKeyringKey)
	}

	if err := ensureKeyringKey(dir); err != nil {
		t.Fatalf("second ensureKeyringKey: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Error("ensureKeyringKey rotated an existing master key: every stored secret would be unreadable")
	}
}

// --- the second invocation -------------------------------------------------

// TestLocalAlreadyRunningMintsAFreshLink covers the one path a user of a running
// instance can take: the lock is held, so ask the server for a new link with the
// mint token, print it, open it, and exit 0. The running server stands in here as
// an httptest handler that answers exactly like auth.handleLocalMint.
func TestLocalAlreadyRunningMintsAFreshLink(t *testing.T) {
	const token = "mint-token-value"

	var sawMethod, sawAuth, sawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath, sawMethod, sawAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		// The URL is this server's own sign-in link, on the port the run file
		// records — exactly what auth.handleLocalMint builds off its PublicURL.
		_, _ = fmt.Fprintf(w, `{"url":"http://%s/auth/local?secret=freshsecret"}`, r.Host)
	}))
	defer srv.Close()
	wantURL := fmt.Sprintf("http://127.0.0.1:%d/auth/local?secret=freshsecret", localSrvPort(srv))

	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, token+"\n")
	localWriteRun(t, dir, localPortOf(t, srv))
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	opened := ""
	deps := localDeps{
		geteuid: func() int { return 1000 },
		client:  srv.Client(),
		mintURL: func(int) string { return srv.URL + "/auth/local/mint" },
		openBrowser: func(_ context.Context, url string) error {
			opened = url
			return nil
		},
	}
	// No --no-open: the browser opener is expected to be called with the URL.
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir}, &out, &errOut, deps); got != 0 {
		t.Fatalf("second invocation against a running instance = %d, want 0 (stderr %q)", got, errOut.String())
	}
	if sawPath != "/auth/local/mint" || sawMethod != http.MethodPost {
		t.Errorf("mint request = %s %s, want POST /auth/local/mint", sawMethod, sawPath)
	}
	if sawAuth != "Bearer "+token {
		t.Errorf("mint request Authorization = %q, want the bearer token from %s", sawAuth, localMintFile)
	}
	if want := "Communication is already running. Open: " + wantURL; !strings.Contains(out.String(), want) {
		t.Errorf("stdout = %q, want it to contain %q", out.String(), want)
	}
	if opened != wantURL {
		t.Errorf("browser opened %q, want %q", opened, wantURL)
	}
	if strings.Contains(out.String(), token) {
		t.Error("stdout leaked the mint token")
	}
}

// TestLocalAlreadyRunningHonoursNoOpen guards --no-open where ignoring it is only
// visible in a side effect: the URL is printed either way, so the assertion has to
// be about the browser call itself, not about stdout.
func TestLocalAlreadyRunningHonoursNoOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"url":"http://%s/auth/local?secret=x"}`, r.Host)
	}))
	defer srv.Close()

	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, "tok\n")
	localWriteRun(t, dir, localPortOf(t, srv))
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	opened := make([]string, 0, 1)
	deps := localDeps{
		geteuid: func() int { return 1000 },
		client:  srv.Client(),
		mintURL: func(int) string { return srv.URL + "/auth/local/mint" },
		openBrowser: func(_ context.Context, url string) error {
			opened = append(opened, url)
			return nil
		},
	}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"}, &out, &errOut, deps); got != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", got, errOut.String())
	}
	if !strings.Contains(out.String(), "already running") {
		t.Errorf("stdout = %q", out.String())
	}
	if len(opened) != 0 {
		t.Errorf("--no-open opened %d browser(s) (%v); it must open none", len(opened), opened)
	}
}

// TestLocalAlreadyRunningRejectsAForeignMintURL is the guard on the mint response.
// The bearer this invocation just POSTed is a login credential, so the answer from
// whatever owns that port is only usable as a login link if it is one: printed or
// opened, a link to another host or scheme hands the operator's session to them.
func TestLocalAlreadyRunningRejectsAForeignMintURL(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"another host", `{"url":"http://evil.example/auth/local?secret=x"}`},
		{"https", `{"url":"https://127.0.0.1:1/auth/local?secret=x"}`},
		{"the wrong port", `{"url":"http://127.0.0.1:2/auth/local?secret=x"}`},
		{"another path", `{"url":"http://127.0.0.1:1/evil"}`},
		{"no secret", `{"url":"http://127.0.0.1:1/auth/local"}`},
		{"not a URL", `{"url":"//127.0.0.1:1/auth/local?secret=x"}`},
		{"empty", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			dir := preparedLocalDir(t)
			localWriteSecret(t, dir, localMintFile, "tok\n")
			localWriteRun(t, dir, 1)
			release := holdLocalLock(t, dir)
			defer release()

			var out, errOut strings.Builder
			deps := localDeps{
				geteuid:     func() int { return 1000 },
				client:      srv.Client(),
				mintURL:     func(int) string { return srv.URL + "/auth/local/mint" },
				alreadyWait: 200 * time.Millisecond,
				openBrowser: func(_ context.Context, url string) error {
					t.Errorf("opened %q after refusing the mint response", url)
					return nil
				},
			}
			if got := runLocalWith(context.Background(), []string{"--data-dir", dir}, &out, &errOut, deps); got != 1 {
				t.Fatalf("code = %d, want 1 (stderr %q)", got, errOut.String())
			}
			if out.Len() != 0 {
				t.Errorf("stdout = %q, want nothing printed", out.String())
			}
		})
	}
}

// TestLocalAlreadyRunningWaitsForAnInstanceThatIsStarting is the cold-start case:
// the lock is held, and the run file appears only after the bundle download,
// initdb and every migration. Telling the operator to stop a starting instance is
// the wrong advice, so the command waits, says so once, and mints.
func TestLocalAlreadyRunningWaitsForAnInstanceThatIsStarting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"url":"http://%s/auth/local?secret=fresh"}`, r.Host)
	}))
	defer srv.Close()

	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, "tok\n")
	release := holdLocalLock(t, dir)
	defer release()

	// The "other instance" publishes its port 300 ms into this run's wait.
	go func() {
		time.Sleep(300 * time.Millisecond)
		localWriteRun(t, dir, localPortOf(t, srv))
	}()

	var out, errOut strings.Builder
	deps := localDeps{
		geteuid:     func() int { return 1000 },
		client:      srv.Client(),
		mintURL:     func(int) string { return srv.URL + "/auth/local/mint" },
		alreadyWait: 30 * time.Second,
		openBrowser: func(context.Context, string) error { return nil },
	}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"}, &out, &errOut, deps); got != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", got, errOut.String())
	}
	if n := strings.Count(errOut.String(), "still starting"); n != 1 {
		t.Errorf("stderr = %q, want the starting notice exactly once", errOut.String())
	}
	if !strings.Contains(out.String(), "already running") {
		t.Errorf("stdout = %q, want the fresh link", out.String())
	}
}

func TestLocalAlreadyRunningWithoutARunFile(t *testing.T) {
	// A lock held by an instance that never publishes a run file (an older build,
	// or one that died between the lock and the file): wait it out, then say so in
	// terms of a starting instance, and name the run file once — the same path
	// twice on two lines read like two problems.
	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, "tok\n")
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	deps := localDeps{geteuid: func() int { return 1000 }, alreadyWait: 300 * time.Millisecond}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"}, &out, &errOut, deps); got != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", got, errOut.String())
	}
	if !strings.Contains(errOut.String(), localRunFile) {
		t.Errorf("stderr = %q, want it to name the missing %s", errOut.String(), localRunFile)
	}
	if !strings.Contains(errOut.String(), "still starting") {
		t.Errorf("stderr = %q, want it to say the other instance is still starting", errOut.String())
	}
	if n := strings.Count(errOut.String(), localRunFile); n > 1 {
		t.Errorf("stderr names %s %d times, want the path once: %q", localRunFile, n, errOut.String())
	}
}

func TestLocalAlreadyRunningMintRefused(t *testing.T) {
	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, "stale\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	localWriteRun(t, dir, localPortOf(t, srv))
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	deps := localDeps{
		geteuid: func() int { return 1000 },
		client:  srv.Client(),
		mintURL: func(int) string { return srv.URL + "/auth/local/mint" },
	}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"}, &out, &errOut, deps); got != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", got, errOut.String())
	}
	if !strings.Contains(errOut.String(), "refused to mint") {
		t.Errorf("stderr = %q, want the refusal explained", errOut.String())
	}
}

func TestLocalAlreadyRunningInstanceGone(t *testing.T) {
	// The run file can name a port nothing listens on any more — a predecessor
	// killed with SIGKILL, its lock released by the kernel. Fail honestly.
	dir := preparedLocalDir(t)
	localWriteSecret(t, dir, localMintFile, "tok\n")
	localWriteRun(t, dir, freeLocalPort(t))
	release := holdLocalLock(t, dir)
	defer release()

	var out, errOut strings.Builder
	deps := localDeps{geteuid: func() int { return 1000 }, alreadyWait: 300 * time.Millisecond}
	if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"}, &out, &errOut, deps); got != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", got, errOut.String())
	}
	if !strings.Contains(errOut.String(), "cannot reach the running instance") {
		t.Errorf("stderr = %q, want it to say the instance is unreachable", errOut.String())
	}
}

// --- shutdown accounting ----------------------------------------------------

// TestLocalCollectCodesTimesOutAndForcesAFailureCode guards the shutdown rule the
// deferred cleanup depends on: a component that outlives the drain budget is
// orphaned, and the defers that follow restore the environment and stop PostgreSQL
// under it. Reporting that as a clean exit 0 would be the one thing an operator
// cannot act on.
func TestLocalCollectCodesTimesOutAndForcesAFailureCode(t *testing.T) {
	codes := make(chan int, 2)
	codes <- 0
	var errOut strings.Builder
	got, timedOut := localCollectCodes(codes, 2, 100*time.Millisecond)
	localWarnDrain(&errOut, timedOut, len(got), 2)
	if !timedOut {
		t.Fatal("localCollectCodes reported a clean drain with one component missing")
	}
	if len(got) != 1 {
		t.Errorf("codes = %v, want the one that arrived", got)
	}
	if !strings.Contains(errOut.String(), "still running after") {
		t.Errorf("stderr = %q, want the warning the timeout owes the operator", errOut.String())
	}
	if code := localExitCode(got, timedOut); code < 1 {
		t.Errorf("localExitCode(%v, %v) = %d, want at least 1", got, timedOut, code)
	}
	// Complete, both clean: still 0. The rule is about the missing component, not
	// about being nervous.
	if code := localExitCode([]int{0, 0}, false); code != 0 {
		t.Errorf("localExitCode({0,0}, false) = %d, want 0", code)
	}
	if code := localExitCode([]int{0, 2}, false); code != 2 {
		t.Errorf("localExitCode({0,2}, false) = %d, want the worst, 2", code)
	}
}

// TestLocalInterruptedIsAboutTheSignal, not the text: Ctrl-C before readiness must
// exit the way Ctrl-C after it does, and a real failure must not be excused by the
// same code path.
func TestLocalInterruptedIsAboutTheSignal(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if !localInterrupted(cancelled, context.Canceled) {
		t.Error("a cancelled context and context.Canceled is not an interruption?")
	}
	// A cancelled context answers the same question from the other side: the
	// readiness wait returns ctx.Err(), and the signal context of a runLocal that
	// is being stopped is cancelled whether or not the caller also wrapped it.
	if !localInterrupted(context.Background(), context.Canceled) {
		t.Error("context.Canceled is not an interruption?")
	}
	live := context.Background()
	if localInterrupted(live, errors.New("dial tcp: connection refused")) {
		t.Error("a real failure must never be reported as a clean stop")
	}
}

// TestWriteLocalSecretLeavesNoTempFile is the other half of the atomic write: the
// rename means a concurrent reader never sees a truncated run file, and the
// cleanup means the secrets tree does not accumulate what the rename consumed.
func TestWriteLocalSecretLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, localRunFile)
	for _, v := range []string{"first\n", strings.Repeat("x", 4096) + "\n", "last\n"} {
		if err := writeLocalSecret(path, v); err != nil {
			t.Fatalf("writeLocalSecret: %v", err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != localRunFile {
		t.Errorf("%s holds %v, want exactly %s", dir, entries, localRunFile)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "last\n" {
		t.Errorf("content = %q, want the last write whole", raw)
	}
	if perm := mustLocalMode(t, path); perm != 0o600 {
		t.Errorf("mode = %o, want 600 after two rewrites", perm)
	}
}

// --- the serve seam --------------------------------------------------------

// TestRunServeCannotReachLocalAuth is the invariant the whole local profile
// rests on: the team mode's identity still comes from the environment and still
// refuses to start without an issuer, because serveOverrides{} carries no Auth
// and auth.ConfigFromEnv never sets Local. No stray environment variable can
// turn a team replica into a server that signs in whoever presents a string.
func TestRunServeCannotReachLocalAuth(t *testing.T) {
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://communication@postgres:5432/communication?sslmode=disable")
	t.Setenv("COMMUNICATION_PUBLIC_URL", "http://localhost:18080")
	t.Setenv(auth.EnvIssuer, "")
	t.Setenv(auth.EnvClientID, "")
	t.Setenv(auth.EnvProvidersFile, "")

	for _, tc := range []struct {
		name string
		call func(out, errOut io.Writer) int
	}{
		{"serve", func(o, e io.Writer) int { return runServe(context.Background(), nil, o, e) }},
		{"serve with the zero overrides", func(o, e io.Writer) int {
			return runServeWith(context.Background(), nil, o, e, serveOverrides{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut strings.Builder
			if got := tc.call(&out, &errOut); got != 2 {
				t.Fatalf("%s() = %d, want 2", tc.name, got)
			}
			for _, want := range []string{"COMMUNICATION_OIDC_ISSUER", "COMMUNICATION_OIDC_CLIENT_ID"} {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("%s stderr = %q, want it to name %s", tc.name, errOut.String(), want)
				}
			}
		})
	}
}

// TestServeOverridesAuthIsValidated proves the seam validates a hand-built
// configuration the way ConfigFromEnv does: a local arm missing its launch
// secret, and a team arm missing its issuer, are both startup refusals rather
// than a server that fails every sign-in.
//
// The local arm is refused unless the override came with the loopback port it is
// served on (ADR-0096 § 4.3): `runServe` passes no override at all, and a launch
// secret without the Host guard of § 4.5 is a login server anyone on the machine
// — or on the LAN, once something proxies the port — could drive.
func TestServeOverridesAuthIsValidated(t *testing.T) {
	bad := auth.Config{PublicURL: "http://127.0.0.1:1",
		Local: &auth.LocalConfig{Subject: "local", Issuer: "local://x"}}
	if _, err := (serveOverrides{Auth: &bad, LoopbackPort: 1}).authConfig(); err == nil {
		t.Error("serveOverrides accepted a local config with no launch secret")
	}
	if _, err := (serveOverrides{Auth: &auth.Config{PublicURL: "http://127.0.0.1:1"}}).authConfig(); err == nil {
		t.Error("serveOverrides accepted a team config with no issuer")
	}
	good := auth.Config{
		PublicURL:    "http://127.0.0.1:1",
		CookieSecure: false,
		Local:        &auth.LocalConfig{Secret: "s", Subject: "local", Issuer: "local://communication"},
	}
	cfg, err := (serveOverrides{Auth: &good, LoopbackPort: 1}).authConfig()
	if err != nil {
		t.Fatalf("serveOverrides rejected a sound local config: %v", err)
	}
	if cfg.Local == nil || cfg.CookieSecure {
		t.Errorf("authConfig() lost the local arm: %+v", cfg)
	}
	if _, err := (serveOverrides{Auth: &good}).authConfig(); err == nil {
		t.Error("serveOverrides accepted a local config with no loopback port to guard it")
	}
	var out, errOut strings.Builder
	if got := runServeWith(context.Background(), nil, &out, &errOut,
		serveOverrides{Auth: &good}); got != 2 {
		t.Errorf("runServeWith(local config, no LoopbackPort) = %d, want 2 (stderr %q)", got, errOut.String())
	}
	// A public URL with no scheme would produce a broken redirect: refused even
	// though the team arm's Validate is quiet about it, exactly as ConfigFromEnv.
	team := auth.Config{Issuer: "https://idp", ClientID: "c", PublicURL: "localhost:18080"}
	if _, err := (serveOverrides{Auth: &team}).authConfig(); err == nil {
		t.Error("serveOverrides accepted a PUBLIC_URL with no scheme")
	}
}

// TestRunLocalWithBadFlagsAndRootNeverTouchesTheProcessEnv guards the seam from
// the command's side: every refusal happens before a single os.Setenv, so an
// embedded run leaks no local configuration into the tests after it.
// TestRunLocalRefusesAPortOutOfRange is finding 4's whole point: the refusal has
// to arrive before the data dir is claimed, let alone before the bundle download,
// initdb and 44 migrations that used to stand between a typo and the message.
func TestRunLocalRefusesAPortOutOfRange(t *testing.T) {
	for _, arg := range []string{"70000", "-1", "65536"} {
		dir := t.TempDir()
		var out, errOut strings.Builder
		deps := localDeps{geteuid: func() int { return 1000 }}
		if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--port", arg},
			&out, &errOut, deps); got != 2 {
			t.Errorf("--port %s = %d, want 2 (stderr %q)", arg, got, errOut.String())
		}
		if !strings.Contains(errOut.String(), "not a port") {
			t.Errorf("stderr = %q, want the port named as the problem", errOut.String())
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("--port %s created %v in the data dir; the refusal must touch nothing", arg, entries)
		}
	}
}

// TestRunLocalRefusesATempDataDirBeforeItBoots is ADR-0019 P9 as a command-line
// fact rather than as a component's dying breath. The local profile derives its
// artifact root from the data dir, and internal/artifacts refuses an artifact root
// under the system temp tree — a sandboxed agent writes /tmp (probes
// C-TMP1/C-TMP3), so a root there is a root the agent could have planted. That
// refusal used to land after the bundle download, `initdb` and every migration,
// as `artifacts: invalid input` on a component's stderr plus
// "a component exited before the API became ready", which reads like a broken
// install; it is one argument, so it is now refused like one: exit 2, before the
// boot, without creating the directory it refuses.
func TestRunLocalRefusesATempDataDirBeforeItBoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the temp roots of ADR-0019 P9 are unix paths")
	}
	deps := localDeps{
		geteuid: func() int { return 1000 },
		// Nothing below the refusal may run: a browser call here means the command
		// got past its own argument check.
		openBrowser: func(context.Context, string) error {
			t.Error("a data-dir refusal must not reach the browser")
			return nil
		},
	}
	for _, under := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		if _, err := os.Stat(under); err != nil {
			t.Skipf("%s is not on this machine", under)
		}
		dir := filepath.Join(under, fmt.Sprintf("communication-test-%d-data", os.Getpid()))
		var out, errOut strings.Builder
		if got := runLocalWith(context.Background(), []string{"--data-dir", dir, "--no-open"},
			&out, &errOut, deps); got != 2 {
			t.Errorf("--data-dir %s = %d, want 2 (stderr %q)", dir, got, errOut.String())
		}
		if !strings.Contains(errOut.String(), "is under the system temp directory") {
			t.Errorf("stderr = %q, want the temp tree named as the reason", errOut.String())
		}
		if !strings.Contains(errOut.String(), dir) {
			t.Errorf("stderr = %q, want the refused path named back", errOut.String())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("a refused --data-dir exists (%v); the refusal must touch nothing", err)
		}
	}
}

func TestRunLocalRefusalsLeaveTheEnvironmentAlone(t *testing.T) {
	t.Setenv("COMMUNICATION_WORKSPACE_ROOT", "")
	t.Setenv("COMMUNICATION_LISTEN_ADDR", "")
	before := os.Environ()

	deps := localDeps{geteuid: func() int { return 0 }}
	if got := runLocalWith(context.Background(), []string{"--data-dir", t.TempDir()},
		&strings.Builder{}, &strings.Builder{}, deps); got != 2 {
		t.Fatalf("root refusal = %d, want 2", got)
	}
	if got := runLocalWith(context.Background(), []string{"--port", "not-a-number"},
		&strings.Builder{}, &strings.Builder{}, deps); got != 2 {
		t.Fatalf("bad flags = %d, want 2", got)
	}
	if len(os.Environ()) != len(before) {
		t.Error("a refused run changed the process environment")
	}
	for _, name := range []string{"COMMUNICATION_WORKSPACE_ROOT", "COMMUNICATION_LISTEN_ADDR"} {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			t.Errorf("%s = %q after a refused run, want it still unset", name, v)
		}
	}
}

// --- helpers ---------------------------------------------------------------

func mustLocalResolve(t *testing.T, root string) local.Layout {
	t.Helper()
	l, err := local.Resolve(root)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", root, err)
	}
	return l
}

func mustLocalMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func decodeBase64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

// preparedLocalDir is a data dir that has been through Prepare: the marker file,
// the 0700 layout, the secrets tree. It is the state a second `communication
// local` invocation finds, and Lock refuses anything less (an unmarked non-empty
// directory is someone else's).
//
// It is NOT a `t.TempDir()` and it cannot be: a `--data-dir` inside the system
// temp tree is an argument refusal now (ADR-0019 P9, refused by
// `refuseTempDataDir` before anything boots) and `t.TempDir()` lives exactly
// there. The scratch tree below is removed in cleanup, so a unit test still
// leaves nothing behind; `COMMUNICATION_TEST_SCRATCH` points it elsewhere, the
// way `COMMUNICATION_TEST_EMBEDDED_PG_CACHE` points the gated run at CI's cache.
func preparedLocalDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(localScratchTree(t), "data")
	if err := mustLocalResolve(t, dir).Prepare(); err != nil {
		t.Fatalf("Prepare(%s): %v", dir, err)
	}
	return dir
}

// localScratchTree is one fresh directory outside the system temp tree, gone when
// the test ends.
func localScratchTree(t *testing.T) string {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("COMMUNICATION_TEST_SCRATCH"))
	if base == "" {
		home := os.Getenv("HOME")
		if home == "" {
			t.Fatal("a data-dir test needs HOME (or COMMUNICATION_TEST_SCRATCH): the data dir must sit outside the temp tree")
		}
		base = filepath.Join(home, ".cache", "communication-test")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatalf("create the scratch base %s: %v", base, err)
	}
	dir, err := os.MkdirTemp(base, strings.ReplaceAll(t.Name(), "/", "-")+
		"-")
	if err != nil {
		t.Fatalf("scratch dir under %s: %v", base, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// localWriteSecret and localWriteRun place the two per-instance files where the
// command keeps them (Root/secrets), using the production writers.
func localWriteSecret(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalSecret(filepath.Join(dir, "secrets", name), value); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func localWriteRun(t *testing.T, dir string, port int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalRunFile(filepath.Join(dir, "secrets", localRunFile), port); err != nil {
		t.Fatalf("%s: %v", localRunFile, err)
	}
}

// holdLocalLock takes the single-instance lock the command would take, so the
// invocation under test is genuinely the second one.
func holdLocalLock(t *testing.T, dir string) func() {
	t.Helper()
	release, err := mustLocalResolve(t, dir).Lock()
	if err != nil {
		t.Fatalf("Lock(%s): %v", dir, err)
	}
	return func() { _ = release() }
}

// localSrvPort is the port an httptest server is listening on: the port the run
// file must record for a test that stands in for the running instance.
func localSrvPort(srv *httptest.Server) int {
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return n
}

func localPortOf(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// localWaitStop is how long the harness waits for a cancelled `communication
// local` to leave: its own drain budget, plus the time PostgreSQL takes to be
// stopped and the instance files retired underneath it.
const localWaitStop = 90 * time.Second

// embeddedPGScratchDir is the scratch home for a gated test, per test name.
// COMMUNICATION_TEST_EMBEDDED_PG_CACHE overrides the base (CI points it at the
// directory the workflow's cache step warms, so the ~40 MB PostgreSQL bundle is
// fetched once per cache key); the default stays the pi-orch scratch path under
// $HOME, so a local run is unchanged. The override must be outside the temp
// tree: this directory doubles as HOME and the ancestor of the data dir, whose
// artifacts root internal/artifacts refuses under /tmp (RejectTempRoot,
// ADR-0019 P9).
func embeddedPGScratchDir(t *testing.T, name string) string {
	t.Helper()
	if base := strings.TrimSpace(os.Getenv("COMMUNICATION_TEST_EMBEDDED_PG_CACHE")); base != "" {
		if !filepath.IsAbs(base) {
			t.Fatalf("COMMUNICATION_TEST_EMBEDDED_PG_CACHE=%q is not an absolute path", base)
		}
		return filepath.Join(base, name)
	}
	return filepath.Join(os.Getenv("HOME"), ".cache", "pi-orch", "communication", "scratch", name)
}

// --- the end-to-end run against a real embedded PostgreSQL -----------------

// TestLocalEndToEndWithEmbeddedPostgreSQL is L1's acceptance gate: the command
// boots its own database, migrates it, seeds itself, serves the real API behind
// the loopback Host guard, signs a browser in with the printed link, survives a
// second invocation asking for a fresh one, and on cancellation leaves no
// postmaster behind. It is gated by COMMUNICATION_TEST_EMBEDDED_PG=1 because the
// first run on a machine downloads a ~40 MB PostgreSQL bundle; the bundle cache
// under the scratch directory is deliberately reused between runs.
// lfRepoView is the repository read of the end-to-end test: the six members the
// folder rows are judged on, decoded by the JSON names rather than the Go field
// names so the assertion is about the wire and not about a mirror of the view type.
type lfRepoView struct {
	Name            string  `json:"name"`
	Kind            string  `json:"kind"`
	Path            *string `json:"path"`
	DefaultBranch   string  `json:"default_branch"`
	LocalVCS        *string `json:"local_vcs"`
	ExecutionPolicy *string `json:"execution_policy"`
}

// lfStr renders an optional wire member for a failure message, where "<null>" is
// the interesting answer and printing a raw *string would print an address.
func lfStr(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestLocalEndToEndWithEmbeddedPostgreSQL(t *testing.T) {
	if os.Getenv("COMMUNICATION_TEST_EMBEDDED_PG") != "1" {
		t.Skip("set COMMUNICATION_TEST_EMBEDDED_PG=1 to run: downloads a ~40 MB PostgreSQL bundle on first use")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the /proc orphan check is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("communication local refuses to run as root, and so does this test")
	}

	home := embeddedPGScratchDir(t, "l1-cmd")
	// The bundle cache lives under HOME/cache and survives; the run tree (the data
	// dir, ≈50 MB of cluster) does not.
	cache := filepath.Join(home, "cache")
	run := filepath.Join(home, "run")
	// Removed here rather than by a t.Cleanup: the last run may have died mid-test,
	// and a cluster left holding LAST run's rows would make this run's folder bind
	// reuse rows for directories that no longer exist — the state in which every
	// assertion below, and the restart arm especially, would be measuring a fixture
	// instead of the command.
	if err := os.RemoveAll(run); err != nil {
		t.Fatalf("clear the previous run tree: %v", err)
	}
	data := filepath.Join(run, "xdg-data")
	for _, d := range []string{home, cache, data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("create %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CACHE_HOME", cache)
	// t.Setenv restores HOME afterwards; the scratch tree itself is left in place
	// on purpose, because deleting the PG bundle cache would make every run of
	// this test pay another download.

	root := filepath.Join(data, "communication")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Two folders to bind, ADR-0096 § 3's verification item 1 (`local <dir1> <dir2>`).
	// They are t.TempDir()s rather than paths under the scratch home because the
	// command refuses a folder that resolves inside the installation's own data dir,
	// and the whole point of the bind is that the directory survives the run: the
	// test asserts afterwards that the tree is what the command left it (finding 8 —
	// until now `deps.bindFolders` was never injected and no observed row proved the
	// real CLI bind at all).
	folderOne := mkdirForTest(t, t.TempDir(), "alpha")
	if err := os.WriteFile(filepath.Join(folderOne, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	folderTwo := mkdirForTest(t, t.TempDir(), "beta")
	if err := os.Mkdir(filepath.Join(folderTwo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	folders := []string{folderOne, folderTwo}

	first := newLocalHarness(t, root)
	first.startWith(ctx, cancel, t, folders)
	signIn := first.waitSignInURL(t, 8*time.Minute)

	// One honest line per folder, naming the directory the ROW binds — not the
	// argument's spelling and not a summary of intent.
	for _, f := range []struct{ name, path string }{{"alpha", folderOne}, {"beta", folderTwo}} {
		want := "Folder ready: " + f.name + " (" + f.path + ")"
		if !strings.Contains(first.out.String(), want) {
			t.Errorf("stdout lacks %q; got %q", want, localTail(first.out.String(), 2000))
		}
	}

	client := first.browser(t)
	resp := mustLocalGet(t, client, signIn)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET the sign-in URL = %d, want 302 (%s)", resp.StatusCode, localReadBody(t, resp))
	}
	if got := resp.Header.Get("Set-Cookie"); !strings.Contains(got, auth.CookieName+"=") ||
		!strings.Contains(got, "HttpOnly") || strings.Contains(got, "Secure") {
		t.Errorf("Set-Cookie = %q, want the session cookie, HttpOnly, and no Secure flag", got)
	}

	var me struct {
		DisplayName string `json:"display_name"`
		IsOrgAdmin  bool   `json:"is_org_admin"`
	}
	localGetJSON(t, client, first.apiURL()+"/api/v1/me", &me)
	if !me.IsOrgAdmin {
		t.Error("the local principal is not an org admin, so the UI could read nothing")
	}
	if me.DisplayName != localDisplayName {
		t.Errorf("display_name = %q, want %q", me.DisplayName, localDisplayName)
	}

	var projects struct {
		Items []struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
			Name string `json:"name"`
		} `json:"items"`
	}
	localGetJSON(t, client, first.apiURL()+"/api/v1/projects", &projects)
	if len(projects.Items) != 1 || projects.Items[0].Slug != localProjectSlug ||
		projects.Items[0].Name != localProjectName {
		t.Fatalf("projects = %+v, want exactly the one Local project", projects.Items)
	}

	// DNS rebinding is what the Host guard answers: this server, a name that is
	// not loopback, and a 421 before any handler sees the request.
	if code := localHostStatus(t, client, first.apiURL()+"/api/v1/system/health", "evil.example"); code != http.StatusMisdirectedRequest {
		t.Errorf("Host: evil.example = %d, want 421", code)
	}
	// And the guard is not a joke about ports either: another loopback name on
	// this server's own port is the answer a browser gives when it was told to
	// open localhost.
	if code := localHostStatus(t, client, first.apiURL()+"/api/v1/system/health",
		fmt.Sprintf("localhost:%d", first.port())); code == http.StatusMisdirectedRequest {
		t.Error("Host: localhost:<port> was refused, and a user who typed localhost would be locked out")
	}

	// A second invocation against the same data dir must not start a competing
	// stack: it asks the running one for a fresh link and exits 0.
	second := newLocalHarness(t, root)
	if code := second.runOnce(ctx, t); code != 0 {
		t.Fatalf("second invocation = %d, want 0 (stdout %q stderr %q)",
			code, second.out.String(), second.err.String())
	}
	// And the SAME invocation with folder arguments is the one thing it may not do
	// quietly (finding 7): the bearer the second run holds authorises the mint and
	// nothing else, so binding is out of reach and silence would be a dropped
	// argument. Refusal, named, at exit 2.
	secondFolders := newLocalHarness(t, root)
	if code := secondFolders.runOnceWith(ctx, t, folders); code != 2 {
		t.Errorf("second invocation with folder arguments = %d, want 2 (stdout %q stderr %q)",
			code, secondFolders.out.String(), secondFolders.err.String())
	}
	if !strings.Contains(secondFolders.err.String(), "communication is already running; add folders in the app or restart it") {
		t.Errorf("stderr = %q, want the refusal that says what to do instead", secondFolders.err.String())
	}
	for _, p := range folders {
		if !strings.Contains(secondFolders.err.String(), p) {
			t.Errorf("stderr = %q, want it to name the folder argument that was not bound: %s", secondFolders.err.String(), p)
		}
	}
	// The two folders the first invocation bound are the project's, on the real read
	// the UI makes, with the kind and the path the row carries — the end-to-end proof
	// that the CLI's bind wrote the shape the API serves (finding 8).
	var repos struct {
		Items []lfRepoView `json:"items"`
	}
	localGetJSON(t, client, first.apiURL()+"/api/v1/projects/"+projects.Items[0].ID+"/repos", &repos)
	if len(repos.Items) != 2 {
		t.Fatalf("repos = %+v, want exactly the two bound folders", repos.Items)
	}
	byName := map[string]lfRepoView{}
	for _, r := range repos.Items {
		byName[r.Name] = r
		if r.Kind != "local_folder" {
			t.Errorf("repository %q kind = %q, want local_folder on a folder row", r.Name, r.Kind)
		}
		if r.ExecutionPolicy == nil || *r.ExecutionPolicy != "os_user" {
			t.Errorf("repository %q execution_policy = %v, want the recorded opt-in", r.Name, lfStr(r.ExecutionPolicy))
		}
		// A folder has no branch: the row says so in the one value the column can
		// hold without inventing a name (ADR-0096 § 3.1, finding 11).
		if r.DefaultBranch != "" {
			t.Errorf("repository %q default_branch = %q, want the empty string on a folder row", r.Name, r.DefaultBranch)
		}
	}
	for name, path := range map[string]string{"alpha": folderOne, "beta": folderTwo} {
		got, ok := byName[name]
		if !ok {
			t.Errorf("no repository named %q; items = %+v", name, repos.Items)
			continue
		}
		if got.Path == nil || *got.Path != path {
			t.Errorf("%s path = %v, want the directory the argument named: %s", name, lfStr(got.Path), path)
		}
	}
	if v := byName["beta"].LocalVCS; v == nil || *v != "git" {
		t.Errorf("beta local_vcs = %v, want git: the folder held a .git when it was bound", lfStr(v))
	}
	if v := byName["alpha"].LocalVCS; v == nil || *v != "none" {
		t.Errorf("alpha local_vcs = %v, want none: a plain directory is recorded as one", lfStr(v))
	}
	fresh := regexp.MustCompile(`Open: (http://127\.0\.0\.1:\d+/auth/local\?secret=[^\s"]+)`).
		FindStringSubmatch(second.out.String())
	if fresh == nil {
		t.Fatalf("the second invocation printed no sign-in link: %q", second.out.String())
	}
	if strings.Contains(second.out.String(), strings.TrimPrefix(signIn, first.apiURL())) {
		t.Error("the second invocation reprinted the first launch secret: it is single-use")
	}
	redeem := first.browser(t)
	if resp := mustLocalGet(t, redeem, fresh[1]); resp.StatusCode != http.StatusFound {
		t.Fatalf("the re-minted link is dead: GET = %d", resp.StatusCode)
	}
	var me2 struct {
		IsOrgAdmin bool `json:"is_org_admin"`
	}
	localGetJSON(t, redeem, first.apiURL()+"/api/v1/me", &me2)
	if !me2.IsOrgAdmin {
		t.Error("the re-minted link did not open a session for the local admin")
	}

	// Ctrl-C. The command returns, and it returns clean. (The cleanup this run
	// registered will ask the same question and get the same cached answer.)
	cancel()
	if code := first.waitExit(t, localWaitStop); code != 0 {
		t.Fatalf("the run exited %d, want 0 (stderr tail %s)", code, localTail(first.err.String(), 2000))
	}

	// No postmaster may survive holding this cluster (ADR-0096 § 1.2: the same
	// lifecycle context that stops serve and worker stops PostgreSQL), and no
	// run file may claim a port that is gone.
	if pid, line := localProcessHolding(first.layout.PGData); pid != 0 {
		t.Errorf("a process still references the cluster: pid %d %s", pid, localTail(line, 400))
	}
	if _, err := os.Stat(filepath.Join(root, "secrets", localRunFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s survived shutdown (stat: %v)", localRunFile, err)
	}
	if _, err := os.Stat(filepath.Join(root, "secrets", localMintFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s survived shutdown (stat: %v)", localMintFile, err)
	}
	release, err := first.layout.Lock()
	if err != nil {
		t.Fatalf("the data dir is still locked after shutdown: %v", err)
	}
	_ = release()

	// Start again, WITH THE SAME TWO FOLDER ARGUMENTS: the rows survived, they
	// survived exactly once each, and the bind said "ready" rather than writing a
	// second row or refusing — the idempotent restart is the whole reason
	// `communication local ~/app` can be the command an operator runs every morning
	// (finding 8).
	third := newLocalHarness(t, root)
	thirdCtx, thirdCancel := context.WithCancel(context.Background())
	third.startWith(thirdCtx, thirdCancel, t, folders)
	thirdSignIn := third.waitSignInURL(t, 5*time.Minute)
	jar := third.browser(t)
	if resp := mustLocalGet(t, jar, thirdSignIn); resp.StatusCode != http.StatusFound {
		t.Fatalf("restarted instance: GET the sign-in link = %d, want 302", resp.StatusCode)
	}
	var after struct {
		Items []struct {
			Slug string `json:"slug"`
		} `json:"items"`
	}
	localGetJSON(t, jar, third.apiURL()+"/api/v1/projects", &after)
	if len(after.Items) != 1 || after.Items[0].Slug != localProjectSlug {
		t.Errorf("after the restart projects = %+v, want the one Local project and no duplicate", after.Items)
	}
	// The restart printed the two lines again — the folders ARE ready — and the
	// project still has exactly two of them, so "ready" was a reuse and not a second
	// binding of one directory under two names.
	for _, name := range []string{"alpha", "beta"} {
		if !strings.Contains(third.out.String(), "Folder ready: "+name+" (") {
			t.Errorf("restarted stdout lacks the Folder ready line for %s; got %q", name, localTail(third.out.String(), 2000))
		}
	}
	var afterRepos struct {
		Items []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"items"`
	}
	localGetJSON(t, jar, third.apiURL()+"/api/v1/projects/"+projects.Items[0].ID+"/repos", &afterRepos)
	if len(afterRepos.Items) != 2 {
		t.Errorf("after the restart repos = %+v, want the same two folder bindings and no duplicate", afterRepos.Items)
	}
	var users struct {
		Items []struct {
			DisplayName string `json:"display_name"`
		} `json:"items"`
	}
	localGetJSON(t, jar, third.apiURL()+"/api/v1/users", &users)
	if len(users.Items) != 1 {
		t.Errorf("after the restart users = %+v, want exactly one local principal", users.Items)
	}
}

// localHarness is one invocation of `communication local` whose output is being
// watched, plus what a test needs afterwards to check the debris.
type localHarness struct {
	out    *syncBuffer
	err    *syncBuffer
	layout local.Layout
	done   chan int
	url    string

	mu       sync.Mutex
	exit     int
	haveExit bool
}

func newLocalHarness(t *testing.T, root string) *localHarness {
	t.Helper()
	return &localHarness{
		out:    &syncBuffer{},
		err:    &syncBuffer{},
		layout: mustLocalResolve(t, root),
		done:   make(chan int, 1),
	}
}

func (h *localHarness) apiURL() string { return h.url }

func (h *localHarness) port() int {
	_, port, err := net.SplitHostPort(strings.TrimPrefix(h.url, "http://"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

// start launches the invocation in the background and registers its teardown with
// the test framework: cancel, then wait for the exit code. Two rules live here.
// The goroutine must never report to t — a t.Fatalf from a spawned goroutine is
// the "panic after test finished" that hides the real diagnostic — so every
// assertion about the run happens in the test goroutine, in waitExit. And the
// teardown is registered where the run starts, not where the test happens to
// finish: a failure anywhere below has to leave no goroutine and no postmaster
// holding this data dir for whatever test comes next.
func (h *localHarness) start(ctx context.Context, cancel context.CancelFunc, t *testing.T) {
	t.Helper()
	h.startWith(ctx, cancel, t, nil)
}

// startWith is start with positional folder arguments appended: ADR-0096 § 3's
// verification item 1 (`local <dir1> <dir2>`) is only observed if something boots
// the real command with real folders, which is the one thing a fake binder cannot
// prove (finding 8). Everything else about the run is unchanged, including the
// --no-open and the OS-chosen port, so the folder arm is the only difference a
// failure can be attributed to.
func (h *localHarness) startWith(ctx context.Context, cancel context.CancelFunc, t *testing.T, folders []string) {
	t.Helper()
	args := append([]string{"--no-open", "--port", "0"}, folders...)
	go func() { h.done <- runLocalWith(ctx, args, h.out, h.err, localDeps{}) }()
	t.Cleanup(func() {
		cancel()
		h.waitExit(t, 3*time.Minute)
	})
}

// waitExit returns the run's exit code, reporting it once however many callers
// ask (the test itself, then the cleanup).
func (h *localHarness) waitExit(t *testing.T, timeout time.Duration) int {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.haveExit {
		select {
		case h.exit = <-h.done:
			h.haveExit = true
		case <-time.After(timeout):
			t.Errorf("communication local did not exit within %s\nstdout:\n%s\nstderr:\n%s",
				timeout, localTail(h.out.String(), 2000), localTail(h.err.String(), 4000))
			h.exit = -1
			h.haveExit = true
		}
	}
	return h.exit
}

// runOnce is a blocking invocation: the second instance is expected to exit on
// its own, and its exit code is the assertion.
func (h *localHarness) runOnce(ctx context.Context, t *testing.T) int {
	t.Helper()
	return h.runOnceWith(ctx, t, nil)
}

// runOnceWith is runOnce with positional folder arguments, for the arm of the
// second invocation that has some (ADR-0096 § 3's refusal to drop them).
func (h *localHarness) runOnceWith(ctx context.Context, t *testing.T, folders []string) int {
	t.Helper()
	res := make(chan int, 1)
	args := append([]string{"--no-open", "--port", "0"}, folders...)
	go func() {
		res <- runLocalWith(ctx, args, h.out, h.err, localDeps{})
	}()
	select {
	case code := <-res:
		return code
	case <-time.After(60 * time.Second):
		t.Fatal("the second invocation neither printed a link nor exited")
		return -1
	}
}

// waitSignInURL reads the printed banner out of the command's stdout, which is
// the only channel the launch secret is ever written to.
func (h *localHarness) waitSignInURL(t *testing.T, timeout time.Duration) string {
	t.Helper()
	re := regexp.MustCompile(`Sign in: (http://127\.0\.0\.1:(\d+)/auth/local\?secret=[^\s"]+)`)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if m := re.FindStringSubmatch(h.out.String()); m != nil {
			h.url = "http://127.0.0.1:" + m[2]
			return m[1]
		}
		select {
		case code := <-h.done:
			t.Fatalf("communication local exited (code %d) before printing a sign-in URL\nstdout:\n%s\nstderr:\n%s",
				code, localTail(h.out.String(), 2000), localTail(h.err.String(), 4000))
		case <-time.After(time.Second):
		}
	}
	t.Fatalf("no sign-in URL within %s\nstdout:\n%s\nstderr:\n%s", timeout,
		localTail(h.out.String(), 2000), localTail(h.err.String(), 4000))
	return ""
}

// browser is a client with a cookie jar that does not follow the sign-in
// redirect, so a test sees the Set-Cookie of the exchange the way the browser
// does.
func (h *localHarness) browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func mustLocalGet(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func localGetJSON(t *testing.T, client *http.Client, url string, dst any) {
	t.Helper()
	resp := mustLocalGet(t, client, url)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", url, resp.StatusCode, localReadBody(t, resp))
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func localReadBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return string(body)
}

// localHostStatus sends a request whose Host header names someone else: Go
// exposes that through Request.Host while the URL stays the real one, so the
// connection still arrives here — which is exactly what a rebinding attack
// looks like from the server's side.
func localHostStatus(t *testing.T, client *http.Client, url, host string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s with Host %s: %v", url, host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// localProcessHolding returns the pid and command line of any live process whose
// command line names dir — the postmaster of a given cluster, in practice.
func localProcessHolding(dir string) (int, string) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		line := strings.ReplaceAll(string(raw), "\x00", " ")
		if strings.Contains(line, dir) {
			return pid, line
		}
	}
	return 0, ""
}

func localTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
