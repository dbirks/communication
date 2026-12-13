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

func TestValidateFolders(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := validateFolders([]string{dir}, &out); err != nil {
		t.Fatalf("validateFolders(%s): %v", dir, err)
	}
	if want := "Folder binding arrives with the next step (L2); ignoring: " + dir; !strings.Contains(out.String(), want) {
		t.Errorf("stdout = %q, want it to contain %q", out.String(), want)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing", []string{filepath.Join(dir, "not-here")}},
		{"not a directory", []string{file}},
		{"empty argument", []string{""}},
	} {
		if err := validateFolders(tc.args, &strings.Builder{}); err == nil {
			t.Errorf("validateFolders accepted %s", tc.name)
		}
	}
	if err := validateFolders(nil, &strings.Builder{}); err != nil {
		t.Errorf("no folders: %v", err)
	}
}

func TestRunLocalRefusesABadFolderBeforeTouchingAnything(t *testing.T) {
	// A typo'd folder must never reach the database, so the failure names the
	// folder and nothing else.
	missing := filepath.Join(t.TempDir(), "typo")
	var out, errOut strings.Builder
	deps := localDeps{geteuid: func() int { return 1000 }}
	if got := runLocalWith(context.Background(), []string{missing}, &out, &errOut, deps); got != 2 {
		t.Fatalf("runLocalWith(missing folder) = %d, want 2", got)
	}
	if !strings.Contains(errOut.String(), missing) {
		t.Errorf("stderr = %q, want it to name %s", errOut.String(), missing)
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
		"COMMUNICATION_AGENT_GIT_NAME":       "Ada",
		"COMMUNICATION_AGENT_GIT_EMAIL":      "ada@example",
		"COMMUNICATION_RATE_AUTH_PER_MIN":    "0",
		"COMMUNICATION_RATE_AUTH_BURST":      "0",
		"COMMUNICATION_WORKER_HEARTBEAT":     "10s",
		"COMMUNICATION_WORKER_CAPACITY":      "1",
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
func preparedLocalDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := mustLocalResolve(t, dir).Prepare(); err != nil {
		t.Fatalf("Prepare(%s): %v", dir, err)
	}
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
	data := filepath.Join(home, "run", "xdg-data")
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

	first := newLocalHarness(t, root)
	first.start(ctx, cancel, t)
	signIn := first.waitSignInURL(t, 8*time.Minute)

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

	// Start again: the rows survived, and they survived exactly once each.
	third := newLocalHarness(t, root)
	thirdCtx, thirdCancel := context.WithCancel(context.Background())
	third.start(thirdCtx, thirdCancel, t)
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
	go func() { h.done <- runLocalWith(ctx, []string{"--no-open", "--port", "0"}, h.out, h.err, localDeps{}) }()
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
	res := make(chan int, 1)
	go func() {
		res <- runLocalWith(ctx, []string{"--no-open", "--port", "0"}, h.out, h.err, localDeps{})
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
