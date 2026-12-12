package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// testFileToken returns a well-formed orchestrator token for a token file —
// cot_ plus exactly 43 characters of the base64url alphabet — derived
// deterministically from seed, so each test gets a distinct token without
// hand-counting characters. The token-file shape is enforced by the CLI,
// so every test token file must hold a token of this shape.
func testFileToken(seed string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	var h uint64
	for _, r := range seed {
		h = h*1099511628211 + uint64(r)
	}
	var b strings.Builder
	b.WriteString("cot_")
	for b.Len() < 47 {
		h = h*2862933555777941757 + 3037000493
		b.WriteByte(alphabet[h%uint64(len(alphabet))])
	}
	return b.String()
}

// fakeOrchestrator records every request and answers the session routes the
// way serve does.
type fakeOrchestrator struct {
	t        *testing.T
	token    string
	requests []*http.Request
	bodies   []string
}

func (f *fakeOrchestrator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, string(b))
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"title":"Unauthenticated","detail":"The orchestrator token is not valid."}`))
		return
	}
	j := func(code int, v string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(v))
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/v1/orchestrator/project":
		j(200, `{"project_id":"p","repositories":[{"name":"communication","orchestrator_answers":"routine"}],"agents":[{"id":"a1","name":"Claude Code","launcher":"claude-code"}]}`)
	case r.Method == "GET" && r.URL.Path == "/api/v1/orchestrator/sessions":
		j(200, `{"sessions":[{"id":"s1","title":"Run tests","repository":"communication","state":"waiting","pending_prompt":true}]}`)
	case r.Method == "POST" && r.URL.Path == "/api/v1/orchestrator/sessions":
		j(201, `{"id":"s2","title":"run go test","agent":"Claude Code"}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/transcript":
		j(200, `{"lines":["[orchestrator] run go test ./...","[tool completed] go test ./..."],"after":42}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/busy/messages":
		// serve answers a busy session with the turn_in_progress problem type.
		j(409, `{"type":"https://communication.dev/errors/turn-in-progress","title":"Turn In Progress","detail":"A turn is already queued or running for this conversation."}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/notctl/messages":
		// A 409 that is NOT turn_in_progress: the CLI must report the detail.
		j(409, `{"type":"https://communication.dev/errors/not-controller","title":"Not the Controller","detail":"another worker owns this session"}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/messages":
		j(202, `{"turn_id":"t","status":"queued"}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/wait":
		j(200, `{"reason":"prompt_pending","session":{"id":"s1","state":"waiting","pending_prompts":[{"id":"p1","tool_kind":"execute","tool_title":"go test ./...","options":[{"option_id":"allow_once","label":"Allow once"}]}]}}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s3/wait":
		j(200, `{"reason":"turn_ended","session":{"id":"s3","state":"idle"}}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s4/wait":
		j(200, `{"reason":"timeout","session":{"id":"s4","state":"running"}}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1":
		j(200, `{"id":"s1","state":"waiting","pending_prompts":[{"id":"p1","tool_kind":"execute","tool_title":"go test ./...","options":[{"option_id":"allow_once","label":"Allow once"}]}]}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/prompts/p1":
		j(200, `{"id":"p1","decided_by_kind":"orchestrator"}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/prompts/p2":
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"title":"Not Allowed","detail":"repository answer level off"}`))
	default:
		j(404, `{"title":"Not Found","detail":"No such session in this project."}`)
	}
}

// sessionsEnv points the CLI at srv with a token file, and fails the test if
// the token ever reaches the environment.
func sessionsEnv(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "orchestrator-token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", srv.URL+"/")
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", path)
}

func runSess(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"sessions"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func TestSessionsCLI(t *testing.T) {
	token := testFileToken("cli-main")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)

	cases := []struct {
		name      string
		args      []string
		code      int
		stdout    []string
		stderr    []string
		stderrNot []string
		method    string
		path      string
		bodyHas   string
		rawQuery  string
	}{
		{name: "project", args: []string{"project"}, stdout: []string{"communication — routine", "Claude Code (claude-code)"}, method: "GET", path: "/api/v1/orchestrator/project"},
		{name: "list", args: []string{"list", "--state", "waiting", "--repo", "communication"}, stdout: []string{"s1", "waiting", "Run tests"}, method: "GET", path: "/api/v1/orchestrator/sessions", rawQuery: "repo=communication&state=waiting"},
		{name: "read", args: []string{"read", "s1", "--after", "7"}, stdout: []string{"[tool completed] go test ./...", "--after 42"}, path: "/api/v1/orchestrator/sessions/s1/transcript", rawQuery: "after=7"},
		{name: "send", args: []string{"send", "s1", "then", "run", "pnpm", "test"}, stdout: []string{"Sent to s1."}, method: "POST", path: "/api/v1/orchestrator/sessions/s1/messages", bodyHas: `"text":"then run pnpm test"`},
		{name: "send busy", args: []string{"send", "busy", "hello"}, code: 1, stderr: []string{"busy", "communication sessions wait busy"}},
		{name: "send not-controller", args: []string{"send", "notctl", "hello"}, code: 1, stderr: []string{"another worker owns this session"}, stderrNot: []string{"busy", "wait notctl"}},
		{name: "start", args: []string{"start", "--repo", "communication", "--agent", "Claude Code", "run go test ./..."}, stdout: []string{"Started s2", "sessions wait s2"}, method: "POST", path: "/api/v1/orchestrator/sessions", bodyHas: `"agent":"Claude Code"`},
		{name: "wait", args: []string{"wait", "s1", "--timeout", "30"}, stdout: []string{"waiting on a prompt", "answer s1 p1 <option>", "allow_once"}, rawQuery: "timeout=30"},
		{name: "prompts", args: []string{"prompts", "s1"}, stdout: []string{"prompt p1 [execute] go test ./..."}},
		{name: "answer", args: []string{"answer", "s1", "p1", "allow_once"}, stdout: []string{"Answered p1 with allow_once."}, method: "POST", bodyHas: `"option_id":"allow_once"`},
		{name: "answer refused", args: []string{"answer", "s1", "p2", "allow_once"}, code: 1, stderr: []string{"repository answer level off", "HTTP 403"}},
		{name: "unknown session", args: []string{"read", "nope"}, code: 1, stderr: []string{"No such session"}},
		{name: "unknown command", args: []string{"frobnicate"}, code: 2, stderr: []string{"unknown command"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(fake.requests)
			code, stdout, stderr := runSess(tc.args...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d; stdout=%q stderr=%q", code, tc.code, stdout, stderr)
			}
			for _, s := range tc.stdout {
				if !strings.Contains(stdout, s) {
					t.Errorf("stdout %q lacks %q", stdout, s)
				}
			}
			for _, s := range tc.stderr {
				if !strings.Contains(stderr, s) {
					t.Errorf("stderr %q lacks %q", stderr, s)
				}
			}
			for _, s := range tc.stderrNot {
				if strings.Contains(stderr, s) {
					t.Errorf("stderr %q must not contain %q", stderr, s)
				}
			}
			if strings.Contains(stdout+stderr, token) {
				t.Fatalf("the token was printed")
			}
			if len(fake.requests) > before {
				r := fake.requests[len(fake.requests)-1]
				body := fake.bodies[len(fake.bodies)-1]
				if tc.method != "" && r.Method != tc.method {
					t.Errorf("method %s, want %s", r.Method, tc.method)
				}
				if tc.path != "" && r.URL.Path != tc.path {
					t.Errorf("path %s, want %s", r.URL.Path, tc.path)
				}
				if tc.rawQuery != "" && r.URL.RawQuery != tc.rawQuery {
					t.Errorf("query %q, want %q", r.URL.RawQuery, tc.rawQuery)
				}
				if tc.bodyHas != "" && !strings.Contains(body, tc.bodyHas) {
					t.Errorf("body %s lacks %s", body, tc.bodyHas)
				}
				// The token travels only in the Authorization header.
				if strings.Contains(r.URL.String(), token) || strings.Contains(body, token) {
					t.Errorf("the token left the Authorization header")
				}
				for k, vs := range r.Header {
					if k == "Authorization" {
						continue
					}
					if strings.Contains(strings.Join(vs, " "), token) {
						t.Errorf("the token is in header %s", k)
					}
				}
			}
		})
	}
}

func TestSessionsCLIJSON(t *testing.T) {
	token := testFileToken("json")
	srv := httptest.NewServer(&fakeOrchestrator{t: t, token: token})
	defer srv.Close()
	sessionsEnv(t, srv, token)
	code, stdout, _ := runSess("--json", "list")
	var v map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &v) != nil || v["sessions"] == nil {
		t.Fatalf("--json list: exit %d, %q", code, stdout)
	}
}

func TestSessionsCLITokenOnlyFromFile(t *testing.T) {
	token := testFileToken("env-token")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", srv.URL)
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN", token)
	code, stdout, stderr := runSess("list")
	if code != 1 || !strings.Contains(stderr, "token file") {
		t.Fatalf("missing token file: exit %d stderr %q", code, stderr)
	}
	if len(fake.requests) != 0 {
		t.Fatalf("a request was sent without a token file")
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}

	// A wrong token: the server's 401 is reported, the token is not.
	wrong := testFileToken("wrong-token")
	sessionsEnv(t, srv, wrong)
	code, stdout, stderr = runSess("list")
	if code != 1 || !strings.Contains(stderr, "not valid") || strings.Contains(stdout+stderr, wrong) {
		t.Fatalf("wrong token: exit %d stdout %q stderr %q", code, stdout, stderr)
	}

	// No URL: refuses before reading anything.
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", "")
	if code, _, stderr := runSess("list"); code != 1 || !strings.Contains(stderr, "COMMUNICATION_ORCHESTRATOR_URL") {
		t.Fatalf("no URL: exit %d stderr %q", code, stderr)
	}
}

func TestSessionsCLIRedirectNotFollowed(t *testing.T) {
	// A 3xx must never be followed: Go would forward the Authorization header
	// to the same hostname on another port, leaking the orchestrator token.
	token := testFileToken("redirect")
	var secondRequests int
	var secondSawAuth bool
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondRequests++
		if r.Header.Get("Authorization") != "" {
			secondSawAuth = true
		}
		_, _ = w.Write([]byte(`{"sessions":[]}`))
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/api/v1/orchestrator/sessions", http.StatusFound)
	}))
	defer first.Close()
	sessionsEnv(t, first, token)
	code, stdout, stderr := runSess("list")
	if code == 0 {
		t.Fatalf("a redirect exited 0; stdout=%q stderr=%q", stdout, stderr)
	}
	if secondRequests != 0 || secondSawAuth {
		t.Fatalf("the redirect was followed: second server saw %d requests, auth=%v", secondRequests, secondSawAuth)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}
}

func TestSessionsCLIJSONStrict(t *testing.T) {
	token := testFileToken("json-strict")
	big := `{"padding":"` + strings.Repeat("x", (4<<20)+64) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v1/orchestrator/sessions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("this is <b>not</b> JSON"))
		case "/api/v1/orchestrator/project":
			_, _ = w.Write([]byte(big))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"title":"Not Found","detail":"No such session in this project."}`))
		}
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)

	// A 2xx body that is not valid JSON: error, and the body is never printed.
	code, stdout, stderr := runSess("--json", "list")
	if code == 0 || !strings.Contains(stderr, "JSON") {
		t.Fatalf("non-JSON --json body: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, "this is") {
		t.Fatalf("the body was printed: %q %q", stdout, stderr)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}

	// A body that hits the read cap: error.
	code, stdout, stderr = runSess("--json", "project")
	if code == 0 || !strings.Contains(stderr, "cap") {
		t.Fatalf("oversized --json body: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(stdout) > 0 || strings.Contains(stderr, "padding") || strings.Contains(stdout+stderr, token) {
		t.Fatalf("the oversized body or token was printed")
	}

	// --json on an error: non-zero exit, the problem's detail, no raw body.
	code, stdout, stderr = runSess("--json", "read", "nope")
	if code != 1 || !strings.Contains(stderr, "No such session") || stdout != "" {
		t.Fatalf("--json error: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestSessionsCLIHomeDefaultTokenPath(t *testing.T) {
	token := testFileToken("home-default")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	home := t.TempDir()
	dir := filepath.Join(home, ".communication")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orchestrator-token"), []byte(token+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", srv.URL)
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", "")
	code, stdout, stderr := runSess("list")
	if code != 0 || !strings.Contains(stdout, "s1") {
		t.Fatalf("HOME default token path: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}
}

func TestSessionsCLITokenFileEmpty(t *testing.T) {
	token := testFileToken("empty-file")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	for name, content := range map[string]string{"empty": "", "whitespace": "  \t\n "} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orchestrator-token")
			if err := os.WriteFile(path, []byte(content), 0o400); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", srv.URL)
			t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", path)
			before := len(fake.requests)
			code, stdout, stderr := runSess("list")
			if code != 1 || !strings.Contains(stderr, "empty") {
				t.Fatalf("empty token file: exit %d stderr=%q", code, stderr)
			}
			if len(fake.requests) != before {
				t.Fatalf("a request was sent with an empty token file")
			}
			if strings.Contains(stdout+stderr, token) {
				t.Fatalf("the token was printed")
			}
		})
	}
}

func TestSessionsCLIWaitBranches(t *testing.T) {
	token := testFileToken("wait-branches")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)

	code, stdout, stderr := runSess("wait", "s3")
	if code != 0 || !strings.Contains(stdout, "finished its turn") || !strings.Contains(stdout, "idle") {
		t.Fatalf("turn_ended: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}

	code, stdout, stderr = runSess("wait", "s4", "--timeout", "5")
	if code != 0 || !strings.Contains(stdout, "Still running after 5s") {
		t.Fatalf("timeout: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("the token was printed")
	}
}

func TestSessionsCLIStartRequiresRepo(t *testing.T) {
	token := testFileToken("start-repo")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)
	before := len(fake.requests)
	code, _, stderr := runSess("start", "--agent", "Claude Code", "run go test ./...")
	if code != 2 {
		t.Fatalf("start without --repo: exit %d, want 2; stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "start --repo R") {
		t.Errorf("stderr %q lacks the usage line", stderr)
	}
	if len(fake.requests) != before {
		t.Fatalf("a request was sent without --repo")
	}
	if strings.Contains(stderr, token) {
		t.Fatalf("the token was printed")
	}
}

// TestSessionsCLIConflictEdges: only a 409 whose type's last segment is
// exactly turn-in-progress prints the busy hint; a 409 body over the read cap
// keeps the cap error; every usage error exits 2.
func TestSessionsCLIConflictEdges(t *testing.T) {
	token := testFileToken("conflict-edges")
	big := `{"type":"https://communication.dev/errors/turn-in-progress","detail":"` + strings.Repeat("x", (4<<20)+64) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(409)
		switch r.URL.Path {
		case "/api/v1/orchestrator/sessions/near/messages":
			_, _ = w.Write([]byte(`{"type":"https://communication.dev/errors/not-turn-in-progress","detail":"Some other conflict."}`))
		default:
			_, _ = w.Write([]byte(big))
		}
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)

	code, _, stderr := runSess("send", "near", "hi")
	if code != 1 || strings.Contains(stderr, "busy") || !strings.Contains(stderr, "Some other conflict.") {
		t.Fatalf("near-miss type: exit %d stderr=%q", code, stderr)
	}
	code, _, stderr = runSess("send", "huge", "hi")
	if code != 1 || !strings.Contains(stderr, "cap") || strings.Contains(stderr, "busy") {
		t.Fatalf("oversized 409: exit %d stderr=%q", code, stderr)
	}
	for _, args := range [][]string{{"list", "--bogus"}, {"send", "only-id"}, {"start", "--repo", "r"}, {"answer", "a", "b"}} {
		if code, _, stderr := runSess(args...); code != 2 || strings.Contains(stderr, token) {
			t.Fatalf("%v: exit %d (want 2) stderr=%q", args, code, stderr)
		}
	}
}

// TestSessionsCLIJSONNoContent: a 204 carries no body. list needs one, so it
// fails with "empty response (HTTP 204)" under --json and plain alike; send and
// answer take no body and treat the 204 as success in both modes.
func TestSessionsCLIJSONNoContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	sessionsEnv(t, srv, testFileToken("no-content"))

	for _, args := range [][]string{{"--json", "list"}, {"list"}, {"--json", "read", "s1"}, {"read", "s1"}} {
		code, stdout, stderr := runSess(args...)
		if code != 1 || stdout != "" || !strings.Contains(stderr, "empty response (HTTP 204)") {
			t.Fatalf("204 %v: exit %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	for _, tc := range []struct {
		args   []string
		wants  string
		wants2 string
	}{
		{[]string{"send", "s1", "hi"}, "Sent to s1.\n", ""},
		{[]string{"--json", "send", "s1", "hi"}, "", ""},
		{[]string{"answer", "s1", "p1", "allow_once"}, "Answered p1 with allow_once.\n", ""},
		{[]string{"--json", "answer", "s1", "p1", "allow_once"}, "", ""},
	} {
		code, stdout, stderr := runSess(tc.args...)
		if code != 0 || stdout != tc.wants || stderr != tc.wants2 {
			t.Fatalf("204 %v: exit %d stdout=%q stderr=%q (want %q)", tc.args, code, stdout, stderr, tc.wants)
		}
	}
}

// TestSessionsCLIUsageExit2: every malformed command line (parse errors of
// read/wait FlagSets, missing session IDs, wrong arity) exits 2 and makes no
// network request.
func TestSessionsCLIUsageExit2(t *testing.T) {
	token := testFileToken("usage-exit-2")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)
	for _, args := range [][]string{
		{"read", "s1", "--bogus"},
		{"wait", "s1", "--bogus"},
		{"read"},
		{"wait"},
		{"prompts"},
		{"prompts", "--bogus"},
		{"send"},
		{"answer", "a"},
	} {
		before := len(fake.requests)
		code, stdout, stderr := runSess(args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr=%q", args, code, stderr)
		}
		if !strings.Contains(stderr, "usage: communication sessions") {
			t.Errorf("%v: stderr lacks the usage block", args)
		}
		if len(fake.requests) != before {
			t.Errorf("%v: a request was sent for a malformed command line", args)
		}
		if strings.Contains(stdout+stderr, token) {
			t.Fatalf("%v: the token was printed", args)
		}
	}
}

// TestSessionsCLISubcommandHelp: -h/--help for every subcommand exits 0, prints
// the sessions usage to stdout and makes no network request.
func TestSessionsCLISubcommandHelp(t *testing.T) {
	token := testFileToken("help")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)
	for _, args := range [][]string{
		{"project", "-h"}, {"project", "--help"},
		{"list", "-h"}, {"list", "--help"},
		{"read", "-h"}, {"read", "--help"}, {"read", "s1", "-h"},
		{"wait", "-h"}, {"wait", "s2", "--help"},
		{"prompts", "-h"}, {"prompts", "--help"},
		{"start", "-h"}, {"start", "--help"},
		// Help anywhere in the arguments, including where it would otherwise be
		// sent as message text or a prompt/option id.
		{"send", "-h"}, {"send", "s1", "-h"}, {"send", "s1", "hello", "--help"},
		{"answer", "-h", "p1", "allow_once"}, {"answer", "s1", "-h", "allow_once"},
		{"answer", "s1", "p1", "-h"}, {"prompts", "s1", "--help"},
		{"wait", "s1", "--timeout", "5", "--help"},
		{"list", "--state", "waiting", "-h"},
	} {
		before := len(fake.requests)
		code, stdout, stderr := runSess(args...)
		if code != 0 || !strings.Contains(stdout, "usage: communication sessions") {
			t.Fatalf("%v: exit %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		if len(fake.requests) != before {
			t.Fatalf("%v: help made a network request", args)
		}
		if strings.Contains(stdout+stderr, token) {
			t.Fatalf("%v: the token was printed", args)
		}
	}
}

// TestSessionsCLIConflict409: a 409 keeps its detail but never loses the
// status ("... (HTTP 409)"), a type URI with a #fragment is not busy, and an
// empty or non-JSON 409 body prints "Conflict (HTTP 409)".
func TestSessionsCLIConflict409(t *testing.T) {
	token := testFileToken("conflict-409")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(409)
		switch r.URL.Path {
		case "/api/v1/orchestrator/sessions/frag/messages":
			// The #fragment hides the busy type: this is NOT turn-in-progress.
			_, _ = w.Write([]byte(`{"type":"https://communication.dev/errors/other#turn-in-progress","title":"Other","detail":"queued elsewhere"}`))
		case "/api/v1/orchestrator/sessions/fragment/messages":
			// A ?query after the type must be dropped too.
			_, _ = w.Write([]byte(`{"type":"https://communication.dev/errors/turn-in-progress?x=1","detail":"A turn is running."}`))
		case "/api/v1/orchestrator/sessions/plaintext/messages":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("gateway says nope"))
		default:
			// empty body
		}
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)

	code, _, stderr := runSess("send", "frag", "hi")
	if code != 1 || strings.Contains(stderr, "busy") || !strings.Contains(stderr, "queued elsewhere") || !strings.Contains(stderr, "(HTTP 409)") {
		t.Fatalf("fragmented type: exit %d stderr=%q", code, stderr)
	}
	code, _, stderr = runSess("send", "fragment", "hi")
	if code != 1 || !strings.Contains(stderr, "busy") {
		t.Fatalf("query-suffixed busy type: exit %d stderr=%q", code, stderr)
	}
	code, _, stderr = runSess("send", "plaintext", "hi")
	if code != 1 || !strings.Contains(stderr, "Conflict (HTTP 409)") {
		t.Fatalf("non-JSON 409 body: exit %d stderr=%q", code, stderr)
	}
	code, _, stderr = runSess("send", "empty", "hi")
	if code != 1 || !strings.Contains(stderr, "Conflict (HTTP 409)") {
		t.Fatalf("empty 409 body: exit %d stderr=%q", code, stderr)
	}
	// --json agrees: same status suffix, no raw body.
	code, stdout, stderr := runSess("--json", "send", "empty", "hi")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "Conflict (HTTP 409)") {
		t.Fatalf("--json empty 409: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stderr, token) {
		t.Fatalf("the token was printed")
	}
}

// TestSessionsCLISanitizeOutput: server-derived strings are stripped of
// control characters (transcript lines keep \n and \t; error messages keep
// none) and error messages are capped at 512 bytes, rune-safe, with an
// ellipsis.
func TestSessionsCLISanitizeOutput(t *testing.T) {
	token := testFileToken("sanitize")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/orchestrator/sessions/s1/transcript":
			// Control characters the CLI must strip; \n and \t must survive.
			_, _ = w.Write([]byte(`{"lines":["A\u001b[31mB\u0000C\u0007D","D\ne\tf\rg"]}`))
		case "/api/v1/orchestrator/sessions/long/transcript":
			_, _ = w.Write([]byte(`{"lines":["` + strings.Repeat("\u00e9", 300) + `\u0000tail"]}`))
		case "/api/v1/orchestrator/sessions/big/transcript":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"title":"T","detail":"` + strings.Repeat("x", 700) + `\u001b"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)

	// Transcript lines: ESC/NUL/BEL/CR stripped; \n and \t kept.
	code, stdout, _ := runSess("read", "s1")
	if code != 0 {
		t.Fatalf("read: exit %d stdout=%q", code, stdout)
	}
	for _, bad := range []string{"\u001b", "\u0000", "\u0007", "\r"} {
		if strings.Contains(stdout, bad) {
			t.Errorf("stdout keeps control character %q: %q", bad, stdout)
		}
	}
	if !strings.Contains(stdout, "A[31mBCD") || !strings.Contains(stdout, "D\ne\tfg") {
		t.Errorf("transcript lines mangled: %q", stdout)
	}

	// A 700-byte error detail: capped at 512 bytes, rune-safe, ends in the
	// ellipsis, no control characters.
	code, _, stderr := runSess("read", "big")
	if code != 1 {
		t.Fatalf("big detail: exit %d", code)
	}
	msg := strings.TrimPrefix(strings.TrimRight(stderr, "\n"), "sessions: ")
	if !strings.HasSuffix(msg, "\u2026") {
		t.Errorf("capped message lacks the ellipsis: %q", msg)
	}
	if len(msg) > sessionsErrorCap+3 {
		t.Errorf("capped message is %d bytes, want <= %d+3", len(msg), sessionsErrorCap)
	}
	if !utf8.ValidString(msg) {
		t.Errorf("capped message is not valid UTF-8")
	}
	if strings.Contains(msg, "\u001b") {
		t.Errorf("error keeps a control character: %q", msg)
	}

	// A multi-byte line over the cap is still valid UTF-8 after stripping.
	code, stdout, _ = runSess("read", "long")
	if code != 0 || !utf8.ValidString(stdout) || strings.Contains(stdout, "\u0000") {
		t.Fatalf("long line: exit %d valid=%v", code, utf8.ValidString(stdout))
	}
}

// TestSessionsCLITokenNeverPrinted: the token from the token file and any
// cot_-shaped token are replaced with "[REDACTED]" in every server-derived
// string, including a 401 whose detail echoes "Bearer <token>".
func TestSessionsCLITokenNeverPrinted(t *testing.T) {
	token := testFileToken("filetoken")
	noop := strings.Repeat("a", 43) // a cot_ token that is not the file token
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(401)
		// The server echoes the token it was given; the CLI must not print it.
		_, _ = w.Write([]byte(`{"title":"Unauthenticated","detail":"Bearer ` + r.Header.Get("Authorization") + ` was rejected"}`))
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)
	code, stdout, stderr := runSess("list")
	if code != 1 {
		t.Fatalf("401 echo: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, token) || strings.Contains(stdout+stderr, "Bearer cot_") {
		t.Fatalf("the token was printed: %q %q", stdout, stderr)
	}
	if !strings.Contains(stderr, "[REDACTED]") {
		t.Errorf("stderr lacks [REDACTED]: %q", stderr)
	}

	// cot_-shaped strings in a 404 detail are redacted too.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"title":"Not Found","detail":"session cot_` + noop + ` or cot_short is unknown"}`))
	}))
	defer srv2.Close()
	sessionsEnv(t, srv2, token)
	code, stdout, stderr = runSess("read", "s9")
	if code != 1 {
		t.Fatalf("cot_ detail: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, noop) || strings.Contains(stdout+stderr, token) {
		t.Fatalf("a cot_ token was printed: %q %q", stdout, stderr)
	}
	if !strings.Contains(stderr, "cot_[REDACTED]") {
		t.Errorf("stderr lacks cot_[REDACTED]: %q", stderr)
	}

	// A 2xx body whose session title echoes the file token (--json list):
	// the token must never reach stdout.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"run ` + token + ` now","repository":"communication","state":"idle","pending_prompt":false}]}`))
	}))
	defer srv3.Close()
	sessionsEnv(t, srv3, token)
	code, stdout, stderr = runSess("--json", "list")
	if code != 0 {
		t.Fatalf("--json list: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, token) {
		t.Fatalf("the token was printed by --json list: %q", stdout)
	}
	if !strings.Contains(stdout, "[REDACTED]") {
		t.Errorf("--json list stdout lacks [REDACTED]: %q", stdout)
	}

	// A plain `read` whose transcript line contains a cot_-shaped token that
	// is not the file token: the line must come out redacted.
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lines":["agent said: cot_` + noop + ` done"],"after":7,"truncated":false}`))
	}))
	defer srv4.Close()
	sessionsEnv(t, srv4, token)
	code, stdout, stderr = runSess("read", "s1")
	if code != 0 {
		t.Fatalf("read: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, noop) {
		t.Fatalf("the cot_ token was printed by read: %q", stdout)
	}
	if !strings.Contains(stdout, "cot_[REDACTED]") {
		t.Errorf("read stdout lacks cot_[REDACTED]: %q", stdout)
	}
}

// TestSessionsCLIRedactsEscapedAndSplitTokens covers the two shapes the raw
// byte regexp alone misses: a WHOLE cot_ token hidden behind JSON escapes
// under --json. The decode + re-encode makes the token contiguous, so the
// first-pass whole-token redaction catches it. (The old newline-split
// suffix-redaction case was removed with the partial-token passes: a split
// FOREIGN token is now printed as-is, and only the exact file token is ever
// refused — see TestSessionsCLIGuardRefusesFileTokenSplits.)
func TestSessionsCLIRedactsEscapedWholeToken(t *testing.T) {
	token := testFileToken("split-test")
	full := "cot_" + strings.Repeat("a", 43) // a complete cot_-shaped token

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// \u005f escapes the underscore of a cot_ token: the raw-byte regexp
		// cannot see the token, but valid JSON decodes it.
		_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"cot\u005f` + full + `","repository":"communication","state":"idle","pending_prompt":false}]}`))
	}))
	defer srv.Close()
	sessionsEnv(t, srv, token)

	code, stdout, stderr := runSess("--json", "list")
	if code != 0 {
		t.Fatalf("--json list: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, full) || strings.Contains(stdout, "\\u005f") {
		t.Fatalf("the escaped token was printed: %q", stdout)
	}
	if !strings.Contains(stdout, "cot_[REDACTED]") {
		t.Errorf("--json list stdout lacks cot_[REDACTED]: %q", stdout)
	}
}

// TestSessionsCLINeverWritesOsStderr: no FlagSet may write to os.Stderr.
// During "list --bogus" and "start -h", os.Stderr is swapped for an os.Pipe
// and nothing may be written to it.
func TestSessionsCLINeverWritesOsStderr(t *testing.T) {
	token := testFileToken("stderr-pipe")
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)

	for _, tc := range []struct {
		args   []string
		want   int
		stdout string
	}{
		{[]string{"list", "--bogus"}, 2, ""},
		{[]string{"start", "-h"}, 0, "usage: communication sessions"},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = w
		var code int
		var stdout string
		func() {
			defer func() { os.Stderr = old }()
			code, stdout, _ = runSess(tc.args...)
		}()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("%v wrote %d bytes to os.Stderr: %q", tc.args, len(got), got)
		}
		if code != tc.want || !strings.Contains(stdout, tc.stdout) {
			t.Errorf("%v: exit %d (want %d) stdout=%q", tc.args, code, tc.want, stdout)
		}
	}
}

// --- The token guard (sessionsGuardedOutput): the guard looks at the WHOLE
// buffered output, normalised (escapes decoded; every whitespace, control and
// Unicode format/separator character deleted), and refuses the output ENTIRELY
// when the exact file token is in it. It is the only refusal: no cot_ length
// heuristic runs, so prose about `cot_` prints unchanged. Each refusal case
// below ends with the refusal line, exit 1, and the token absent from
// stdout+stderr.

// assertSessionsRefusal checks the guard's contract for one leaked-output
// shape: exit 1, empty stdout, the refusal line as the only stderr, and no
// fragment of the token in either stream.
func assertSessionsRefusal(t *testing.T, name string, code int, stdout, stderr string, leaks ...string) {
	t.Helper()
	if code != 1 {
		t.Errorf("%s: exit %d, want 1; stdout=%q stderr=%q", name, code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("%s: stdout not empty: %q", name, stdout)
	}
	if strings.TrimSpace(stderr) != sessionsTokenRefusalLine {
		t.Errorf("%s: stderr is %q, want only %q", name, stderr, sessionsTokenRefusalLine)
	}
	for _, leak := range leaks {
		if strings.Contains(stdout+stderr, leak) {
			t.Errorf("%s: token fragment %q leaked: stdout=%q stderr=%q", name, leak, stdout, stderr)
		}
	}
}

// TestSessionsCLIGuardRefusesFileTokenSplits: every split/escape shape of the
// EXACT file token, end to end. The first-pass whole-token replacement cannot
// see a split form; the guard's normalised copy must rejoin it and refuse.
// (The former TestSessionsCLIGuardRefusesSplits cases split FOREIGN cot_
// tokens and are removed with the partial-token behaviour: a split foreign
// token is now printed as-is, and ordinary prose about `cot_` is never
// refused.)
func TestSessionsCLIGuardRefusesFileTokenSplits(t *testing.T) {
	// A well-formed file token (cot_ + 43 base64url characters, including the
	// '-' alphabet member): the token-file shape is enforced, so the guard
	// tests exercise real token shapes.
	fileToken := testFileToken("guardfile")

	transcript := func(body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	// A. JSON-escape split of the file token at several offsets, under --json:
	// the title carries a REAL newline inside the token; decode + re-encode
	// prints it as the two characters \n, which the first pass cannot see.
	for _, off := range []int{4, 11, 20, 33} {
		title := fileToken[:off] + "\\n" + fileToken[off:]
		srv := transcript(`{"sessions":[{"id":"s1","title":"` + title + `","repository":"communication","state":"idle","pending_prompt":false}]}`)
		sessionsEnv(t, srv, fileToken)
		code, stdout, stderr := runSess("--json", "list")
		assertSessionsRefusal(t, "JSON \\n escape split at offset "+strconv.Itoa(off), code, stdout, stderr, fileToken)
	}

	// B. A zero-width space (U+200B, category Cf) and a no-break space
	// (U+00A0, category Zs) inside the file token, in a plain transcript line.
	for _, sep := range []string{"\u200b", "\u00a0"} {
		mid := len(fileToken) / 2
		line := "echo " + fileToken[:mid] + sep + fileToken[mid:]
		srv := transcript(`{"lines":["` + line + `"],"after":1,"truncated":false}`)
		sessionsEnv(t, srv, fileToken)
		code, stdout, stderr := runSess("read", "s1")
		name := "invisible separator " + fmt.Sprintf("%U", []rune(sep)[0])
		if sep == "\u200b" {
			// Format characters are stripped from server text, which rejoins
			// the token so the line redactor masks it: redacted, exit 0.
			if code != 0 || strings.Contains(stdout+stderr, fileToken[:16]) || strings.Contains(stdout+stderr, fileToken[len(fileToken)-16:]) || !strings.Contains(stdout, "[REDACTED]") {
				t.Errorf("%s: exit %d stdout=%q stderr=%q, want the token redacted", name, code, stdout, stderr)
			}
			continue
		}
		assertSessionsRefusal(t, name, code, stdout, stderr, fileToken)
	}

	// C. A real newline split: the token's head ends one transcript line and
	// its tail opens the next.
	srv := transcript(`{"lines":["head ` + fileToken[:14] + `","` + fileToken[14:] + ` tail"],"after":2,"truncated":false}`)
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr := runSess("read", "s1")
	assertSessionsRefusal(t, "real newline split", code, stdout, stderr, fileToken)

	// D. A \r split under --json: the title carries a real CR, decode +
	// re-encode prints it as the two characters \r, which the first pass
	// cannot see; the guard decodes the escape and refuses. (A RAW \r inside
	// a transcript line never reaches the buffer: stripControlChars deletes
	// it — the sanitisation contract TestSessionsCLISanitizeOutput pins —
	// so the token reassembles and the first pass redacts it instead. That
	// is checked below: token absent, exit 0.)
	srv = transcript(`{"sessions":[{"id":"s1","title":"head ` + fileToken[:14] + `\r` + fileToken[14:] + ` tail","repository":"communication","state":"idle","pending_prompt":false}]}`)
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr = runSess("--json", "list")
	assertSessionsRefusal(t, "JSON \\r escape split", code, stdout, stderr, fileToken)

	srv = transcript(`{"lines":["head ` + fileToken[:14] + `\r` + fileToken[14:] + ` tail"],"after":1,"truncated":false}`)
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr = runSess("read", "s1")
	if code != 0 || strings.Contains(stdout, fileToken[:14]) || strings.Contains(stdout, fileToken[14:]) ||
		!strings.Contains(stdout, "[REDACTED]") {
		t.Errorf("raw CR split not redacted: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestSessionsCLIGuardProseUnchanged: the guard has NO cot_ heuristic. Prose
// about `cot_` prints unchanged (exit 0, no [REDACTED], no refusal), while a
// WHOLE foreign cot_ token still redacts to cot_[REDACTED].
func TestSessionsCLIGuardProseUnchanged(t *testing.T) {
	fileToken := testFileToken("guard-prose")
	prose := []string{
		"the cot_ variable was set by the operator",
		"chain of thought cot_ the quick brown fox jumps over the dog",
	}
	for _, line := range prose {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"lines":["` + line + `"],"after":1,"truncated":false}`))
		}))
		t.Cleanup(srv.Close)
		sessionsEnv(t, srv, fileToken)
		code, stdout, stderr := runSess("read", "s1")
		if code != 0 {
			t.Errorf("prose refused: %q: exit %d stdout=%q stderr=%q", line, code, stdout, stderr)
			continue
		}
		if !strings.Contains(stdout, line) || strings.Contains(stdout, "[REDACTED]") {
			t.Errorf("prose changed: %q -> %q", line, stdout)
		}
	}

	// A whole FOREIGN cot_ token prints as cot_[REDACTED], exit 0.
	foreign := "cot_" + strings.Repeat("z", 43)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lines":["agent said: ` + foreign + ` done"],"after":1,"truncated":false}`))
	}))
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr := runSess("read", "s1")
	if code != 0 || strings.Contains(stdout, foreign) || !strings.Contains(stdout, "cot_[REDACTED]") {
		t.Errorf("whole foreign token not redacted: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestSessionsCLIHelpWithoutEnv: `sessions list -h` with no orchestrator
// environment shows help and exits 0; help is checked before the client is
// built.
func TestSessionsCLIHelpWithoutEnv(t *testing.T) {
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", "")
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", "")
	code, stdout, stderr := runSess("list", "-h")
	if code != 0 || !strings.Contains(stdout, sessionsUsage) || stderr != "" {
		t.Errorf("list -h without env: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestSessionsCLIGuardOrdinaryOutputUnchanged: output without a token is
// printed unchanged (no refusal, no [REDACTED]), and a token the per-line
// pass already caught is still redacted rather than refused.
func TestSessionsCLIGuardOrdinaryOutputUnchanged(t *testing.T) {
	fileToken := testFileToken("guard-ordinary")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/orchestrator/sessions":
			_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"Run tests now","repository":"communication","state":"idle","pending_prompt":false}]}`))
		case "/api/v1/orchestrator/sessions/s1/transcript":
			_, _ = w.Write([]byte(`{"lines":["all good","second line"],"after":2,"truncated":false}`))
		}
	}))
	defer srv.Close()
	sessionsEnv(t, srv, fileToken)

	code, stdout, _ := runSess("list")
	if code != 0 || !strings.Contains(stdout, "Run tests now") || strings.Contains(stdout, "[REDACTED]") {
		t.Errorf("plain list changed ordinary text: exit %d %q", code, stdout)
	}
	code, stdout, _ = runSess("read", "s1")
	if code != 0 || !strings.Contains(stdout, "all good") || !strings.Contains(stdout, "second line") ||
		strings.Contains(stdout, "[REDACTED]") {
		t.Errorf("plain read changed ordinary text: exit %d %q", code, stdout)
	}
	code, stdout, _ = runSess("--json", "read", "s1")
	if code != 0 || !json.Valid([]byte(strings.TrimSpace(stdout))) {
		t.Errorf("--json read invalid: exit %d %q", code, stdout)
	}

	// A whole token the per-line pass catches is redacted, not refused.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessions":[{"id":"` + "cot_" + strings.Repeat("a", 43) + `","title":"plain","repository":"communication","state":"idle","pending_prompt":false}],"guard":1}`))
	}))
	defer srv2.Close()
	sessionsEnv(t, srv2, fileToken)
	code, stdout, stderr := runSess("--json", "list")
	if code != 0 || strings.Contains(stderr, sessionsTokenRefusalLine) {
		t.Fatalf("whole token refused instead of redacted: exit %d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "cot_"+strings.Repeat("a", 43)) {
		t.Errorf("token as value printed: %q", stdout)
	}
	if !strings.Contains(stdout, "[REDACTED]") || !json.Valid([]byte(strings.TrimSpace(stdout))) {
		t.Errorf("redaction marker missing or JSON broken: %q", stdout)
	}
}

// TestSessionsGuardNormalise: the guard's normalised copy collapses the
// escape and whitespace splits the raw bytes hide.
func TestSessionsGuardNormalise(t *testing.T) {
	token := testFileToken("guard-unit")
	if got := sessionsNormalise(`a cot_ ` + "\r\n\t" + strings.Repeat("e", 43) + `b`); !strings.Contains(got, "cot_"+strings.Repeat("e", 43)) {
		t.Errorf("normalise did not collapse the split: %q", got)
	}
	if got := sessionsNormalise(`cot_` + "\n" + token); !strings.Contains(got, token) {
		t.Errorf("normalise did not rejoin a \\n-split token: %q", got)
	}
	if got := sessionsDecodeEscapes(`"cot\u005f` + strings.Repeat("f", 43) + `"`); got != `"cot_`+strings.Repeat("f", 43)+`"` {
		t.Errorf("decode escapes: %q", got)
	}
	// An unrecognised escape keeps its backslash.
	if got := sessionsDecodeEscapes(`a\xq`); got != `a\xq` {
		t.Errorf("unknown escape changed: %q", got)
	}
}

// --- Round-7 fixes: the windowed guard (16-char windows of the file token),
// JSON-punctuation normalisation, unknown-command redaction, token-file
// shape, and the --json/usage nits.

// TestSessionsCLIGuardRefusesTruncatedToken: a clipped echo of the file
// token — at least one full 16-character window long, but not the whole
// token — is refused. The whole-token comparison alone would print it.
func TestSessionsCLIGuardRefusesTruncatedToken(t *testing.T) {
	fileToken := testFileToken("guard-truncated")
	for _, tc := range []struct {
		name string
		echo string
	}{
		{"exactly one window", fileToken[:16]},
		{"first 30 characters", fileToken[:30]},
		{"one character short", fileToken[:46]},
		{"middle window only", fileToken[20:40]},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"token ` + tc.echo + `","repository":"communication","state":"idle","pending_prompt":false}]}`))
		}))
		t.Cleanup(srv.Close)
		sessionsEnv(t, srv, fileToken)
		code, stdout, stderr := runSess("--json", "list")
		assertSessionsRefusal(t, "truncated: "+tc.name, code, stdout, stderr, tc.echo, fileToken)
	}
}

// TestSessionsCLIGuardRefusesPunctuationSplit: the file token is split into
// four fragments, each shorter than the 16-character guard window, separated
// only by JSON structural punctuation (","":). Without the punctuation-
// deleting normalisation no window survives and the output is printed; with
// it the fragments rejoin into the whole token and the guard refuses.
func TestSessionsCLIGuardRefusesPunctuationSplit(t *testing.T) {
	fileToken := testFileToken("guard-punct")
	const sep = `","":` // JSON punctuation only; deleted by normalise
	fragments := []string{fileToken[:15], fileToken[15:30], fileToken[30:45], fileToken[45:]}
	title := strings.ReplaceAll(strings.Join(fragments, sep)+` tail`, `"`, `\"`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"` + title + `","repository":"communication","state":"idle","pending_prompt":false}]}`))
	}))
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr := runSess("--json", "list")
	assertSessionsRefusal(t, "punctuation split", code, stdout, stderr, fileToken)
}

// TestSessionsCLIUnknownCommandRedacted: the unknown-command message echoes
// the argv word through the first-pass redaction (a whole file token becomes
// [REDACTED], a whole foreign token cot_[REDACTED]), and the guard runs over
// the echo too: a file token hidden with a zero-width space is refused.
func TestSessionsCLIUnknownCommandRedacted(t *testing.T) {
	fileToken := testFileToken("unknown-cmd")
	fake := &fakeOrchestrator{t: t, token: fileToken}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, fileToken)

	// A whole file token as the unknown command: redacted, exit 2, no request.
	before := len(fake.requests)
	code, stdout, stderr := runSess(fileToken)
	if code != 2 || !strings.Contains(stderr, "unknown command") ||
		!strings.Contains(stderr, "[REDACTED]") || strings.Contains(stdout+stderr, fileToken) {
		t.Fatalf("whole-token unknown command: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// A whole FOREIGN cot_ token: redacted to cot_[REDACTED], exit 2.
	foreign := "cot_" + strings.Repeat("q", 43)
	code, _, stderr = runSess(foreign)
	if code != 2 || !strings.Contains(stderr, "cot_[REDACTED]") || strings.Contains(stderr, foreign) {
		t.Fatalf("foreign-token unknown command: exit %d stderr=%q", code, stderr)
	}

	// A file token with a zero-width space: the first-pass regexp cannot see
	// it, so the guard must refuse the stderr echo.
	split := fileToken[:8] + "\u200b" + fileToken[8:]
	code, stdout, stderr = runSess(split)
	assertSessionsRefusal(t, "zero-width unknown command", code, stdout, stderr, fileToken, split)

	if len(fake.requests) != before {
		t.Fatalf("an unknown command made a network request")
	}
}

// TestSessionsCLITokenFileShape: the token file must hold exactly cot_ plus
// 43 base64url characters (after trimming). Anything else is refused with a
// message naming the file path — never its content — and no request is sent.
func TestSessionsCLITokenFileShape(t *testing.T) {
	fileToken := testFileToken("shape-good")
	fake := &fakeOrchestrator{t: t, token: fileToken}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", srv.URL)

	for name, content := range map[string]string{
		"prose":       "let me paste a secret here",
		"too short":   "cot_" + strings.Repeat("a", 42),
		"too long":    "cot_" + strings.Repeat("a", 44),
		"no prefix":   strings.Repeat("a", 43),
		"inner space": "cot_" + strings.Repeat("a", 20) + " " + strings.Repeat("b", 22),
		"bad char":    "cot_" + strings.Repeat("a", 42) + "!",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orchestrator-token")
			if err := os.WriteFile(path, []byte(content+"\n"), 0o400); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", path)
			before := len(fake.requests)
			code, stdout, stderr := runSess("list")
			if code != 1 {
				t.Fatalf("exit %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, path) {
				t.Errorf("stderr %q does not name the token file path", stderr)
			}
			if strings.Contains(stderr, strings.TrimSpace(content)) {
				t.Errorf("stderr leaks the file content: %q", stderr)
			}
			if len(fake.requests) != before {
				t.Fatalf("a request was sent for a malformed token file")
			}
		})
	}

	// A well-formed file with surrounding whitespace still works.
	path := filepath.Join(t.TempDir(), "orchestrator-token")
	if err := os.WriteFile(path, []byte("  "+fileToken+"\t\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE", path)
	code, stdout, stderr := runSess("list")
	if code != 0 || !strings.Contains(stdout, "s1") {
		t.Fatalf("well-formed token file: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, fileToken) {
		t.Fatalf("the token was printed")
	}
}

// TestSessionsGuardStreamsAndJoins: the guard checks stdout and stderr each,
// and both join orders, so a token split across the stream boundary is
// refused whichever stream wrote which half.
func TestSessionsGuardStreamsAndJoins(t *testing.T) {
	fileToken := testFileToken("guard-streams")
	for _, tc := range []struct {
		name           string
		stdout, stderr string
	}{
		{"stdout only", fileToken, ""},
		{"stderr only", "", "tail " + fileToken},
		{"head on stdout, tail on stderr", "head " + fileToken[:24], fileToken[24:] + " tail"},
		{"head on stderr, tail on stdout", fileToken[24:] + " tail", "head " + fileToken[:24]},
	} {
		var out bytes.Buffer
		if !sessionsGuardedOutput(tc.stdout, tc.stderr, fileToken, &out) {
			t.Errorf("%s: guard did not refuse: stdout=%q stderr=%q", tc.name, tc.stdout, tc.stderr)
		}
		if out.String() != sessionsTokenRefusalLine+"\n" {
			t.Errorf("%s: wrote %q, want only the refusal line", tc.name, out.String())
		}
	}
	var out bytes.Buffer
	if sessionsGuardedOutput("all good", "second line", fileToken, &out) || out.Len() != 0 {
		t.Errorf("clean output refused: %q", out.String())
	}
}

// TestSessionsCLIJSONNoTrailingBlankLine: --json output ends with exactly one
// newline: no extra trailing blank line.
func TestSessionsCLIJSONNoTrailingBlankLine(t *testing.T) {
	fileToken := testFileToken("json-newline")
	fake := &fakeOrchestrator{t: t, token: fileToken}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, fileToken)
	code, stdout, stderr := runSess("--json", "list")
	if code != 0 || !strings.HasSuffix(stdout, "}\n") || strings.HasSuffix(stdout, "}\n\n") {
		t.Fatalf("--json list: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestSessionsCLIUsageJSONWording: the usage text says --json prints
// normalised JSON, not raw JSON.
func TestSessionsCLIUsageJSONWording(t *testing.T) {
	if !strings.Contains(sessionsUsage, "normalised JSON") || strings.Contains(sessionsUsage, "raw JSON") {
		t.Errorf("usage text: %q", sessionsUsage)
	}
}

// --- Round-8 fixes: repeated escape decoding in the guard, extra positional
// arguments as usage errors, numeric flag bounds, and control characters
// stripped from the list's repository name.

// TestSessionsCLIGuardRepeatedEscapeRounds: a transcript line whose text
// holds the file token fully \u-escaped (the decoded JSON value still shows
// literal backslash-u sequences) must be refused in BOTH modes. Under --json
// the re-encoded output carries the backslashes escaped again, so one decode
// round only strips one layer; the guard decodes repeatedly (capped) until
// the text stops changing.
func TestSessionsCLIGuardRepeatedEscapeRounds(t *testing.T) {
	fileToken := testFileToken("guard-double-escape")
	var esc strings.Builder
	for _, r := range fileToken {
		fmt.Fprintf(&esc, `\\u%04x`, r)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lines":["` + esc.String() + `"],"after":1,"truncated":false}`))
	}))
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)

	// Plain mode refuses: one decode round reassembles the token.
	code, stdout, stderr := runSess("read", "s1")
	assertSessionsRefusal(t, "plain double-escaped token", code, stdout, stderr, fileToken)

	// --json must agree: re-encoding escapes the backslashes, so the guard
	// needs repeated decode rounds; without them it prints and exits 0.
	code, stdout, stderr = runSess("--json", "read", "s1")
	assertSessionsRefusal(t, "--json double-escaped token", code, stdout, stderr, fileToken)
}

// TestSessionsCLIGuardControlEscapeSeparators: a server that splits the file
// token with a control character every 10 characters never shows the token
// in either mode; --json re-encodes \b and \f as two-character escapes, so the guard
// must decode them like \n, \r and \t.
func TestSessionsCLIGuardControlEscapeSeparators(t *testing.T) {
	for _, sep := range []string{`\b`, `\f`, `\u0008`, `\u000c`} {
		fileToken := testFileToken("guard-ctl-sep")
		var split strings.Builder
		for i, r := range fileToken {
			if i > 0 && i%10 == 0 {
				split.WriteString(sep)
			}
			split.WriteRune(r)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"lines":["` + split.String() + `"],"after":1,"truncated":false}`))
		}))
		sessionsEnv(t, srv, fileToken)
		// Either mode may redact or refuse; neither may show a 16-character
		// window of the token once the escapes and separators are removed.
		for _, mode := range [][]string{{"read", "s1"}, {"--json", "read", "s1"}} {
			_, stdout, stderr := runSess(mode...)
			// An oracle independent of the code under test: drop the
			// separator in every spelling it can take in the output.
			shown := strings.NewReplacer(`\b`, "", `\f`, "", `\u0008`, "", `\u000c`, "", "\b", "", "\f", "").Replace(stdout + stderr)
			for i := 0; i+16 <= len(fileToken); i++ {
				if strings.Contains(shown, fileToken[i:i+16]) {
					t.Errorf("%v with %s: token window %d shown: stdout=%q", mode, sep, i, stdout)
					break
				}
			}
		}
		srv.Close()
	}
}

// TestSessionsCLIGuardInvisibleNonFormatSeparators: zero-width or blank runes
// outside Cc/Cf/Zs (variation selectors, combining grapheme joiner, Mongolian
// selectors, Hangul and Braille fillers) splitting the token every 8
// characters never let the token through.
func TestSessionsCLIGuardInvisibleNonFormatSeparators(t *testing.T) {
	for _, sep := range []string{"\ufe0f", "\U000e0100", "\u034f", "\u180b", "\uffa0", "\u3164", "\u2800", "\u0530", "\ue000", "\U0010fffd"} {
		fileToken := testFileToken("guard-inv-sep")
		var split strings.Builder
		for i, r := range fileToken {
			if i > 0 && i%8 == 0 {
				split.WriteString(sep)
			}
			split.WriteRune(r)
		}
		body, _ := json.Marshal(map[string]any{"lines": []string{split.String()}, "after": 1, "truncated": false})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		sessionsEnv(t, srv, fileToken)
		for _, mode := range [][]string{{"read", "s1"}, {"--json", "read", "s1"}} {
			_, stdout, stderr := runSess(mode...)
			shown := strings.ReplaceAll(stdout+stderr, sep, "")
			for i := 0; i+16 <= len(fileToken); i++ {
				if strings.Contains(shown, fileToken[i:i+16]) {
					t.Errorf("%v with %U: token window %d shown", mode, []rune(sep)[0], i)
					break
				}
			}
		}
		srv.Close()
	}
}

// TestSessionsHiddenRunesStripped: C1 controls, format characters (bidi
// override, zero-width) and the Unicode line separators never reach the
// terminal from server text.
func TestSessionsHiddenRunesStripped(t *testing.T) {
	in := "repo\u009b31m\u202Eevil\u200B\u2028x"
	if got := stripControlChars(in, false); got != "repo31mevilx" {
		t.Errorf("stripControlChars(%q) = %q, want %q", in, got, "repo31mevilx")
	}
	if fam := "\U0001F468\u200d\U0001F469"; stripControlChars(fam, false) != fam {
		t.Errorf("the emoji zero-width joiner was stripped: %q", stripControlChars(fam, false))
	}
}

// TestSessionsGuardNormaliseRepeatedRounds: sessionsNormalise decodes escape
// layers until the text stops changing (capped at 4 rounds): two layers on
// the underscore of cot_ rejoin the token.
func TestSessionsGuardNormaliseRepeatedRounds(t *testing.T) {
	in := "cot" + `\\u005f` + strings.Repeat("a", 43)
	if got := sessionsNormalise(in); !strings.Contains(got, "cot_"+strings.Repeat("a", 43)) {
		t.Errorf("normalise did not decode repeated escape rounds: %q", got)
	}
}

// TestSessionsCLIExtraPositionalArgs: extra positional arguments after the ID
// are a usage error (exit 2, usage printed, no request): flags are still
// accepted in every position the FlagSet supports.
func TestSessionsCLIExtraPositionalArgs(t *testing.T) {
	fileToken := testFileToken("extra-args")
	fake := &fakeOrchestrator{t: t, token: fileToken}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)
	for _, args := range [][]string{
		{"wait", "s1", "extra", "--timeout", "5"},
		{"wait", "s1", "--timeout", "5", "extra"},
		{"read", "s1", "extra"},
		{"prompts", "s1", "extra"},
		{"list", "extra"},
		{"project", "extra"},
	} {
		before := len(fake.requests)
		code, stdout, stderr := runSess(args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr=%q", args, code, stderr)
		}
		if !strings.Contains(stderr, "usage: communication sessions") {
			t.Errorf("%v: stderr lacks the usage block", args)
		}
		if len(fake.requests) != before {
			t.Errorf("%v: a request was sent for a malformed command line", args)
		}
		if strings.Contains(stdout+stderr, fileToken) {
			t.Fatalf("%v: the token was printed", args)
		}
	}
}

// TestSessionsCLINumericFlagBounds: read --after below 0 and wait --timeout
// outside 1..600 are usage errors (exit 2, no request); --timeout 600 is
// accepted.
func TestSessionsCLINumericFlagBounds(t *testing.T) {
	fileToken := testFileToken("flag-bounds")
	fake := &fakeOrchestrator{t: t, token: fileToken}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"read", "s1", "--after", "-5"}, ""},
		{[]string{"wait", "s1", "--timeout", "0"}, ""},
		{[]string{"wait", "s1", "--timeout", "-3"}, ""},
		{[]string{"wait", "s1", "--timeout", "601"}, "--timeout is at most 600 seconds"},
	} {
		before := len(fake.requests)
		code, stdout, stderr := runSess(tc.args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr=%q", tc.args, code, stderr)
		}
		if !strings.Contains(stderr, "usage: communication sessions") {
			t.Errorf("%v: stderr lacks the usage block", tc.args)
		}
		if tc.wantErr != "" && !strings.Contains(stderr, tc.wantErr) {
			t.Errorf("%v: stderr %q lacks %q", tc.args, stderr, tc.wantErr)
		}
		if len(fake.requests) != before {
			t.Errorf("%v: a request was sent for an out-of-range value", tc.args)
		}
		if strings.Contains(stdout+stderr, fileToken) {
			t.Fatalf("%v: the token was printed", tc.args)
		}
	}
	// 600 is the boundary and is accepted: the request goes out with it.
	before := len(fake.requests)
	code, stdout, _ := runSess("wait", "s4", "--timeout", "600")
	if code != 0 || !strings.Contains(stdout, "after 600s") || len(fake.requests) != before+1 {
		t.Errorf("wait --timeout 600: exit %d stdout=%q requests=%d", code, stdout, len(fake.requests)-before)
	}
}

// TestSessionsCLIListStripsRepoControlChars: list strips control characters
// from the repository name like every other server-derived string.
func TestSessionsCLIListStripsRepoControlChars(t *testing.T) {
	fileToken := testFileToken("list-repo-controls")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessions":[{"id":"s1","title":"T","repository":"repo\u001b[31m\u0000name","state":"idle","pending_prompt":false}]}`))
	}))
	t.Cleanup(srv.Close)
	sessionsEnv(t, srv, fileToken)
	code, stdout, _ := runSess("list")
	if code != 0 {
		t.Fatalf("list: exit %d stdout=%q", code, stdout)
	}
	if strings.Contains(stdout, "\u001b") || strings.Contains(stdout, "\u0000") {
		t.Errorf("stdout keeps control characters: %q", stdout)
	}
	if !strings.Contains(stdout, "repo[31mname") {
		t.Errorf("repository name mangled: %q", stdout)
	}
}
