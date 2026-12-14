package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/visuals"
)

// The fake server speaks the ids the real routes accept. internal/api/visuals.go
// checks validUUID before it reads anything (lines 576, 636, 703), so a fixture
// id like "doc-1" answers 404 and the CLI would never be seen working with it;
// these are real UUIDs and the fake refuses anything else the way the handler
// does.
const (
	visDocA = "9c1f4c2e-1b6a-4d5e-8f0a-2b3c4d5e6f70"
	visDocB = "ad2f5d3f-2c7b-4e6f-9a1b-3c4d5e6f7081"
	visDocC = "be3a6e40-3d8c-4f70-8b2c-4d5e6f708192"
)

var visUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// testVisToken returns a well-formed visuals token for a token file — vis_
// plus exactly 43 characters of the base64url alphabet — derived
// deterministically from seed, mirroring testFileToken for orchestrator tokens.
func testVisToken(seed string) string {
	const b64url = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	var h uint64
	for _, r := range seed {
		h = h*1099511628211 + uint64(r)
	}
	var b strings.Builder
	b.WriteString("vis_")
	for b.Len() < 47 {
		h = h*2862933555777941757 + 3037000493
		b.WriteByte(b64url[h%uint64(len(b64url))])
	}
	return b.String()
}

// fakeVisuals records every request and answers the bearer routes the way
// internal/api/visuals.go does, including the 409/422/413 shapes.
type fakeVisuals struct {
	t              *testing.T
	token          string
	conversation   string
	requests       []*http.Request
	bodies         []string
	forcedStatus   int
	forcedBody     string
	conflictHead   int
	listTitleToken string
}

func (f *fakeVisuals) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.t.Helper()
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Clone(f.t.Context()))
	f.bodies = append(f.bodies, string(body))
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"title":"Unauthenticated","detail":"The visuals token is not valid."}`))
		return
	}
	if f.forcedStatus != 0 {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(f.forcedStatus)
		_, _ = w.Write([]byte(f.forcedBody))
		return
	}
	write := func(code int, v string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(v))
	}
	notFound := func() {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"title":"Not Found","detail":"No such visual document."}`))
	}
	// id is the {id} the real route would have matched, empty on the collection
	// routes. Anything that is not a UUID is answered 404 before the fake reads
	// the body, exactly as internal/api/visuals.go does.
	id := ""
	if rest := strings.TrimPrefix(r.URL.Path, "/api/v1/visuals/"); rest != r.URL.Path {
		id = rest
		if i := strings.Index(id, "/"); i >= 0 {
			id = id[:i]
		}
	}
	noSuchID := id != "" && id != "publish" && !visUUIDRe.MatchString(id)
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/v1/visuals/publish":
		var env struct {
			ConversationID *json.RawMessage `json:"conversation_id"`
			Body           *json.RawMessage `json:"body"`
			BaseRevision   *json.RawMessage `json:"base_revision"`
		}
		if err := json.Unmarshal(body, &env); err != nil || env.ConversationID == nil || env.Body == nil || env.BaseRevision != nil {
			write(400, `{"title":"Invalid Request Body","detail":"bad envelope"}`)
			return
		}
		var conv string
		if err := json.Unmarshal(*env.ConversationID, &conv); err != nil || conv != f.conversation {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"title":"Forbidden","detail":"A visuals token may only publish into its own conversation."}`))
			return
		}
		write(201, `{"document":{"id":"`+visDocA+`","title":"Sign-in flow","lens":"graph","head_revision":1,"updated_at":"2026-12-13T10:00:00Z"},"revision":1}`)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/revise") && strings.HasPrefix(r.URL.Path, "/api/v1/visuals/"):
		var env struct {
			BaseRevision *json.RawMessage `json:"base_revision"`
			Body         *json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal(body, &env); err != nil || env.BaseRevision == nil || env.Body == nil {
			write(400, `{"title":"Invalid Request Body","detail":"bad envelope"}`)
			return
		}
		if noSuchID {
			notFound()
			return
		}
		if f.conflictHead > 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"type":"https://communication.dev/errors/base_revision_stale","title":"Base Revision Stale","detail":"Another revision landed first.","code":"base_revision_stale","head_revision":` + strconv.Itoa(f.conflictHead) + `}`))
			return
		}
		write(200, `{"document":{"id":"`+visDocA+`","title":"Sign-in flow","lens":"graph","head_revision":4,"updated_at":"2026-12-13T10:05:00Z"},"revision":4}`)
	case r.Method == "GET" && r.URL.Path == "/api/v1/visuals":
		title := "Sign-in flow"
		if f.listTitleToken != "" {
			title = f.listTitleToken
		}
		write(200, `{"visuals":[{"id":"`+visDocA+`","title":"`+title+`","lens":"graph","head_revision":3,"updated_at":"2026-12-13T10:00:00Z"},{"id":"`+visDocB+`","title":"Files touched","lens":"tree","head_revision":1,"updated_at":"2026-12-13T09:00:00Z"}]}`)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/visuals/"):
		if noSuchID {
			// `get nope` is a 404 for the same reason the real route gives one:
			// the id is not a UUID, so no document is even looked up.
			notFound()
			return
		}
		if f.listTitleToken != "" {
			// The get route echoes the planted token in the document title.
			write(200, `{"document":{"id":"`+visDocA+`","title":"t","lens":"graph","head_revision":2,"updated_at":"2026-12-13T10:00:00Z"},"revision":{"revision":2,"body":{"lens":"graph","title":"`+f.listTitleToken+`"},"stale":false,"created_at":"2026-12-13T10:00:00Z","turn_id":"turn-9"}}`)
			return
		}
		if q := r.URL.Query().Get("revision"); q != "" && q != "2" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(422)
			_, _ = w.Write([]byte(`{"title":"Validation Failed","detail":"revision must be a whole revision number of at least 1.","code":"invalid_revision"}`))
			return
		}
		write(200, `{"document":{"id":"`+visDocA+`","title":"Sign-in flow","lens":"graph","head_revision":2,"updated_at":"2026-12-13T10:00:00Z"},"revision":{"revision":2,"body":{"schema":"visual-doc/v1","lens":"graph","title":"Sign-in flow","graph":{"kind":"auth","nodes":[{"id":"browser","label":"Browser","state":"existing"}]}},"stale":true,"created_at":"2026-12-13T10:00:00Z","turn_id":"turn-9"}}`)
	default:
		notFound()
	}
}

// visualsEnv points the CLI at srv with a 0400 token file.
func visualsEnv(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "visuals-token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMMUNICATION_VISUALS_URL", srv.URL+"/")
	t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", path)
	t.Setenv("COMMUNICATION_VISUALS_CONVERSATION_ID", "")
}

func runVis(stdin io.Reader, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runVisuals(args, &out, &errb, stdin)
	return code, out.String(), errb.String()
}

func writeDoc(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeServer(t *testing.T, token, conv string) (*fakeVisuals, *httptest.Server) {
	t.Helper()
	f := &fakeVisuals{t: t, token: token, conversation: conv}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

const visReqBody = `{"type":"https://communication.dev/errors/visual_document_invalid","title":"Validation Failed","status":422,"detail":"The visual document was refused (2 problems).","code":"visual_document_invalid","problems":[{"path":"/graph","message":"required for the graph lens"},{"path":"/lens","message":"unknown field \"colour\""}]}`

func TestVisualsCLI(t *testing.T) {
	token := testVisToken("visuals-cli")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	doc := writeDoc(t, visualsExampleGraphJSON)

	t.Run("publish file", func(t *testing.T) {
		code, out, errb := runVis(nil, "publish", "--conversation", conv, "--file", doc)
		if code != 0 || errb != "" {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if !strings.Contains(out, "published "+visDocA+" revision 1") {
			t.Fatalf("stdout %q", out)
		}
		req := f.requests[len(f.requests)-1]
		if req.Method != "POST" || req.URL.Path != "/api/v1/visuals/publish" {
			t.Fatalf("request %s %s", req.Method, req.URL.Path)
		}
		sent := f.bodies[len(f.bodies)-1]
		if !strings.Contains(sent, `"conversation_id":"`+conv+`"`) || !strings.Contains(sent, `"nodes"`) {
			t.Fatalf("body %s", sent)
		}
		var env struct {
			Body json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal([]byte(sent), &env); err != nil || len(env.Body) == 0 {
			t.Fatalf("envelope body missing: %s", sent)
		}
	})

	t.Run("publish stdin and env conversation", func(t *testing.T) {
		t.Setenv("COMMUNICATION_VISUALS_CONVERSATION_ID", conv)
		code, out, errb := runVis(strings.NewReader(visualsExampleTreeJSON), "publish")
		_ = code
		if errb != "" {
			t.Fatalf("stderr %q", errb)
		}
		if code != 0 || !strings.Contains(out, "published "+visDocA+" revision 1") {
			t.Fatalf("code %d stdout %q", code, out)
		}
		// No --file means stdin.
		if !strings.Contains(f.bodies[len(f.bodies)-1], `"tree"`) {
			t.Fatalf("stdin document not sent: %s", f.bodies[len(f.bodies)-1])
		}
	})

	t.Run("explicit conversation beats the environment", func(t *testing.T) {
		t.Setenv("COMMUNICATION_VISUALS_CONVERSATION_ID", "22222222-2222-4222-8222-222222222222")
		code, _, errb := runVis(strings.NewReader(visualsExampleGraphJSON), "publish", "--conversation", conv)
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if !strings.Contains(f.bodies[len(f.bodies)-1], conv) {
			t.Fatalf("flag did not win: %s", f.bodies[len(f.bodies)-1])
		}
	})

	t.Run("publish --json", func(t *testing.T) {
		code, out, errb := runVis(nil, "--json", "publish", "--conversation", conv, "--file", doc)
		if code != 0 || errb != "" {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		var v visWriteResponse
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("--json output is not the response: %q", out)
		}
		if v.Document.ID != visDocA || v.Revision != 1 {
			t.Fatalf("decoded %+v", v)
		}
	})

	t.Run("revise", func(t *testing.T) {
		code, out, errb := runVis(nil, "revise", visDocA, "--base", "3", "--file", doc)
		if code != 0 || errb != "" {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if !strings.Contains(out, "revised "+visDocA+" revision 4") {
			t.Fatalf("stdout %q", out)
		}
		sent := f.bodies[len(f.bodies)-1]
		if !strings.Contains(sent, `"base_revision":3`) {
			t.Fatalf("base_revision missing: %s", sent)
		}
		req := f.requests[len(f.requests)-1]
		if req.URL.Path != "/api/v1/visuals/"+visDocA+"/revise" {
			t.Fatalf("path %s", req.URL.Path)
		}
	})

	t.Run("get prints the body and context on stderr", func(t *testing.T) {
		code, out, errb := runVis(nil, "get", visDocA)
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("stdout is not the body JSON: %q", out)
		}
		if doc["lens"] != "graph" || doc["schema"] != visuals.SchemaV1 {
			t.Fatalf("body %+v", doc)
		}
		if _, ok := doc["graph"].(map[string]any)["nodes"]; !ok {
			t.Fatalf("nodes missing: %q", out)
		}
		if !strings.Contains(errb, "# "+visDocA+" revision 2  stale") {
			t.Fatalf("stderr %q", errb)
		}
		// The printed body is re-usable: it parses as a document.
		if _, problems := visuals.Parse([]byte(out)); len(problems) > 0 {
			t.Fatalf("printed body does not parse: %+v", problems)
		}
	})

	t.Run("get --revision passes the query", func(t *testing.T) {
		code, _, errb := runVis(nil, "get", visDocA, "--revision", "2")
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if got := f.requests[len(f.requests)-1].URL.Query().Get("revision"); got != "2" {
			t.Fatalf("query %q", got)
		}
	})

	t.Run("list", func(t *testing.T) {
		code, out, errb := runVis(nil, "list")
		if code != 0 || errb != "" {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("lines %q", out)
		}
		want := []string{visDocA + "  r3  graph  Sign-in flow", visDocB + "  r1  tree  Files touched"}
		if lines[0] != want[0] || lines[1] != want[1] {
			t.Fatalf("lines %q", out)
		}
	})

	t.Run("list --json", func(t *testing.T) {
		code, out, _ := runVis(nil, "list", "--json")
		if code != 0 {
			t.Fatalf("code %d", code)
		}
		var v visListResponse
		if err := json.Unmarshal([]byte(out), &v); err != nil || len(v.Visuals) != 2 {
			t.Fatalf("out %q err %v", out, err)
		}
	})

	t.Run("usage errors exit 2 with no request", func(t *testing.T) {
		before := len(f.requests)
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"revise without base", []string{"revise", visDocA, "--file", doc}},
			{"revise zero base", []string{"revise", visDocA, "--base", "0", "--file", doc}},
			{"revise without id", []string{"revise", "--base", "1"}},
			{"get without id", []string{"get"}},
			{"publish without conversation", []string{"publish", "--file", doc}},
			{"extra argument", []string{"list", "surplus"}},
			{"unknown command", []string{"frobnicate"}},
		} {
			code, _, errb := runVis(strings.NewReader(visualsExampleGraphJSON), tc.args...)
			if code != 2 {
				t.Errorf("%s: code %d stderr %q", tc.name, code, errb)
			}
			if !strings.Contains(errb, "visuals:") {
				t.Errorf("%s: no message in %q", tc.name, errb)
			}
		}
		if len(f.requests) != before {
			t.Fatalf("usage errors reached the server: %d requests", len(f.requests)-before)
		}
	})

	t.Run("help exits 0", func(t *testing.T) {
		for _, args := range [][]string{{"help"}, {"-h"}, {"list", "-h"}, {"--json", "get", "--help"}} {
			code, out, errb := runVis(nil, args...)
			if code != 0 || errb != "" {
				t.Errorf("%v: code %d stderr %q", args, code, errb)
			}
			if !strings.Contains(out, "usage: communication visuals") && !strings.Contains(out, "Publish a document") {
				t.Errorf("%v: no help in %q", args, out)
			}
		}
	})
}

func TestVisualsRefusals(t *testing.T) {
	token := testVisToken("visuals-refusals")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	doc := writeDoc(t, visualsExampleGraphJSON)

	t.Run("409 names the head and exits 3", func(t *testing.T) {
		f.conflictHead = 7
		defer func() { f.conflictHead = 0 }()
		code, out, errb := runVis(nil, "revise", visDocA, "--base", "3", "--file", doc)
		if code != 3 {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errb)
		}
		want := "stale: head is revision 7; get it, merge your change, revise with --base 7\n"
		if errb != want {
			t.Fatalf("stderr %q want %q", errb, want)
		}
	})

	t.Run("409 without a head number still exits 3", func(t *testing.T) {
		f.forcedStatus, f.forcedBody = 409, `{"code":"base_revision_stale","title":"Base Revision Stale","detail":"Another revision landed first."}`
		defer func() { f.forcedStatus, f.forcedBody = 0, "" }()
		code, _, errb := runVis(nil, "revise", visDocA, "--base", "3", "--file", doc)
		if code != 3 || !strings.Contains(errb, "visuals get") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("422 prints every problem and exits 4", func(t *testing.T) {
		f.forcedStatus, f.forcedBody = 422, visReqBody
		defer func() { f.forcedStatus, f.forcedBody = 0, "" }()
		code, out, errb := runVis(nil, "publish", "--conversation", conv, "--file", doc)
		if code != 4 {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errb)
		}
		if !strings.Contains(errb, "/graph: required for the graph lens") ||
			!strings.Contains(errb, `/lens: unknown field "colour"`) {
			t.Fatalf("stderr %q", errb)
		}
	})

	t.Run("413 states the limit and exits 4", func(t *testing.T) {
		f.forcedStatus, f.forcedBody = 413, `{"code":"visual_document_too_large","title":"Request Body Too Large","detail":"A visual document is at most 262144 bytes."}`
		defer func() { f.forcedStatus, f.forcedBody = 0, "" }()
		code, _, errb := runVis(nil, "publish", "--conversation", conv, "--file", doc)
		if code != 4 || !strings.Contains(errb, "document larger than 256 KiB") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("401 keeps the server's detail and exits 1", func(t *testing.T) {
		f.forcedStatus, f.forcedBody = 401, `{"title":"Unauthenticated","detail":"The visuals token is not valid."}`
		defer func() { f.forcedStatus, f.forcedBody = 0, "" }()
		code, _, errb := runVis(nil, "list")
		if code != 1 || !strings.Contains(errb, "The visuals token is not valid. (HTTP 401)") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("404 for another project's document", func(t *testing.T) {
		code, _, errb := runVis(nil, "get", "nope")
		if code != 1 || !strings.Contains(errb, "No such visual document.") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})
}

func TestVisualsLocalParseRefusesWithoutARequest(t *testing.T) {
	token := testVisToken("visuals-local-parse")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"not json", `nonsense`, "/: "},
		{"unknown field", `{"schema":"visual-doc/v1","lens":"graph","title":"x","colour":"blue","graph":{"kind":"flow","nodes":[]}}`, "unknown field"},
		{"graph without nodes", `{"schema":"visual-doc/v1","lens":"graph","title":"x","graph":{"kind":"flow"}}`, "/graph/nodes: "}, {"empty body", `   `, "document is empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(f.requests)
			path := writeDoc(t, tc.body)
			code, _, errb := runVis(nil, "publish", "--conversation", conv, "--file", path)
			if code != 4 {
				t.Fatalf("code %d stderr %q", code, errb)
			}
			if !strings.Contains(errb, tc.want) {
				t.Fatalf("stderr %q does not name the problem", errb)
			}
			if len(f.requests) != before {
				t.Fatalf("a refusal still cost a request: %s", f.bodies[len(f.bodies)-1])
			}
		})
	}

	t.Run("oversize document is refused before the request", func(t *testing.T) {
		before := len(f.requests)
		pad := strings.Repeat("x", visuals.MaxBytes)
		path := writeDoc(t, `{"schema":"visual-doc/v1","lens":"tree","title":"`+pad+`","tree":{"root":"r","entries":[]}}`)
		code, _, errb := runVis(nil, "publish", "--conversation", conv, "--file", path)
		if code != 4 || !strings.Contains(errb, "document larger than 256 KiB") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if len(f.requests) != before {
			t.Fatalf("an oversized document reached the server")
		}
	})

	t.Run("an unreadable file is a usage error", func(t *testing.T) {
		code, _, errb := runVis(nil, "publish", "--conversation", conv, "--file", filepath.Join(t.TempDir(), "missing.json"))
		if code != 2 || !strings.Contains(errb, "visuals:") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})
}

func TestVisualsTokenFileDiscipline(t *testing.T) {
	token := testVisToken("visuals-token-file")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)

	t.Run("missing token file exits 2 and says where it looked", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "visuals-token")
		t.Setenv("COMMUNICATION_VISUALS_URL", srv.URL)
		t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", path)
		code, out, errb := runVis(nil, "list")
		if code != 2 {
			t.Fatalf("code %d stdout %q", code, out)
		}
		if !strings.Contains(errb, "read the visuals token file") || !strings.Contains(errb, path) {
			t.Fatalf("stderr %q", errb)
		}
		if strings.Contains(errb, token) || strings.Contains(out, token) {
			t.Fatalf("the token leaked: %q", errb)
		}
		if len(f.requests) != 0 {
			t.Fatalf("a request was sent without a token")
		}
	})

	t.Run("missing URL exits 2", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "visuals-token")
		if err := os.WriteFile(path, []byte(token), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COMMUNICATION_VISUALS_URL", "")
		t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", path)
		code, _, errb := runVis(nil, "list")
		if code != 2 || !strings.Contains(errb, "COMMUNICATION_VISUALS_URL is not set") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("a malformed token file is refused before any request", func(t *testing.T) {
		visualsEnv(t, srv, "cot_"+strings.Repeat("a", 43))
		code, _, errb := runVis(nil, "list")
		if code != 2 || !strings.Contains(errb, "does not contain a valid visuals token") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(errb, "cot_") {
			t.Fatalf("the file content was echoed: %q", errb)
		}
		if len(f.requests) != 0 {
			t.Fatalf("a request was sent with a malformed token")
		}
	})

	t.Run("an empty token file is refused", func(t *testing.T) {
		visualsEnv(t, srv, "")
		code, _, errb := runVis(nil, "list")
		if code != 2 || !strings.Contains(errb, "is empty") {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("the token file is re-read on every call", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "visuals-token")
		t.Setenv("COMMUNICATION_VISUALS_URL", srv.URL)
		t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", path)
		if err := os.WriteFile(path, []byte("rotated-early\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		if code, _, errb := runVis(nil, "list"); code != 2 || !strings.Contains(errb, "does not contain a valid visuals token") {
			t.Fatalf("rotated-early accepted: code %d stderr %q", code, errb)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		if code, _, errb := runVis(nil, "list"); code != 0 {
			t.Fatalf("the fresh token was not picked up: code %d stderr %q", code, errb)
		}
	})
}

func TestVisualsTokenNeverPrinted(t *testing.T) {
	token := testVisToken("visuals-never-printed")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)

	t.Run("a whole token in server data is redacted, not printed", func(t *testing.T) {
		f.listTitleToken = token
		defer func() { f.listTitleToken = "" }()
		code, out, errb := runVis(nil, "list")
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(out, token) || strings.Contains(errb, token) {
			t.Fatalf("the token was printed: %q", out)
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Fatalf("no redaction marker in %q", out)
		}
	})

	t.Run("a token hidden in a document body is redacted", func(t *testing.T) {
		f.listTitleToken = token
		defer func() { f.listTitleToken = "" }()
		code, out, errb := runVis(nil, "get", visDocA)
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(out, token) {
			t.Fatalf("the token was printed in the body")
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Fatalf("no redaction marker in %q", out)
		}
	})

	t.Run("a token split across JSON fields trips the guard", func(t *testing.T) {
		head, tail := token[:20], token[20:]
		split := `{"visuals":[{"id":"` + head + `","title":"` + tail + `","lens":"graph","head_revision":1,"updated_at":"2026-12-13T10:00:00Z"}]}`
		for _, args := range [][]string{{"list"}, {"--json", "list"}} {
			f.forcedStatus, f.forcedBody = 200, split
			code, out, errb := runVis(nil, args...)
			f.forcedStatus, f.forcedBody = 0, ""
			if code != 1 {
				t.Fatalf("%v: code %d stdout %q stderr %q", args, code, out, errb)
			}
			if out != "" {
				t.Fatalf("%v: guarded output was still printed: %q", args, out)
			}
			// The refusal has to name THIS command and THIS credential: an agent
			// reading it goes and rotates the token it is told about, so the
			// sessions line ("an orchestrator token") would send it to the wrong
			// file. Assert the whole line, not just "not shown".
			if want := visualsTokenRefusalLine + "\n"; errb != want {
				t.Fatalf("%v: stderr %q want %q", args, errb, want)
			}
			if errb == sessionsTokenRefusalLine+"\n" {
				t.Fatalf("%v: the sessions refusal line was reused", args)
			}
		}
	})

	t.Run("prose about vis_ is not refused", func(t *testing.T) {
		// A whole foreign vis_ token is redacted, an orphaned fragment is not.
		line := "vis_" + strings.Repeat("q", 43) + " and vis_partial are not this turn's token"
		if got := redactVisToken(line, token); !strings.Contains(got, "vis_[REDACTED]") || !strings.Contains(got, "vis_partial") {
			t.Fatalf("redaction touched the wrong text: %q", got)
		}
		if sessionsGuardedOutput(redactVisToken(line, token), "", token, io.Discard) {
			t.Fatalf("ordinary prose about vis_ was refused")
		}
	})
}

func TestVisualsHelpExamplesParse(t *testing.T) {
	// The guide must carry both examples verbatim and both must be documents
	// the validator accepts: an agent copy-pastes them.
	for name, example := range map[string]string{"graph": visualsExampleGraphJSON, "tree": visualsExampleTreeJSON} {
		doc, problems := visuals.Parse([]byte(example))
		if len(problems) > 0 {
			t.Fatalf("%s example refused: %+v", name, problems)
		}
		if doc == nil {
			t.Fatalf("%s example parsed to nothing", name)
		}
		if !strings.Contains(visualsGuide, example) {
			t.Fatalf("%s example is not in the guide", name)
		}
	}
	if !strings.Contains(visualsGuide, "proposed") || !strings.Contains(visualsGuide, "revise") {
		t.Fatal("the guide lost the two rules it exists to teach")
	}
	code, out, errb := runVis(nil, "help")
	if code != 0 || errb != "" {
		t.Fatalf("code %d stderr %q", code, errb)
	}
	if !strings.Contains(out, `"schema": "visual-doc/v1"`) {
		t.Fatalf("help did not print the examples: %q", out)
	}
}

func TestVisualsUsageDocumentsTheEnvironment(t *testing.T) {
	for _, want := range []string{"COMMUNICATION_VISUALS_TOKEN_FILE", "COMMUNICATION_VISUALS_URL", "COMMUNICATION_VISUALS_CONVERSATION_ID", "256 KiB", "exit codes"} {
		if !strings.Contains(visualsUsage, want) {
			t.Errorf("usage does not mention %s", want)
		}
	}
}

// TestVisualsNoEnvHelp: help works with no environment at all, which is what
// lets an operator read the guide outside a session.
func TestVisualsNoEnvHelp(t *testing.T) {
	t.Setenv("COMMUNICATION_VISUALS_URL", "")
	t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", filepath.Join(t.TempDir(), "none"))
	code, out, _ := runVis(nil, "help")
	if code != 0 || !strings.Contains(out, "visuals —") {
		t.Fatalf("code %d out %q", code, out)
	}
	if code, out, _ := runVis(nil, "list", "--help"); code != 0 || !strings.Contains(out, "usage: communication visuals") {
		t.Fatalf("code %d out %q", code, out)
	}
}

// TestVisualsUpdatedAtIgnored pins that the CLI reads only the four facts it
// prints: a response carrying an unusual timestamp still works.
func TestVisualsUpdatedAtIgnored(t *testing.T) {
	token := testVisToken("visuals-updated-at")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	f.forcedStatus, f.forcedBody = 200, `{"visuals":[{"id":"`+visDocC+`","title":"Tree","lens":"tree","head_revision":12,"updated_at":"not-a-time"}]}`
	defer func() { f.forcedStatus, f.forcedBody = 0, "" }()
	code, out, errb := runVis(nil, "list")
	if code != 0 {
		t.Fatalf("code %d stderr %q", code, errb)
	}
	if !strings.Contains(out, visDocC+"  r12  tree  Tree") {
		t.Fatalf("out %q", out)
	}
}

// TestVisualsTokenFileMustBePrivate pins ADR-0097 § 2's credential rule: the
// file must be a regular file with no group or other bits. A world-readable
// token is a token another user on the box can pick up, so it is refused with
// exit 2 and no request is sent.
func TestVisualsTokenFileMustBePrivate(t *testing.T) {
	token := testVisToken("visuals-token-mode")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)

	setFile := func(t *testing.T, path string) {
		t.Helper()
		t.Setenv("COMMUNICATION_VISUALS_URL", srv.URL)
		t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", path)
	}

	t.Run("a group- or world-readable file is refused", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o644, 0o640, 0o606, 0o444} {
			path := filepath.Join(t.TempDir(), "visuals-token")
			if err := os.WriteFile(path, []byte(token+"\n"), mode); err != nil {
				t.Fatal(err)
			}
			setFile(t, path)
			code, _, errb := runVis(nil, "list")
			if code != 2 {
				t.Fatalf("mode %o: code %d stderr %q", mode, code, errb)
			}
			if !strings.Contains(errb, path) || !strings.Contains(errb, "0400") {
				t.Fatalf("mode %o: stderr %q does not name the file and the mode it wanted", mode, errb)
			}
			if strings.Contains(errb, token) {
				t.Fatalf("mode %o: the token was echoed: %q", mode, errb)
			}
		}
		if len(f.requests) != 0 {
			t.Fatalf("a request was sent with an unreadable-by-strangers-only token")
		}
	})

	t.Run("a directory or symlink is refused", func(t *testing.T) {
		dir := t.TempDir()
		setFile(t, dir)
		if code, _, errb := runVis(nil, "list"); code != 2 || !strings.Contains(errb, "0400") {
			t.Fatalf("a directory as the token file: code %d stderr %q", code, errb)
		}
		// A symlink to a 0644 file is not a private credential either.
		target := filepath.Join(dir, "world")
		if err := os.WriteFile(target, []byte(token+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "visuals-token")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		setFile(t, link)
		if code, _, errb := runVis(nil, "list"); code != 2 || !strings.Contains(errb, "0400") {
			t.Fatalf("a symlink to a 0644 file: code %d stderr %q", code, errb)
		}
	})

	t.Run("0400 works", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "visuals-token")
		if err := os.WriteFile(path, []byte(token+"\n"), 0o400); err != nil {
			t.Fatal(err)
		}
		setFile(t, path)
		if code, _, errb := runVis(nil, "list"); code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
	})

	t.Run("there is no default token path", func(t *testing.T) {
		// The worker passes the turn-scoped file; a fixed default could not be
		// turn-scoped, so an unset environment is a refusal, not a guess.
		visualsEnv(t, srv, token)
		t.Setenv("COMMUNICATION_VISUALS_TOKEN_FILE", "")
		before := len(f.requests)
		code, _, errb := runVis(nil, "list")
		want := "COMMUNICATION_VISUALS_TOKEN_FILE is not set (visuals are available only inside an agent session that has them enabled)"
		if code != 2 || !strings.Contains(errb, want) {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(errb, ".communication/visuals-token") || strings.Contains(errb, "$HOME") {
			t.Fatalf("the refusal guessed a path: %q", errb)
		}
		if len(f.requests) != before {
			t.Fatalf("a request was sent with no token file configured")
		}
	})
}

// TestVisualsUsageSaysTheTokenFileIsRequired: the usage text is what an agent
// reads when the command refuses, so it must not promise a default file.
func TestVisualsUsageSaysTheTokenFileIsRequired(t *testing.T) {
	if strings.Contains(visualsUsage, "$HOME/.communication/visuals-token") {
		t.Fatal("the usage text still advertises a default token file the code refuses to guess")
	}
	if !strings.Contains(visualsUsage, "COMMUNICATION_VISUALS_TOKEN_FILE             REQUIRED") {
		t.Fatalf("the usage text does not mark the token file required:\n%s", visualsUsage)
	}
}

// TestVisualsJSONFirstPassRedacts checks the defence-in-depth the file header
// claims: --json writes the server's own bytes, so it goes through the same
// whole-token redaction the plain output does. A FOREIGN token (not this
// turn's, so the guard would not refuse) must still not be printed whole.
func TestVisualsJSONFirstPassRedacts(t *testing.T) {
	token := testVisToken("visuals-json-redaction")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	foreign := testVisToken("someone-elses-turn")
	if foreign == token {
		t.Fatal("the fixtures produced one token for two seeds")
	}

	t.Run("list --json", func(t *testing.T) {
		f.listTitleToken = foreign
		defer func() { f.listTitleToken = "" }()
		code, out, errb := runVis(nil, "list", "--json")
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(out, foreign) {
			t.Fatalf("--json printed a foreign token whole: %q", out)
		}
		if !strings.Contains(out, "vis_[REDACTED]") {
			t.Fatalf("no redaction marker in %q", out)
		}
	})

	t.Run("get --json", func(t *testing.T) {
		f.listTitleToken = foreign
		defer func() { f.listTitleToken = "" }()
		code, out, errb := runVis(nil, "get", visDocA, "--json")
		if code != 0 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if strings.Contains(out, foreign) {
			t.Fatalf("--json printed a foreign token whole: %q", out)
		}
		if !strings.Contains(out, "vis_[REDACTED]") {
			t.Fatalf("no redaction marker in %q", out)
		}
	})
}

// TestVisualsUsageErrorsPrintUsage: exit 2 is only useful if the agent sees the
// commands it got wrong; `sessions` prints the block on every usage error and
// so does this one.
func TestVisualsUsageErrorsPrintUsage(t *testing.T) {
	token := testVisToken("visuals-usage-block")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	doc := writeDoc(t, visualsExampleGraphJSON)

	cases := [][]string{
		{"list", "surplus"},
		{"frobnicate"},
		{"publish", "--file", doc},
		{"revise", visDocA, "--base", "0", "--file", doc},
		{"get", visDocA, "--revision", "0"},
		{"--json", "list", "--json"},
	}
	before := len(f.requests)
	for _, args := range cases {
		code, out, errb := runVis(strings.NewReader(visualsExampleGraphJSON), args...)
		if code != 2 {
			t.Errorf("%v: code %d stderr %q", args, code, errb)
		}
		if !strings.Contains(errb, "visuals:") {
			t.Errorf("%v: no message in %q", args, errb)
		}
		if !strings.Contains(errb, "usage: communication visuals") {
			t.Errorf("%v: no usage block in %q", args, errb)
		}
		if strings.Contains(out, "usage: communication visuals") {
			t.Errorf("%v: usage went to stdout: %q", args, out)
		}
	}
	if len(f.requests) != before {
		t.Fatalf("usage errors reached the server: %d requests", len(f.requests)-before)
	}
}

// TestVisualsJSONFlag: --json anywhere exactly once; a second one is a usage
// error; a --json that is a flag's value stays that value.
func TestVisualsJSONFlag(t *testing.T) {
	token := testVisToken("visuals-json-flag")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)

	if _, asJSON, dup := visTakeJSON([]string{"publish", "--json", "--conversation", conv}); asJSON != true || dup {
		t.Fatalf("a --json after the command was not taken: %+v %+v", asJSON, dup)
	}
	if _, asJSON, dup := visTakeJSON([]string{"publish", "--file", "--json"}); asJSON == true || dup {
		t.Fatalf("--file --json was stripped off the file name: asJSON %v dup %v", asJSON, dup)
	}
	if _, _, dup := visTakeJSON([]string{"--json", "list", "--json"}); !dup {
		t.Fatal("a second --json was not reported")
	}

	// `publish --file --json` therefore tries to read the file named `--json`:
	// a usage error naming it, with no request.
	before := len(f.requests)
	code, _, errb := runVis(strings.NewReader(visualsExampleGraphJSON), "publish", "--conversation", conv, "--file", "--json")
	if code != 2 || !strings.Contains(errb, "--json") {
		t.Fatalf("code %d stderr %q", code, errb)
	}
	if len(f.requests) != before {
		t.Fatalf("a mangled file name reached the server")
	}
}

// TestVisualsRevisionFlagAndServerRefusals: an explicit --revision is a number
// (0 is not the head), and a 422 without a problems array is still a refusal
// (exit 4), not a transport error an agent would retry.
func TestVisualsRevisionFlagAndServerRefusals(t *testing.T) {
	token := testVisToken("visuals-revision")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)

	for _, bad := range []string{"0", "-1", "abc"} {
		before := len(f.requests)
		code, _, errb := runVis(nil, "get", visDocA, "--revision", bad)
		if code != 2 || !strings.Contains(errb, "--revision") {
			t.Fatalf("--revision %s: code %d stderr %q", bad, code, errb)
		}
		if len(f.requests) != before {
			t.Fatalf("--revision %s reached the server", bad)
		}
	}

	t.Run("a 422 without problems exits 4", func(t *testing.T) {
		// The fake answers any revision other than 2 the way the handler does
		// for `invalid_revision`: a problem with no `problems` array.
		code, _, errb := runVis(nil, "get", visDocA, "--revision", "3")
		if code != 4 {
			t.Fatalf("code %d stderr %q", code, errb)
		}
		if !strings.Contains(errb, "revision must be a whole revision number of at least 1.") {
			t.Fatalf("stderr %q lost the server's own detail", errb)
		}
	})
}

// TestVisualsReviseRefusesLocally: the local parse guard is not publish-only —
// a revise whose body will not validate must cost no round trip either.
func TestVisualsReviseRefusesLocally(t *testing.T) {
	token := testVisToken("visuals-revise-local")
	const conv = "11111111-1111-4111-8111-111111111111"
	f, srv := fakeServer(t, token, conv)
	visualsEnv(t, srv, token)
	before := len(f.requests)

	path := writeDoc(t, `{"schema":"visual-doc/v1","lens":"graph","title":"x","graph":{"kind":"flow"}}`)
	code, _, errb := runVis(nil, "revise", visDocA, "--base", "3", "--file", path)
	if code != 4 {
		t.Fatalf("code %d stderr %q", code, errb)
	}
	if !strings.Contains(errb, "/graph/nodes: ") {
		t.Fatalf("stderr %q does not name the problem", errb)
	}
	if len(f.requests) != before {
		t.Fatalf("a locally refused document reached the server: %s", f.bodies[len(f.bodies)-1])
	}
}
