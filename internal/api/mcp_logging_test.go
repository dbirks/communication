package api

// The MCP endpoints owe the operator one structured log line per request — the
// line that says why an MCP client gave up after the first exchange (the
// ADR-0098 production incident), on every path: answered, accepted as a
// notification, and refused before dispatch (framing errors and modern-envelope
// validation alike). These tests capture the endpoints' slog output into a
// buffer and assert one line per request on each path, and — the other half of
// the contract — that the line never carries the bearer token or any body text.

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mcpLogCapture is the slog sink the logging tests read back: every line the
// endpoint writes, as one JSON record.
type mcpLogCapture struct {
	buf bytes.Buffer
	log *slog.Logger
}

func newMCPLogCapture() *mcpLogCapture {
	c := &mcpLogCapture{}
	c.log = slog.New(slog.NewJSONHandler(&c.buf, nil))
	return c
}

// drain returns the log lines written since the last drain: the raw text (the
// confidentiality assertions read it) and the decoded records.
func (c *mcpLogCapture) drain(t *testing.T) (raw string, recs []map[string]any) {
	t.Helper()
	raw = strings.TrimRight(c.buf.String(), "\n")
	c.buf.Reset()
	if raw == "" {
		return raw, nil
	}
	for _, line := range strings.Split(raw, "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not one JSON record: %v", line, err)
		}
		recs = append(recs, rec)
	}
	return raw, recs
}

// mcpLogDo POSTs one body with the full header set the log line reports on:
// a bearer token, an Accept, a User-Agent and a correlation id.
func mcpLogDo(t *testing.T, s *Server, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "rv2-log-probe/1.0")
	req.Header.Set("X-Request-ID", "rv2-log-test")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// mcpLogErrorCode reads the error_code attribute of one record; JSON numbers
// decode as float64.
func mcpLogErrorCode(t *testing.T, rec map[string]any) (int, bool) {
	t.Helper()
	v, ok := rec["error_code"].(float64)
	return int(v), ok
}

// mcpEndpointLines keeps only the endpoint's own per-request lines out of the
// drained records: the server also writes an access-log line ("http request")
// and the internal routes their own lines, none of which is what this contract
// is about.
func mcpEndpointLines(recs []map[string]any, name string) []map[string]any {
	var out []map[string]any
	for _, rec := range recs {
		msg, _ := rec["msg"].(string)
		if msg == name || msg == name+" refused" {
			out = append(out, rec)
		}
	}
	return out
}

// mcpLineLeaks reports whether one endpoint line carries any of the secrets the
// contract forbids in the log.
func mcpLineLeaks(t *testing.T, rec map[string]any, secrets ...string) {
	t.Helper()
	encoded, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("re-encode log record: %v", err)
	}
	for _, secret := range secrets {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("log line leaks %q: %s", secret, encoded)
		}
	}
}

// TestOrchestratorMCPOneStructuredLinePerRequest walks every path of the
// orchestrator endpoint and asserts the one-line-per-request contract.
func TestOrchestratorMCPOneStructuredLinePerRequest(t *testing.T) {
	s := newMCPTestServer(t)
	cap := newMCPLogCapture()
	s.logger = cap.log
	const path = "/api/v1/orchestrator/mcp"

	// An answered request: exactly one endpoint line carrying the method, request
	// id, Accept and User-Agent — and never the bearer token or the body's
	// arguments.
	rec := mcpLogDo(t, s, path, mcpTestToken,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"id":"s-1","text":"RV2-BODY-SECRET"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, want 200", rec.Code)
	}
	raw, recs := cap.drain(t)
	lines := mcpEndpointLines(recs, "orchestrator mcp")
	if len(lines) != 1 {
		t.Fatalf("answered request wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	line := lines[0]
	if line["method"] != "tools/call" {
		t.Errorf("method = %v, want tools/call", line["method"])
	}
	if line["request_id"] != "rv2-log-test" {
		t.Errorf("request_id = %v, want the X-Request-ID the middleware adopted", line["request_id"])
	}
	if line["accept"] != "application/json, text/event-stream" {
		t.Errorf("accept = %v, want the request's Accept", line["accept"])
	}
	if line["user_agent"] != "rv2-log-probe/1.0" {
		t.Errorf("user_agent = %v, want the request's User-Agent", line["user_agent"])
	}
	if _, hasErr := line["error_code"]; hasErr {
		t.Errorf("answered request logged error_code %v", line["error_code"])
	}
	mcpLineLeaks(t, line, mcpTestToken, "RV2-BODY-SECRET", "Bearer ", "send_message")

	// initialize: the line carries the protocol version the client asked for.
	rec = mcpLogDo(t, s, path, mcpTestToken,
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "orchestrator mcp")
	if len(lines) != 1 {
		t.Fatalf("initialize wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "orchestrator mcp" || lines[0]["method"] != "initialize" {
		t.Errorf("initialize line = %v, want orchestrator mcp/initialize", lines[0])
	}
	if lines[0]["client_protocol"] != "2025-06-18" {
		t.Errorf("client_protocol = %v, want the client's 2025-06-18", lines[0]["client_protocol"])
	}

	// A notification is accepted with 202 — and still gets its one line.
	rec = mcpLogDo(t, s, path, mcpTestToken, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "orchestrator mcp")
	if len(lines) != 1 {
		t.Fatalf("notification wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "orchestrator mcp" || lines[0]["method"] != "notifications/initialized" {
		t.Errorf("notification line = %v, want orchestrator mcp/notifications/initialized", lines[0])
	}
	if _, hasErr := lines[0]["error_code"]; hasErr {
		t.Errorf("notification logged error_code %v", lines[0]["error_code"])
	}

	// A modern envelope without its HTTP mirrors is refused by validation: the
	// refusal is logged too, with the error code.
	rec = mcpLogDo(t, s, path, mcpTestToken,
		`{"jsonrpc":"2.0","id":3,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("validation refusal status = %d, want 400", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "orchestrator mcp")
	if len(lines) != 1 {
		t.Fatalf("validation refusal wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "orchestrator mcp refused" {
		t.Errorf("msg = %v, want \"orchestrator mcp refused\"", lines[0]["msg"])
	}
	if lines[0]["method"] != "server/discover" {
		t.Errorf("method = %v, want server/discover", lines[0]["method"])
	}
	if code, ok := mcpLogErrorCode(t, lines[0]); !ok || code != mcpErrHeaderMismatch {
		t.Errorf("error_code = %v, want %d", lines[0]["error_code"], mcpErrHeaderMismatch)
	}

	// A request that never parsed is refused before any envelope exists: one
	// line, the parse error code, no method.
	rec = mcpLogDo(t, s, path, mcpTestToken, ``)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty body status = %d, want 200 with a JSON-RPC error", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "orchestrator mcp")
	if len(lines) != 1 {
		t.Fatalf("empty body wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "orchestrator mcp refused" {
		t.Errorf("msg = %v, want \"orchestrator mcp refused\"", lines[0]["msg"])
	}
	if code, ok := mcpLogErrorCode(t, lines[0]); !ok || code != mcpErrParse {
		t.Errorf("error_code = %v, want %d", lines[0]["error_code"], mcpErrParse)
	}
	if _, hasMethod := lines[0]["method"]; hasMethod {
		t.Errorf("parse refusal logged a method %v before the body parsed", lines[0]["method"])
	}
}

// TestVisualsMCPOneStructuredLinePerRequest is the same contract on the visuals
// endpoint: the helper the two share must log both endpoints identically.
func TestVisualsMCPOneStructuredLinePerRequest(t *testing.T) {
	fx := newVisMCPFixture(t)
	cap := newMCPLogCapture()
	fx.server.logger = cap.log
	const path = "/api/v1/visuals/mcp"

	rec := mcpLogDo(t, fx.server, path, visTokenOK,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"visuals_publish","arguments":{"body":{"schema":"RV2-BODY-SECRET"}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, want 200", rec.Code)
	}
	raw, recs := cap.drain(t)
	lines := mcpEndpointLines(recs, "visuals mcp")
	if len(lines) != 1 {
		t.Fatalf("answered request wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	line := lines[0]
	if line["msg"] != "visuals mcp" {
		t.Errorf("msg = %v, want \"visuals mcp\"", line["msg"])
	}
	if line["method"] != "tools/call" {
		t.Errorf("method = %v, want tools/call", line["method"])
	}
	if line["request_id"] != "rv2-log-test" {
		t.Errorf("request_id = %v, want the X-Request-ID the middleware adopted", line["request_id"])
	}
	if line["accept"] != "application/json, text/event-stream" {
		t.Errorf("accept = %v, want the request's Accept", line["accept"])
	}
	if line["user_agent"] != "rv2-log-probe/1.0" {
		t.Errorf("user_agent = %v, want the request's User-Agent", line["user_agent"])
	}
	if _, hasErr := line["error_code"]; hasErr {
		t.Errorf("answered request logged error_code %v", line["error_code"])
	}
	mcpLineLeaks(t, line, visTokenOK, "RV2-BODY-SECRET", "Bearer ", "visuals_publish")

	rec = mcpLogDo(t, fx.server, path, visTokenOK,
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "visuals mcp")
	if len(lines) != 1 {
		t.Fatalf("initialize wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "visuals mcp" || lines[0]["method"] != "initialize" {
		t.Errorf("initialize line = %v, want visuals mcp/initialize", lines[0])
	}
	if lines[0]["client_protocol"] != "2025-06-18" {
		t.Errorf("client_protocol = %v, want the client's 2025-06-18", lines[0]["client_protocol"])
	}

	rec = mcpLogDo(t, fx.server, path, visTokenOK, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "visuals mcp")
	if len(lines) != 1 {
		t.Fatalf("notification wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "visuals mcp" || lines[0]["method"] != "notifications/initialized" {
		t.Errorf("notification line = %v, want visuals mcp/notifications/initialized", lines[0])
	}

	rec = mcpLogDo(t, fx.server, path, visTokenOK,
		`{"jsonrpc":"2.0","id":3,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("validation refusal status = %d, want 400", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "visuals mcp")
	if len(lines) != 1 {
		t.Fatalf("validation refusal wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "visuals mcp refused" {
		t.Errorf("msg = %v, want \"visuals mcp refused\"", lines[0]["msg"])
	}
	if code, ok := mcpLogErrorCode(t, lines[0]); !ok || code != mcpErrHeaderMismatch {
		t.Errorf("error_code = %v, want %d", lines[0]["error_code"], mcpErrHeaderMismatch)
	}

	rec = mcpLogDo(t, fx.server, path, visTokenOK, ``)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty body status = %d, want 200 with a JSON-RPC error", rec.Code)
	}
	raw, recs = cap.drain(t)
	lines = mcpEndpointLines(recs, "visuals mcp")
	if len(lines) != 1 {
		t.Fatalf("empty body wrote %d endpoint log lines, want exactly 1: %s", len(lines), raw)
	}
	if lines[0]["msg"] != "visuals mcp refused" {
		t.Errorf("msg = %v, want \"visuals mcp refused\"", lines[0]["msg"])
	}
	if code, ok := mcpLogErrorCode(t, lines[0]); !ok || code != mcpErrParse {
		t.Errorf("error_code = %v, want %d", lines[0]["error_code"], mcpErrParse)
	}
}

// TestMCPOversizedBodyIsLogged: a body over the limit is refused with 413 before
// any JSON-RPC exists, and that refusal still writes the endpoint's one line —
// an agent publishing an oversized document otherwise leaves nothing in the log
// saying why its call failed.
func TestMCPOversizedBodyIsLogged(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"x":"` +
		strings.Repeat("A", MaxJSONBodyBytes) + `"}}`

	orch := newMCPTestServer(t)
	vis := newVisMCPFixture(t)
	for _, tc := range []struct {
		name, path, token string
		s                 *Server
	}{
		{"orchestrator mcp", "/api/v1/orchestrator/mcp", mcpTestToken, orch},
		{"visuals mcp", "/api/v1/visuals/mcp", visTokenOK, vis.server},
	} {
		cap := newMCPLogCapture()
		tc.s.logger = cap.log
		rec := mcpLogDo(t, tc.s, tc.path, tc.token, big)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s: oversized body status = %d, want 413", tc.name, rec.Code)
		}
		raw, recs := cap.drain(t)
		lines := mcpEndpointLines(recs, tc.name)
		if len(lines) != 1 {
			t.Fatalf("%s: oversized body wrote %d endpoint log lines, want exactly 1: %.300s", tc.name, len(lines), raw)
		}
		if lines[0]["msg"] != tc.name+" refused" {
			t.Errorf("%s: msg = %v, want %q", tc.name, lines[0]["msg"], tc.name+" refused")
		}
		mcpLineLeaks(t, lines[0], tc.token, "Bearer ", "AAAAAAAA")
	}
}

// mcpErrBody is a request body whose Read always fails, the 400 path.
type mcpErrBody struct{}

func (mcpErrBody) Read([]byte) (int, error) { return 0, errors.New("mcp-log-test: body read failed") }
func (mcpErrBody) Close() error             { return nil }

// TestMCPUnreadableBodyIsLogged: a body that cannot be read is refused with 400
// before any JSON-RPC exists, and that refusal writes the endpoint's one line.
func TestMCPUnreadableBodyIsLogged(t *testing.T) {
	orch := newMCPTestServer(t)
	vis := newVisMCPFixture(t)
	for _, tc := range []struct {
		name, path, token string
		s                 *Server
	}{
		{"orchestrator mcp", "/api/v1/orchestrator/mcp", mcpTestToken, orch},
		{"visuals mcp", "/api/v1/visuals/mcp", visTokenOK, vis.server},
	} {
		cap := newMCPLogCapture()
		tc.s.logger = cap.log
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req.Body = mcpErrBody{}
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		tc.s.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: unreadable body status = %d, want 400", tc.name, rec.Code)
		}
		raw, recs := cap.drain(t)
		lines := mcpEndpointLines(recs, tc.name)
		if len(lines) != 1 {
			t.Fatalf("%s: unreadable body wrote %d endpoint log lines, want exactly 1: %.300s", tc.name, len(lines), raw)
		}
		if lines[0]["msg"] != tc.name+" refused" {
			t.Errorf("%s: msg = %v, want %q", tc.name, lines[0]["msg"], tc.name+" refused")
		}
		mcpLineLeaks(t, lines[0], tc.token, "Bearer ")
	}
}
