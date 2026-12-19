package api

// The visuals MCP endpoint's tests (ADR-0097 § 2, the visuals twin of ADR-0095's
// orchestrator MCP): the same framing, the same guard, and — the whole point —
// tools that are the bearer routes themselves, so what these tests assert about
// a tool call is what the REST routes in visuals_test.go answer, arrived at over
// JSON-RPC. The store is the same strict fake: a tool call that swapped the
// conversation, skipped the validator or echoed a refused body would fail here.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newVisMCPFixture is the route fixture with the MCP endpoint registered beside
// it — the wiring serve runs, in one place.
func newVisMCPFixture(t *testing.T) *visFixture {
	t.Helper()
	fx := newVisFixture(t)
	RegisterVisualsMCP(fx.server, func() VisualsTokens { return fx.tokens })
	return fx
}

// visMCPDo POSTs one JSON-RPC message with the given bearer.
func visMCPDo(t *testing.T, fx *visFixture, body, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/visuals/mcp", strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return do(t, fx.server, req)
}

// visMCPResult decodes the result field of a JSON-RPC response.
func visMCPResult(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out struct {
		Result map[string]any `json:"result"`
		Error  *mcpError      `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	if out.Error != nil {
		t.Fatalf("unexpected JSON-RPC error %+v", out.Error)
	}
	return out.Result
}

// visMCPTool decodes a tools/call result into its text and isError flag.
func visMCPTool(t *testing.T, res map[string]any) (text string, isErr bool) {
	t.Helper()
	content, ok := res["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("tool result content = %v, want one item", res["content"])
	}
	item, _ := content[0].(map[string]any)
	if item["type"] != "text" {
		t.Errorf("content item type = %v, want text", item["type"])
	}
	text, _ = item["text"].(string)
	isErr, _ = res["isError"].(bool)
	return text, isErr
}

// visMCPProblem decodes a tool error into the REST problem it carries. The
// isError assertion is part of the helper: a successful tool result is not a
// substitute for the route's refusal.
func visMCPProblem(t *testing.T, rec *httptest.ResponseRecorder) Problem {
	t.Helper()
	text, isErr := visMCPTool(t, visMCPResult(t, rec))
	if !isErr {
		t.Fatalf("tool result isError = false, want an error; text = %q", text)
	}
	var problem Problem
	if err := json.Unmarshal([]byte(text), &problem); err != nil {
		t.Fatalf("tool error text = %q, want problem JSON: %v", text, err)
	}
	return problem
}

func TestVisualsMCPInitialize(t *testing.T) {
	fx := newVisMCPFixture(t)

	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1.0.0"}}}`, visTokenOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", rec.Code)
	}
	t.Logf("initialize response: %d bytes: %s", rec.Body.Len(), rec.Body.String())
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (JSON-response mode)", ct)
	}
	if sid := rec.Header().Get("Mcp-Session-Id"); sid == "" {
		t.Error("initialize did not return an Mcp-Session-Id header")
	}
	res := visMCPResult(t, rec)
	if res["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want the client's echoed 2025-06-18", res["protocolVersion"])
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Errorf("capabilities = %v, want tools", caps)
	}
	info, _ := res["serverInfo"].(map[string]any)
	if info["name"] != "communication-visuals" || info["version"] != "1" {
		t.Errorf("serverInfo = %v", info)
	}

	// The other Streamable HTTP revision named by clients is echoed too.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, visTokenOK)
	if res := visMCPResult(t, rec); res["protocolVersion"] != "2025-03-26" {
		t.Errorf("protocolVersion = %v, want the client's echoed 2025-03-26", res["protocolVersion"])
	}

	// An unsupported version gets the latest supported one.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, visTokenOK)
	if res := visMCPResult(t, rec); res["protocolVersion"] != mcpLatestProtocol {
		t.Errorf("protocolVersion = %v, want %s", res["protocolVersion"], mcpLatestProtocol)
	}
}

func TestVisualsMCPToolsList(t *testing.T) {
	fx := newVisMCPFixture(t)
	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, visTokenOK)
	res := visMCPResult(t, rec)
	tools, ok := res["tools"].([]any)
	if !ok {
		t.Fatalf("tools/list result = %v", res)
	}
	want := map[string]bool{"visuals_publish": false, "visuals_revise": false,
		"visuals_list": false, "visuals_show": false}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if _, known := want[name]; !known {
			t.Errorf("unexpected tool %q", name)
			continue
		}
		want[name] = true
		desc, _ := tool["description"].(string)
		if desc == "" || tool["inputSchema"] == nil {
			t.Errorf("tool %q lacks description or inputSchema", name)
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		if required, present := schema["required"]; present {
			if _, ok := required.([]any); !ok {
				t.Errorf("tool %q inputSchema.required = %#v, want omitted or an array", name, required)
			}
		}
		// The brief's promise: the descriptions state the visual-doc/v1 shape and
		// point at the state vocabulary and refs.
		if !strings.Contains(desc, "visual-doc/v1") {
			t.Errorf("tool %q description does not state the visual-doc/v1 shape: %q", name, desc)
		}
	}
	if len(tools) != 4 {
		t.Errorf("tool count = %d, want 4", len(tools))
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("missing tool %q", name)
		}
	}
	// The state vocabulary and refs belong to the descriptions of the tools that
	// take or return a body — the brief's "point at refs/proposed/added".
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if name != "visuals_publish" && name != "visuals_revise" && name != "visuals_show" {
			continue
		}
		desc, _ := tool["description"].(string)
		for _, word := range []string{"proposed", "added", "refs"} {
			if !strings.Contains(desc, word) {
				t.Errorf("tool %q description lacks %q: %q", name, word, desc)
			}
		}
	}
}

func TestVisualsMCPPublish(t *testing.T) {
	fx := newVisMCPFixture(t)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_publish","arguments":{"body":` +
		string(visGraphBody("mcp flow", "node")) + `}}}`
	rec := visMCPDo(t, fx, body, visTokenOK)
	res := visMCPResult(t, rec)
	text, isErr := visMCPTool(t, res)
	if isErr {
		t.Fatalf("visuals_publish: isError = true, text = %q", text)
	}
	// The publish landed as revision 1 of a new document in the token's own
	// conversation — the envelope's destination is the grant's, not an argument.
	if !strings.Contains(text, `"revision": 1`) {
		t.Errorf("publish text = %q, want revision 1", text)
	}
	docID := ""
	for id := range fx.store.docs {
		if id != visDocA && id != visDocB {
			docID = id
		}
	}
	if docID == "" || !strings.Contains(text, docID) {
		t.Errorf("publish text = %q, want the new document id %q", text, docID)
	}
	if head := fx.store.docs[docID].head; head.ConversationID != visConvOwn || head.ProjectID != visProjA {
		t.Errorf("the publish landed in %s/%s, want the token's own conversation/project", head.ProjectID, head.ConversationID)
	}

	// An invalid body is the REST route's 422, in tool-error form: the problem
	// body with its code and pointers, never the caller's text echoed back.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"visuals_publish","arguments":{"body":{"schema":"visual-doc/v1","lens":"graph","title":"bad"}}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if !isErr {
		t.Errorf("an invalid body: isError = false, text = %q", text)
	}
	if !strings.Contains(text, "visual_document_invalid") || !strings.Contains(text, "problems") {
		t.Errorf("invalid body text = %q, want the validator's problem list", text)
	}

	// A missing body argument is a protocol error, not a tool result.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"visuals_publish","arguments":{}}}`, visTokenOK)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidParams {
		t.Errorf("missing body = %s, want -32602 error", rec.Body.String())
	}

	// A conversation argument the tool does not take is ignored: the destination
	// is the grant's, so no call can aim a publish at another chat.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"visuals_publish","arguments":{"conversation_id":"`+visConvOther+`","body":`+string(visGraphBody("elsewhere", "x"))+`}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	if text, isErr = visMCPTool(t, res); isErr {
		t.Fatalf("publish with a stray conversation_id: isError = %v, text = %q", isErr, text)
	}
	found := false
	for id, d := range fx.store.docs {
		if id != visDocA && id != visDocB && d.head.Title == "elsewhere" {
			found = true
			if d.head.ConversationID != visConvOwn {
				t.Errorf("the stray conversation_id aimed the publish at %s", d.head.ConversationID)
			}
		}
	}
	if !found {
		t.Error("the stray-conversation publish never landed")
	}

	// A body naming a live credential is the 400 refusal, not a stored document.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"visuals_publish","arguments":{"body":{"schema":"visual-doc/v1","lens":"graph","title":"leaky","note":"`+visTokenOK+`"}}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if !isErr || !strings.Contains(text, "visual_body_carries_token") {
		t.Errorf("a credential-carrying body: isError = %v, text = %q", isErr, text)
	}
	if strings.Contains(text, visTokenOK) {
		t.Errorf("the refusal echoed the credential: %q", text)
	}
}

func TestVisualsMCPRevise(t *testing.T) {
	fx := newVisMCPFixture(t)

	// The happy path: base 2 is the head, so revision 3 lands.
	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_revise","arguments":{"visual_id":"`+visDocA+
		`","base_revision":2,"body":`+string(visGraphBody("flow", "third"))+`}}}`, visTokenOK)
	res := visMCPResult(t, rec)
	text, isErr := visMCPTool(t, res)
	if isErr {
		t.Fatalf("visuals_revise: isError = true, text = %q", text)
	}
	if !strings.Contains(text, `"revision": 3`) {
		t.Errorf("revise text = %q, want revision 3", text)
	}

	// A stale base is the 409 with the head to rebase on — the fact that turns a
	// refusal into progress, carried in the tool-error text.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"visuals_revise","arguments":{"visual_id":"`+visDocA+
		`","base_revision":1,"body":`+string(visGraphBody("flow", "stale"))+`}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if !isErr {
		t.Errorf("a stale base: isError = false, text = %q", text)
	}
	if !strings.Contains(text, "base_revision_stale") || !strings.Contains(text, `"head_revision": 3`) {
		t.Errorf("stale base text = %q, want base_revision_stale and the current head", text)
	}

	// A body declaring the other lens is refused: a document keeps its lens.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"visuals_revise","arguments":{"visual_id":"`+visDocA+
		`","base_revision":3,"body":`+string(visTreeBody("a tree"))+`}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if !isErr || !strings.Contains(text, "lens_change_refused") {
		t.Errorf("a lens change: isError = %v, text = %q", isErr, text)
	}

	// A missing base_revision is a protocol error before any route is reached.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"visuals_revise","arguments":{"visual_id":"`+visDocA+`","body":`+string(visGraphBody("flow", "x"))+`}}}`, visTokenOK)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidParams {
		t.Errorf("missing base_revision = %s, want -32602 error", rec.Body.String())
	}
}

func TestVisualsMCPShowScopeBoundary(t *testing.T) {
	for _, tt := range []struct {
		name           string
		projectID      string
		conversationID string
		wantStatus     int
	}{
		{name: "another project", projectID: visProjB, conversationID: visConvForeign, wantStatus: http.StatusNotFound},
		{name: "another conversation in the same project", projectID: visProjA, conversationID: visConvOther, wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newVisMCPFixture(t)
			fx.store.docs[visDocB].head.ProjectID = tt.projectID
			fx.store.docs[visDocB].head.ConversationID = tt.conversationID

			rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"`+visDocB+`"}}}`, visTokenOK)
			problem := visMCPProblem(t, rec)
			if problem.Status != tt.wantStatus {
				t.Errorf("visuals_show visDocB problem status = %d, want %d; text = %+v", problem.Status, tt.wantStatus, problem)
			}
		})
	}
}

func TestVisualsMCPReviseScopeBoundary(t *testing.T) {
	for _, tt := range []struct {
		name           string
		projectID      string
		conversationID string
		wantStatus     int
	}{
		{name: "another project", projectID: visProjB, conversationID: visConvForeign, wantStatus: http.StatusNotFound},
		{name: "another conversation in the same project", projectID: visProjA, conversationID: visConvOther, wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newVisMCPFixture(t)
			fx.store.docs[visDocB].head.ProjectID = tt.projectID
			fx.store.docs[visDocB].head.ConversationID = tt.conversationID

			rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_revise","arguments":{"visual_id":"`+visDocB+`","base_revision":1,"body":`+string(visTreeBody("not mine"))+`}}}`, visTokenOK)
			problem := visMCPProblem(t, rec)
			if problem.Status != tt.wantStatus {
				t.Errorf("visuals_revise visDocB problem status = %d, want %d; text = %+v", problem.Status, tt.wantStatus, problem)
			}
			if head := fx.store.docs[visDocB].head.HeadRevision; head != 1 {
				t.Errorf("refused revise changed visDocB head to %d, want 1", head)
			}
		})
	}
}

func TestVisualsMCPList(t *testing.T) {
	fx := newVisMCPFixture(t)
	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_list","arguments":{}}}`, visTokenOK)
	res := visMCPResult(t, rec)
	text, isErr := visMCPTool(t, res)
	if isErr {
		t.Fatalf("visuals_list: isError = true, text = %q", text)
	}
	// The token's own conversation's rail — and nothing of another conversation's,
	// even in the same project.
	if !strings.Contains(text, visDocA) || !strings.Contains(text, `"title": "flow"`) ||
		!strings.Contains(text, `"head_revision": 2`) {
		t.Errorf("list text = %q, want the token's own document's head summary", text)
	}
	if strings.Contains(text, visDocB) || strings.Contains(text, "elsewhere") {
		t.Errorf("list text = %q, want nothing outside the token's conversation", text)
	}
}

func TestVisualsMCPShow(t *testing.T) {
	fx := newVisMCPFixture(t)

	// The head, with its revision list and the stored stale flag.
	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"`+visDocA+`"}}}`, visTokenOK)
	res := visMCPResult(t, rec)
	text, isErr := visMCPTool(t, res)
	if isErr {
		t.Fatalf("visuals_show: isError = true, text = %q", text)
	}
	for _, want := range []string{`"revision": 2`, `"second"`, `"stale": true`, `"revisions"`} {
		if !strings.Contains(text, want) {
			t.Errorf("show text = %q, want it to carry %s", text, want)
		}
	}

	// An explicit revision reads that body instead.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"`+visDocA+`","revision":1}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if isErr || !strings.Contains(text, `"first"`) || !strings.Contains(text, `"revision": 1`) {
		t.Errorf("revision 1 read: isError = %v, text = %q", isErr, text)
	}

	// An unknown id is the 404 that hides existence, in tool-error form.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"01987a75-9999-9999-9999-abcdefabcdef"}}}`, visTokenOK)
	res = visMCPResult(t, rec)
	text, isErr = visMCPTool(t, res)
	if !isErr || !strings.Contains(text, "No such visual document.") {
		t.Errorf("unknown id: isError = %v, text = %q", isErr, text)
	}

	// Zero and negative revisions are forwarded to the REST route, which refuses
	// them with its own 422 rather than silently reading the head.
	for _, tc := range []struct{ id, revision string }{{"5", "0"}, {"6", "-2"}} {
		rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":`+tc.id+`,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"`+visDocA+`","revision":`+tc.revision+`}}}`, visTokenOK)
		problem := visMCPProblem(t, rec)
		if problem.Status != http.StatusUnprocessableEntity || !strings.Contains(problem.Type, "invalid_revision") {
			t.Errorf("revision %s: problem = %+v, want the REST invalid_revision 422", tc.revision, problem)
		}
	}

	// A revision that is not a number is refused before any route is reached: the
	// argument is an integer, and a string is a protocol error, not a clamp.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"visuals_show","arguments":{"visual_id":"`+visDocA+`","revision":"head"}}}`, visTokenOK)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidParams {
		t.Errorf("a non-numeric revision = %s, want -32602 error", rec.Body.String())
	}
}

func TestVisualsMCPBadToken(t *testing.T) {
	fx := newVisMCPFixture(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	// No bearer and a wrong one are the guard's 401, before any tool runs, and
	// neither response repeats the credential.
	for name, bearer := range map[string]string{"no bearer": "", "wrong token": "vis_wrong_token_material_rte"} {
		rec := visMCPDo(t, fx, body, bearer)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), visTokenOK) {
			t.Errorf("%s: token leaked in response body", name)
		}
	}
	// A token the verifier cannot decide is 503, never a fake "your token is bad".
	rec := visMCPDo(t, fx, body, visTokenGone)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unreachable verifier: status = %d, want 503", rec.Code)
	}

	// The token never appears in any successful response, tool result included.
	for _, b := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		body,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"visuals_list","arguments":{}}}`,
	} {
		rec := visMCPDo(t, fx, b, visTokenOK)
		if strings.Contains(rec.Body.String(), visTokenOK) ||
			strings.Contains(strings.Join(rec.Header().Values("Mcp-Session-Id"), ""), visTokenOK) {
			t.Errorf("token leaked: %s", rec.Body.String())
		}
	}
}

func TestVisualsMCPProtocol(t *testing.T) {
	fx := newVisMCPFixture(t)

	// Notifications answer 202 with no body; ping answers {}.
	rec := visMCPDo(t, fx, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, visTokenOK)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Errorf("notification: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, visTokenOK)
	if res := visMCPResult(t, rec); res == nil || len(res) != 0 {
		t.Errorf("ping result = %v, want {}", res)
	}

	// A request with an id but no method is invalid, not a notification.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":4}`,
		`{"jsonrpc":"2.0","id":5,"method":""}`,
	} {
		rec = visMCPDo(t, fx, body, visTokenOK)
		var missing struct {
			Error *mcpError `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &missing); err != nil || missing.Error == nil || missing.Error.Code != mcpErrInvalidRequest {
			t.Errorf("missing method = %s, want -32600 error", rec.Body.String())
		}
	}

	// Unknown method: -32601. Batch: -32600. Unknown tool: -32602.
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, visTokenOK)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrMethodNotFound {
		t.Fatalf("unknown method = %s, want -32601", rec.Body.String())
	}
	rec = visMCPDo(t, fx, `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`, visTokenOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidRequest {
		t.Errorf("batch = %s, want a -32600 error", rec.Body.String())
	}
	rec = visMCPDo(t, fx, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rm_rf","arguments":{}}}`, visTokenOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidParams {
		t.Errorf("unknown tool = %s, want -32602 error", rec.Body.String())
	}

	// GET: 405, no SSE stream — behind the same guard.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/visuals/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+visTokenOK)
	rec = do(t, fx.server, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "POST" {
		t.Errorf("Allow = %q, want POST", allow)
	}
	// And the GET is a visuals route too: without a token it is the guard's 401.
	rec = do(t, fx.server, httptest.NewRequest(http.MethodGet, "/api/v1/visuals/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET without a token: status = %d, want 401", rec.Code)
	}
}

// TestVisualsMCPMountIsUnderThePrefix is the scope discipline's own test: the
// endpoint registers through HandleVisuals, so a future refactor that moves it
// outside /api/v1/visuals panics at startup rather than widening the credential.
func TestVisualsMCPMountIsUnderThePrefix(t *testing.T) {
	s := New(Config{ReplicaName: "r-1", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 43}, nil, nil)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("mounting the MCP endpoint outside the visuals prefix did not panic")
			}
		}()
		s.HandleVisuals(func() VisualsTokens { return nil }, "POST /api/v1/elsewhere/mcp", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	}()
	// The real mount does not panic: it is under the prefix.
	RegisterVisualsMCP(s, func() VisualsTokens { return nil })
}
