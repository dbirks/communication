package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
		j(409, `{"title":"Turn In Progress","detail":"A turn is already queued or running for this conversation."}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/messages":
		j(202, `{"turn_id":"t","status":"queued"}`)
	case r.URL.Path == "/api/v1/orchestrator/sessions/s1/wait":
		j(200, `{"reason":"prompt_pending","session":{"id":"s1","state":"waiting","pending_prompts":[{"id":"p1","tool_kind":"execute","tool_title":"go test ./...","options":[{"option_id":"allow_once","label":"Allow once"}]}]}}`)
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
	const token = "cot_test-not-a-real-token-AAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fake := &fakeOrchestrator{t: t, token: token}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sessionsEnv(t, srv, token)

	cases := []struct {
		name     string
		args     []string
		code     int
		stdout   []string
		stderr   []string
		method   string
		path     string
		bodyHas  string
		rawQuery string
	}{
		{name: "project", args: []string{"project"}, stdout: []string{"communication — routine", "Claude Code (claude-code)"}, method: "GET", path: "/api/v1/orchestrator/project"},
		{name: "list", args: []string{"list", "--state", "waiting", "--repo", "communication"}, stdout: []string{"s1", "waiting", "Run tests"}, method: "GET", path: "/api/v1/orchestrator/sessions", rawQuery: "repo=communication&state=waiting"},
		{name: "read", args: []string{"read", "s1", "--after", "7"}, stdout: []string{"[tool completed] go test ./...", "--after 42"}, path: "/api/v1/orchestrator/sessions/s1/transcript", rawQuery: "after=7"},
		{name: "send", args: []string{"send", "s1", "then", "run", "pnpm", "test"}, stdout: []string{"Sent to s1."}, method: "POST", path: "/api/v1/orchestrator/sessions/s1/messages", bodyHas: `"text":"then run pnpm test"`},
		{name: "send busy", args: []string{"send", "busy", "hello"}, code: 1, stderr: []string{"busy", "communication sessions wait busy"}},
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
	const token = "cot_json-test-token"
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
	const token = "cot_env-token-must-be-ignored"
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
	sessionsEnv(t, srv, "cot_wrong-token")
	code, stdout, stderr = runSess("list")
	if code != 1 || !strings.Contains(stderr, "not valid") || strings.Contains(stdout+stderr, "cot_wrong-token") {
		t.Fatalf("wrong token: exit %d stdout %q stderr %q", code, stdout, stderr)
	}

	// No URL: refuses before reading anything.
	t.Setenv("COMMUNICATION_ORCHESTRATOR_URL", "")
	if code, _, stderr := runSess("list"); code != 1 || !strings.Contains(stderr, "COMMUNICATION_ORCHESTRATOR_URL") {
		t.Fatalf("no URL: exit %d stderr %q", code, stderr)
	}
}
