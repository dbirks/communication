package api

import (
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
