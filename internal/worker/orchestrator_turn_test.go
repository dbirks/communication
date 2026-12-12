package worker

import (
	"context"
	"errors"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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

func (f *fakeOrchTokens) MintOrchestratorToken(_ context.Context, _, _, _, _ string, _ time.Duration) (string, string, error) {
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

// TestTokenFilterAcrossChunks: however a token is split across chunks
// (a pause, a retry, any flush between them), the joined output never holds
// more than its prefix and the mask; ordinary text passes untouched.
func TestTokenFilterAcrossChunks(t *testing.T) {
	tok := "cot_" + strings.Repeat("A", 42) + "c"
	text := "token: " + tok + " done; spec, cot, co"
	for cut1 := 0; cut1 <= len(text); cut1++ {
		for cut2 := cut1; cut2 <= len(text); cut2 += 7 {
			var f tokenFilter
			got := f.filter(text[:cut1]) + f.filter(text[cut1:cut2]) + f.filter(text[cut2:])
			if want := "token: cot_[REDACTED] done; spec, cot, co"; got != want {
				t.Fatalf("cuts %d/%d: %q, want %q", cut1, cut2, got, want)
			}
		}
	}
	var f tokenFilter
	if got := f.filter("x cot_AbC") + f.filter("-9 y"); got != "x cot_[REDACTED] y" {
		t.Errorf("partial token: %q", got)
	}
	if got := f.filter("no token here"); got != "no token here" {
		t.Errorf("plain text: %q", got)
	}
}

// TestTokenFilterWordStart: only a word starting "cot_" is a token, and an
// already masked token is left as it is.
func TestTokenFilterWordStart(t *testing.T) {
	for in, want := range map[string]string{
		"apricot_count = 3":                     "apricot_count = 3",
		"echo cot_[REDACTED] done":              "echo cot_[REDACTED] done",
		"TOKEN=cot_abcDEF-_9 next":              "TOKEN=cot_[REDACTED] next",
		"(cot_" + strings.Repeat("z", 43) + ")": "(cot_[REDACTED])",
	} {
		var f tokenFilter
		if got := f.filter(in); got != want {
			t.Errorf("filter(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRedactPartialToken: a preview cut inside a token masks the part shown.
func TestRedactPartialToken(t *testing.T) {
	out, n := redactOrchestratorTokens("Authorization: Bearer cot_" + strings.Repeat("Q", 20))
	if out != "Authorization: Bearer cot_[REDACTED]" || n != 1 {
		t.Errorf("partial = %q (%d)", out, n)
	}
	if out, _ := redactOrchestratorTokens("apricot_count"); out != "apricot_count" {
		t.Errorf("word inside = %q", out)
	}
}

// TestWriteOrchestratorTurnFilesIgnoresPlantedSymlink: a .communication link
// the agent planted in its HOME is replaced, never followed out of HOME.
func TestWriteOrchestratorTurnFilesIgnoresPlantedSymlink(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".communication")); err != nil {
		t.Fatal(err)
	}
	tok := "cot_" + strings.Repeat("A", 43)
	if _, err := WriteOrchestratorTurnFiles(home, "http://serve.example:80", tok); err != nil {
		t.Fatalf("write: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("the token went through the link: %v", entries)
	}
	fi, err := os.Lstat(filepath.Join(home, ".communication"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf(".communication = %v (%v), want a real 0700 directory", fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(home, OrchestratorTokenFile)); err != nil || string(b) != tok+"\n" {
		t.Fatalf("token file = %q (%v)", b, err)
	}
	if fi, _ := os.Stat(outside); fi.Mode().Perm() == 0o700 {
		t.Error("the outside directory's mode was changed")
	}
}

// TestTokenFilterMidWordAcrossChunks: a mid-word token split anywhere is still
// masked; a short mid-word "cot_" word comes back whole once drained.
func TestTokenFilterMidWordAcrossChunks(t *testing.T) {
	text := "\x1b[0mcot_" + strings.Repeat("Z", 43) + " end"
	for cut := 0; cut <= len(text); cut++ {
		var f tokenFilter
		got := f.filter(text[:cut]) + f.filter(text[cut:]) + f.drain()
		if want := "\x1b[0mcot_[REDACTED] end"; got != want {
			t.Fatalf("cut %d: %q, want %q", cut, got, want)
		}
	}
	// A drain between two halves never ends the token: the held part is
	// masked and the rest stays masked.
	tok := "cot_" + strings.Repeat("Q7", 21) + "x"
	for cut := 0; cut <= len(tok); cut++ {
		for _, lead := range []string{"\x1b[0m", " "} {
			var f tokenFilter
			got := f.filter(lead+tok[:cut]) + f.drain() + f.filter(tok[cut:]+" end") + f.drain()
			if strings.Contains(got, "Q7Q7") || !strings.HasSuffix(got, " end") {
				t.Fatalf("lead %q cut %d: %q", lead, cut, got)
			}
		}
	}
	// A snake_case word with cot_ inside is ordinary text.
	var f tokenFilter
	if got := f.filter("mascot_configuration_value = 1") + f.drain(); got != "mascot_configuration_value = 1" {
		t.Errorf("snake_case word = %q", got)
	}
}

// TestMaskTokenRunsLeading: a stderr tail cut inside a token masks the part
// it starts with.
func TestMaskTokenRunsLeading(t *testing.T) {
	if got := maskTokenRuns("Ab3_xYz9Qq rest of line"); got != "<masked> rest of line" {
		t.Errorf("leading run = %q", got)
	}
	if got := maskTokenRuns("error: exit 1"); got != "error: exit 1" {
		t.Errorf("plain = %q", got)
	}
}

// TestExecEnvKeepsFixedLaunchEnv: a delivered secret named like a fixed launch
// entry never replaces it (ninth check).
func TestExecEnvKeepsFixedLaunchEnv(t *testing.T) {
	got := execEnv([]string{"CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1"}, []string{"CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=0"})
	for _, kv := range got {
		if kv == "CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=0" {
			t.Fatalf("secret replaced the fixed entry: %v", got)
		}
	}
}

// TestBoundedHeadTailKeepsResult: a long tool output keeps its end (go test's
// ok/FAIL lines), stays within the byte budget and never splits a rune.
func TestBoundedHeadTailKeepsResult(t *testing.T) {
	out := strings.Repeat("go: downloading example.com/mod v1.0.0\n", 200) +
		"ok  \tgithub.com/dbirks/communication/internal/domain\t0.04s\nFAIL\tgithub.com/dbirks/communication/internal/x\t1.2s\n"
	got := boundedHeadTail(out, 512)
	if len(got) > 512 {
		t.Fatalf("preview is %d bytes, budget 512", len(got))
	}
	if !strings.HasPrefix(got, "go: downloading") || !strings.Contains(got, "\n…\n") ||
		!strings.HasSuffix(got, "FAIL\tgithub.com/dbirks/communication/internal/x\t1.2s\n") {
		t.Fatalf("preview lost the head or the result:\n%s", got)
	}
	if short := "ok\n"; boundedHeadTail(short, 512) != short {
		t.Fatal("a short output must pass unchanged")
	}
	wide := strings.Repeat("é", 400) // 800 bytes of two-byte runes
	if g := boundedHeadTail(wide, 101); !utf8.ValidString(g) || len(g) > 101 {
		t.Fatalf("cut split a rune or overran: %q", g)
	}
}

// TestOutputPreviewTailOnlyWhenFinal: an in-progress update stays head-only
// (a tail next to the next update's head could rebuild a split secret); the
// final update keeps its end.
func TestOutputPreviewTailOnlyWhenFinal(t *testing.T) {
	out := strings.Repeat("a", 2000) + "RESULT"
	if g := outputPreview(out, "in_progress", 512); strings.Contains(g, "RESULT") {
		t.Fatalf("in-progress preview kept its end: %q", g)
	}
	for _, st := range []string{"completed", "failed"} {
		if g := outputPreview(out, st, 512); !strings.HasSuffix(g, "RESULT") {
			t.Fatalf("%s preview lost its end: %q", st, g)
		}
	}
}

// TestSinkOnlyFirstTerminalUpdateKeepsTail: after a tool call's first
// completed/failed update journals a tail, later updates for that call journal
// no output, so no preview can sit beside the tail and rebuild a split secret.
func TestSinkOnlyFirstTerminalUpdateKeepsTail(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := &turnSink{w: sinkWriter{cfg: TurnConfig{MaxPreviewBytes: 512}, write: func(_ context.Context, ev TurnEvent) error {
		if p, ok := ev.Payload.(events.ToolUpdatePayload); ok {
			got = append(got, p)
		}
		return nil
	}}, updateSeq: map[string]int{}}
	// Line-terminated: an unterminated last line of a call already shown
	// in progress is dropped even on the terminal update (sink.go).
	long := strings.Repeat("a", 2000) + "RESULT\n"
	for _, st := range []string{"in_progress", "completed", "completed", "failed", ""} {
		s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: st, Output: long})
	}
	if len(got) != 5 {
		t.Fatalf("journaled %d updates, want 5", len(got))
	}
	if strings.Contains(got[0].OutputPreview, "RESULT") || !strings.HasSuffix(strings.TrimSuffix(got[1].OutputPreview, "\n"), "RESULT") {
		t.Fatalf("in-progress kept a tail or the first completed lost it: %q / %q", got[0].OutputPreview, got[1].OutputPreview)
	}
	for i, p := range got[2:] {
		if p.OutputPreview != "" || !p.Truncated {
			t.Fatalf("update %d after the first terminal one journaled output %q (truncated %v)", i+3, p.OutputPreview, p.Truncated)
		}
	}
}
