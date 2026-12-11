package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type fakeOrchTokens struct {
	n       int
	revoked []string
	dead    map[string]bool
	err     error
}

func (f *fakeOrchTokens) OrchestratorTokenValid(_ context.Context, token string) (bool, error) {
	return !f.dead[token], f.err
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

// TestOrchTokenAlive: a live orchestrator session whose token died is not
// reused; a store error keeps it (a transient failure must not kill an agent).
func TestOrchTokenAlive(t *testing.T) {
	tokens := &fakeOrchTokens{dead: map[string]bool{"cot_dead": true}}
	l := &TurnLoop{orch: OrchestratorConfig{Tokens: tokens}}
	ctx := context.Background()
	if !l.orchTokenAlive(ctx, &liveSession{}) {
		t.Error("a non-orchestrator session must be kept")
	}
	if !l.orchTokenAlive(ctx, &liveSession{orchToken: "cot_live"}) {
		t.Error("a live token must be kept")
	}
	if l.orchTokenAlive(ctx, &liveSession{orchToken: "cot_dead"}) {
		t.Error("a dead token must relaunch the session")
	}
	tokens.err = errors.New("db down")
	if !l.orchTokenAlive(ctx, &liveSession{orchToken: "cot_dead"}) {
		t.Error("a store error must keep the session")
	}
}

// TestTokenTailStart: a flush keeps back only a tail that could still grow
// into an orchestrator token.
func TestTokenTailStart(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"hello", 5},
		{"token c", 6},
		{"token cot", 6},
		{"token cot_AbC-9", 6},
		{"token cot_AbC 9", 15},
		{"x cot_" + strings.Repeat("a", 42), 2},
		{"x cot_" + strings.Repeat("a", 43), 49},
		// A whole token ending in c, co or cot is not a partial one.
		{"x cot_" + strings.Repeat("a", 42) + "c", 49},
		{"x cot_" + strings.Repeat("a", 40) + "cot", 49},
		{"x cot_" + strings.Repeat("a", 43) + " cot_A", 50},
	} {
		if got := tokenTailStart(tc.in); got != tc.want {
			t.Errorf("tokenTailStart(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestTakeLockedHoldsOnlyWhileStreaming: a flush that ends the text segment
// (tool call, notice, finish) takes every byte; only a streaming flush keeps a
// possible token start back.
func TestTakeLockedHoldsOnlyWhileStreaming(t *testing.T) {
	s := &turnSink{}
	s.msg.WriteString("Checking go vet, etc")
	if got := s.takeLocked(&s.msg); got != "Checking go vet, etc" || s.msg.Len() != 0 {
		t.Errorf("segment-ending flush = %q (kept %q)", got, s.msg.String())
	}
	s.msg.WriteString("token cot_AbC")
	s.holding = true
	if got := s.takeLocked(&s.msg); got != "token " || s.msg.String() != "cot_AbC" {
		t.Errorf("streaming flush = %q (kept %q)", got, s.msg.String())
	}
}
