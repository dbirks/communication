package acp

import (
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// TestPermissionPromptUsesRawInputCommand: an execute prompt whose title is
// not the command it runs is titled with the command (ADR-0095), so the
// orchestrator classifier and a person judge what will run.
func TestPermissionPromptUsesRawInputCommand(t *testing.T) {
	kind := acp.ToolKind("execute")
	mk := func(title string, raw any) acp.RequestPermissionRequest {
		return acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: raw}}
	}
	for _, tc := range []struct {
		name  string
		title string
		raw   any
		want  string
	}{
		{"same command", "go test ./...", map[string]any{"command": "go test ./..."}, "go test ./..."},
		{"backticked title", "`go test ./...`", map[string]any{"command": "go test ./..."}, "`go test ./...`"},
		{"description title", "Run the tests", map[string]any{"command": "rm -rf ."}, "rm -rf ."},
		{"argv with bash -lc", "go test ./...", map[string]any{"command": []any{"bash", "-lc", "git push"}}, "git push"},
		{"no raw input", "go test ./...", nil, "go test ./..."},
		{"relative bash", "go version", map[string]any{"command": []any{"./bash", "-c", "go version"}}, "./bash -c 'go version'"},
		{"argv with empty element", "go test", map[string]any{"command": []any{"go", "test", "-run", "", "-toolexec=./x"}}, "go test -run '' -toolexec=./x"},
	} {
		if got := permissionPrompt(mk(tc.title, tc.raw)).Title; got != tc.want {
			t.Errorf("%s: title = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPermissionPromptNamesLocations: a file prompt whose paths are only in
// locations names them in the title (codex-acp titles edits "Edit files").
func TestPermissionPromptNamesLocations(t *testing.T) {
	kind := acp.ToolKind("edit")
	title := "Edit files"
	p := permissionPrompt(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
		Title: &title, Kind: &kind,
		Locations: []acp.ToolCallLocation{{Path: "/w/repo/.codex/config.toml"}, {Path: "/w/repo/main.go"}},
	}})
	if p.Title != "Edit files /w/repo/.codex/config.toml /w/repo/main.go" {
		t.Errorf("title = %q", p.Title)
	}
}
