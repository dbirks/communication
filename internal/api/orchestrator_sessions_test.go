package api

import (
	"context"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/events"
)

func TestOrchLineToolOutputPreview(t *testing.T) {
	line := orchLine(events.Envelope{Type: events.TypeConversationToolUpdate, Payload: map[string]any{
		"status": "completed", "title": "go test ./...", "output_preview": "ok  \tpkg/a\t0.1s\nFAIL\tpkg/b\n",
	}})
	if line != "[tool completed] go test ./...\nok  \tpkg/a\t0.1s\nFAIL\tpkg/b" {
		t.Errorf("line = %q", line)
	}
	if got := orchLine(events.Envelope{Type: events.TypeConversationToolUpdate, Payload: map[string]any{
		"status": "in_progress", "output_preview": "partial",
	}}); got != "" {
		t.Errorf("in-progress update = %q, want nothing", got)
	}
}

func TestOrchLineUserLabel(t *testing.T) {
	for _, tc := range []struct{ via, want string }{
		{"orchestrator", "[orchestrator] hello"},
		{"schedule", "[person] hello"},
		{"issue_trigger", "[person] hello"},
		{"human", "[person] hello"},
		{"", "[person] hello"},
	} {
		line := orchLine(events.Envelope{Type: events.TypeConversationMessageUser, Payload: map[string]any{
			"text": "hello", "submitted_via": tc.via,
		}})
		if line != tc.want {
			t.Errorf("via %q: line = %q, want %q", tc.via, line, tc.want)
		}
	}
}

type orchFakeJournal struct{ envs []events.Envelope }

func (f *orchFakeJournal) ConversationEventsAfter(_ context.Context, _ Caller, _ string, afterSeq int64, limit int) ([]events.Envelope, error) {
	var out []events.Envelope
	for _, e := range f.envs {
		if e.GlobalSeq > afterSeq && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func userMsg(seq int64, text string) events.Envelope {
	return events.Envelope{GlobalSeq: seq, Type: events.TypeConversationMessageUser,
		Payload: map[string]any{"text": text, "submitted_via": "human"}}
}

func TestOrchReadTranscriptOversizedFirstLine(t *testing.T) {
	big := strings.Repeat("x", orchMaxTranscriptLen+100)
	j := &orchFakeJournal{envs: []events.Envelope{userMsg(7, big), userMsg(8, "next")}}

	// First read: the oversized line is cut to the budget and the cursor moves
	// past it instead of stalling on it forever.
	out, err := orchReadTranscript(context.Background(), Caller{}, j, "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Error("first read not marked truncated")
	}
	if out.After != 7 {
		t.Errorf("After = %d, want 7 (past the oversized line)", out.After)
	}
	if len(out.Lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(out.Lines))
	}
	line := out.Lines[0]
	if len(line) > orchMaxTranscriptLen {
		t.Errorf("line is %d bytes, want <= %d", len(line), orchMaxTranscriptLen)
	}
	if !strings.HasSuffix(line, "… (line truncated)") {
		t.Errorf("line does not end with the truncation marker: %q", line[len(line)-40:])
	}
	if !strings.HasPrefix(line, "[person] ") {
		t.Errorf("line lost its label: %q", line[:20])
	}

	// Second read resumes after the oversized line.
	out2, err := orchReadTranscript(context.Background(), Caller{}, j, "c1", out.After)
	if err != nil {
		t.Fatal(err)
	}
	if out2.Truncated {
		t.Error("second read unexpectedly truncated")
	}
	if len(out2.Lines) != 1 || out2.Lines[0] != "[person] next" || out2.After != 8 {
		t.Errorf("second read = %+v", out2)
	}
}

func TestOrchReadTranscriptStopsBeforeOverflow(t *testing.T) {
	mid := strings.Repeat("y", orchMaxTranscriptLen/2)
	j := &orchFakeJournal{envs: []events.Envelope{userMsg(1, mid), userMsg(2, mid)}}

	out, err := orchReadTranscript(context.Background(), Caller{}, j, "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Error("read not marked truncated")
	}
	if len(out.Lines) != 1 {
		t.Fatalf("lines = %d, want 1 (the first fits, the second does not)", len(out.Lines))
	}
	if out.After != 1 {
		t.Errorf("After = %d, want 1 (stop before the offending line)", out.After)
	}
	out2, err := orchReadTranscript(context.Background(), Caller{}, j, "c1", out.After)
	if err != nil {
		t.Fatal(err)
	}
	if out2.Truncated || len(out2.Lines) != 1 || out2.After != 2 {
		t.Errorf("second read = %+v", out2)
	}
}

func TestOrchLineTerminalAndEnvironmentEvents(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		p    map[string]any
		want string
	}{
		{events.TypeConversationTurnCancelled, map[string]any{}, "[turn cancelled]"},
		{events.TypeConversationTurnInterrupted, map[string]any{"reason": "worker_lost"}, "[turn interrupted] worker_lost"},
		{events.TypeConversationEnvironmentFailed, map[string]any{"kind": "nix", "file": "flake.nix", "error": "build failed"},
			"[environment failed] nix from flake.nix: build failed"},
	} {
		if got := orchLine(events.Envelope{Type: tc.typ, Payload: tc.p}); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.typ, got, tc.want)
		}
	}
}

// TestOrchCarriesToken: text the orchestrator sends is refused when it holds
// a token or 16+ characters of one; ordinary text and the masked form pass.
func TestOrchCarriesToken(t *testing.T) {
	for text, want := range map[string]bool{
		"run go test ./... and report":                   false,
		"token is cot_[REDACTED]":                        false,
		"apricot_count":                                  false,
		"use cot_" + strings.Repeat("A", 43):             true,
		"partial cot_" + strings.Repeat("b", 16) + " ok": true,
	} {
		if got := orchCarriesToken(text); got != want {
			t.Errorf("orchCarriesToken(%q) = %v, want %v", text, got, want)
		}
	}
}
