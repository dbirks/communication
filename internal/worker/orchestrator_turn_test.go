package worker

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

type fakeOrchTokens struct {
	n       int
	revoked []string
}

func (f *fakeOrchTokens) MintOrchestratorToken(_ context.Context, _, _, _ string, _ time.Duration) (string, string, error) {
	f.n++
	return "cot_" + string(rune('a'+f.n)) + "0000000000000000000000000000000000000000000"[:42], "tok-" + string(rune('0'+f.n)), nil
}

func (f *fakeOrchTokens) RevokeOrchestratorToken(_ context.Context, id string) error {
	f.revoked = append(f.revoked, id)
	return nil
}

// TestStopOrchestratorSessionRevokesOnlyItsToken: closing one session ends the
// token it minted, never a newer session's token for the same conversation.
func TestStopOrchestratorSessionRevokesOnlyItsToken(t *testing.T) {
	tokens := &fakeOrchTokens{}
	l := &TurnLoop{log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		orch: OrchestratorConfig{URL: "http://serve.example:80", Tokens: tokens}}
	c := Claim{ProjectID: "p", ConversationID: "cnv", OwnerID: "u"}
	ctx := context.Background()

	first, _, err := l.startOrchestratorSession(ctx, c, t.TempDir())
	if err != nil {
		t.Fatalf("start first: %v", err)
	}
	second, _, err := l.startOrchestratorSession(ctx, c, t.TempDir())
	if err != nil {
		t.Fatalf("start second: %v", err)
	}
	if first.TokenID == "" || first.TokenID == second.TokenID {
		t.Fatalf("token ids = %q, %q; want distinct and set", first.TokenID, second.TokenID)
	}
	l.stopOrchestratorSession(ctx, c.ConversationID, first)
	if len(tokens.revoked) != 1 || tokens.revoked[0] != first.TokenID {
		t.Errorf("revoked = %v, want only %q", tokens.revoked, first.TokenID)
	}
}

func TestRedactOrchestratorTokens(t *testing.T) {
	tok := "cot_" + "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"
	out, n := redactOrchestratorTokens("token: " + tok + "\n")
	if n != 1 || out != "token: cot_[REDACTED]\n" {
		t.Errorf("redact = %q, %d", out, n)
	}
	l := &TurnLoop{}
	if got, _ := l.unitRedact("none")("x " + tok); got != "x cot_[REDACTED]" {
		t.Errorf("unitRedact without a unit = %q", got)
	}
}
